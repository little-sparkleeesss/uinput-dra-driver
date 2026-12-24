package agent

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"k8s.io/klog/v2"
)

const (
	netlinkKobjectUevent = 15
	udevMonitorGroup     = 2 // UDEV_MONITOR_UDEV: udevd broadcasts processed events here
	maxRelayMsgSize      = 1 << 20
	minorCacheTTL        = 15 * time.Minute
)

// RunUeventRelayChild is the entrypoint for the internal child process that
// lives in a container network namespace and broadcasts udev messages to
// group 2 of that namespace.
func RunUeventRelayChild(netnsPath string) int {
	runtime.LockOSThread()

	nsfd, err := unix.Open(netnsPath, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		fmt.Fprintf(os.Stderr, "uevent-relay: 打开 %s 失败：%v\n", netnsPath, err)
		return 1
	}
	defer unix.Close(nsfd)
	if err := unix.Setns(nsfd, unix.CLONE_NEWNET); err != nil {
		fmt.Fprintf(os.Stderr, "uevent-relay: setns 到 %s 失败：%v\n", netnsPath, err)
		return 1
	}
	sock, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, netlinkKobjectUevent)
	if err != nil {
		fmt.Fprintf(os.Stderr, "uevent-relay: 创建 netlink socket 失败：%v\n", err)
		return 1
	}
	defer unix.Close(sock)
	if _, err := os.Stdout.Write([]byte("READY\n")); err != nil {
		fmt.Fprintf(os.Stderr, "relay-child: 写入 READY 失败：%v\n", err)
		return 1
	}
	br := bufio.NewReaderSize(os.Stdin, 64*1024)
	var hdr [4]byte
	for {
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			return 0
		}
		n := binary.BigEndian.Uint32(hdr[:])
		if n == 0 || n > maxRelayMsgSize {
			fmt.Fprintf(os.Stderr, "uevent-relay: 消息长度异常 %d\n", n)
			return 1
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(br, buf); err != nil {
			return 0
		}
		sa := &unix.SockaddrNetlink{Family: unix.AF_NETLINK, Groups: udevMonitorGroup}
		if err := unix.Sendto(sock, buf, 0, sa); err != nil {
			fmt.Fprintf(os.Stderr, "uevent-relay: sendto 失败：%v\n", err)
			return 1
		}
	}
}

type relayChild struct {
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	netnsPath  string
	netnsInode uint64
	podUID     string
	lastUsed   time.Time
	stderr     *limitedBuffer
}

type limitedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf.Len() < 4096 {
		b.buf.Write(p)
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type podNetnsCache struct {
	path      string
	inode     uint64
	checkedAt time.Time
	ok        bool
}

type minorCacheEntry struct {
	podUID string
	at     time.Time
}

// UeventRelay forwards host udev events for Pod-owned input devices into the
// owning Pod's network namespace so libudev/libinput monitors see hotplug.
type UeventRelay struct {
	cfg Config
	st  *StateStore

	// lookupLiveMinor / lookupLastMinor default to the pinned BPF maps and are
	// replaceable in tests. The last-owner map is pinned in BPF, so hotplug
	// ownership survives agent restarts and outlives the 15-minute cache TTL.
	lookupLiveMinor func(uint32) (*minorOwner, error)
	lookupLastMinor func(uint32) (*minorOwner, error)

	mu       sync.Mutex
	enabled  bool
	started  bool
	listener int
	startErr error

	children map[uint64]*relayChild // netns inode -> child
	netnsOf  map[string]podNetnsCache
	minors   map[uint32]minorCacheEntry

	stopCh chan struct{}
	wg     sync.WaitGroup
}

// NewUeventRelay creates the relay manager.
func NewUeventRelay(cfg Config, bpf *BPFManager, st *StateStore) *UeventRelay {
	r := &UeventRelay{
		cfg:      cfg,
		st:       st,
		enabled:  cfg.EnableUeventRelay,
		listener: -1,
		children: map[uint64]*relayChild{},
		netnsOf:  map[string]podNetnsCache{},
		minors:   map[uint32]minorCacheEntry{},
		stopCh:   make(chan struct{}),
	}
	if bpf != nil {
		r.lookupLiveMinor = bpf.LookupMinor
		r.lookupLastMinor = bpf.LookupMinorLast
	}
	return r
}

func fileInodePair(path string) (uint64, uint64, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, 0, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, errors.New("缺少 stat_t 数据")
	}
	return st.Dev, st.Ino, nil
}

// isHostNetns checks that we share the host's initial network namespace.
func (r *UeventRelay) isHostNetns() bool {
	selfDev, selfIno, err := fileInodePair(filepath.Join(r.cfg.ProcRoot, "self/ns/net"))
	if err != nil {
		return false
	}
	initDev, initIno, err := fileInodePair(filepath.Join(r.cfg.ProcRoot, "1/ns/net"))
	if err != nil || selfDev != initDev || selfIno != initIno {
		return false
	}
	comm, _ := os.ReadFile(filepath.Join(r.cfg.ProcRoot, "1/comm"))
	if strings.TrimSpace(string(comm)) == "systemd" || os.Getpid() == 1 {
		return true
	}
	// Inside a pod with hostNetwork the netns is shared even if PID 1 is pause;
	// accept when our own network namespace matches the host namespace we can
	// verify via the host PID 1 when hostPID is enabled. Without either, reject.
	exe, _ := os.Readlink(filepath.Join(r.cfg.ProcRoot, "1/exe"))
	if strings.Contains(exe, "systemd") || strings.Contains(exe, "init") {
		return true
	}
	return false
}

// Start binds the host udev monitor socket and starts the routing loop.
// If relay is disabled it returns nil and reports inactive.
func (r *UeventRelay) Start() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.enabled {
		return nil
	}
	if !r.isHostNetns() {
		r.startErr = errors.New("uevent 中继需要宿主网络命名空间（hostNetwork: true 且 hostPID: true）")
		return r.startErr
	}
	sock, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, netlinkKobjectUevent)
	if err != nil {
		r.startErr = fmt.Errorf("创建 udev 监听 netlink socket 失败：%w", err)
		return r.startErr
	}
	_ = unix.SetsockoptInt(sock, unix.SOL_SOCKET, unix.SO_RCVBUF, 4<<20)
	// Periodic wakeups so Stop() does not get stuck in a blocking recvfrom.
	_ = unix.SetsockoptTimeval(sock, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 1})
	sa := &unix.SockaddrNetlink{Family: unix.AF_NETLINK, Groups: udevMonitorGroup}
	if err := unix.Bind(sock, sa); err != nil {
		unix.Close(sock)
		r.startErr = fmt.Errorf("绑定 udev 监听组 %d 失败：%w", udevMonitorGroup, err)
		return r.startErr
	}
	r.listener = sock
	r.started = true
	r.startErr = nil
	r.wg.Add(2)
	go r.readLoop(sock)
	go r.cleanupLoop()
	klog.InfoS("uevent 中继正在监听宿主 udev 组", "group", udevMonitorGroup)
	return nil
}

// Ready reports whether the relay is active (or disabled).
func (r *UeventRelay) Ready() (bool, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.enabled {
		return true, "uevent 中继已被配置禁用"
	}
	if r.startErr != nil {
		return false, r.startErr.Error()
	}
	if !r.started {
		return false, "uevent 中继尚未启动"
	}
	return true, ""
}

func (r *UeventRelay) readLoop(sock int) {
	defer r.wg.Done()
	buf := make([]byte, 65536)
	for {
		n, _, err := unix.Recvfrom(sock, buf, 0)
		if err != nil {
			select {
			case <-r.stopCh:
				return
			default:
			}
			if errors.Is(err, unix.EINTR) || errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
				continue
			}
			klog.V(2).InfoS("uevent 中继接收出错", "err", err)
			// Avoid busy loop on fatal socket errors.
			if errors.Is(err, unix.EBADF) {
				return
			}
			time.Sleep(100 * time.Millisecond)
			continue
		}
		if n <= 0 {
			continue
		}
		raw := append([]byte(nil), buf[:n]...)
		select {
		case <-r.stopCh:
			return
		default:
		}
		r.handle(raw)
	}
}

func parseUeventProps(raw []byte) (string, map[string]string) {
	props := map[string]string{}
	action := ""
	parts := bytes.Split(raw, []byte{0})
	for i, p := range parts {
		if len(p) == 0 {
			continue
		}
		if i == 0 {
			if at := bytes.IndexByte(p, '@'); at > 0 {
				action = string(p[:at])
				props["DEVPATH"] = string(p[at+1:])
				continue
			}
		}
		if eq := bytes.IndexByte(p, '='); eq > 0 {
			props[string(p[:eq])] = string(p[eq+1:])
		}
	}
	if a := props["ACTION"]; a != "" {
		action = a
	}
	return action, props
}

func relayPodUID(rec *minorOwner) string {
	if rec == nil {
		return ""
	}
	if rec.Kind == OwnerPod && rec.NodeType == NodeEvdev {
		return FormatPodUID(rec.PodUID)
	}
	return ""
}

func (r *UeventRelay) lookupMinor(fn func(uint32) (*minorOwner, error), minor uint32) *minorOwner {
	if fn == nil {
		return nil
	}
	rec, err := fn(minor)
	if err != nil {
		return nil
	}
	return rec
}

func (r *UeventRelay) rememberMinor(minor uint32, podUID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if podUID == "" {
		delete(r.minors, minor)
		return
	}
	r.minors[minor] = minorCacheEntry{podUID: podUID, at: time.Now()}
}

func (r *UeventRelay) ownerForMinor(minor uint32, action string) string {
	// A REMOVE uevent is emitted after the BPF hooks delete the live record, so
	// prefer the pinned last-owner entry for REMOVE. For ADD/CHANGE prefer the
	// live entry and use last-owner only as a fallback for a device that was
	// created and removed before the event was processed.
	first, second := r.lookupLiveMinor, r.lookupLastMinor
	if strings.EqualFold(action, "remove") {
		first, second = second, first
	}
	rec := r.lookupMinor(first, minor)
	if rec == nil {
		rec = r.lookupMinor(second, minor)
	}
	if rec != nil {
		podUID := relayPodUID(rec)
		r.rememberMinor(minor, podUID)
		return podUID
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.minors[minor]; ok && time.Since(e.at) < minorCacheTTL {
		return e.podUID
	}
	return ""
}

func (r *UeventRelay) handle(raw []byte) {
	action, props := parseUeventProps(raw)
	if action == "" {
		return
	}
	sub := props["SUBSYSTEM"]
	majS := props["MAJOR"]
	minS := props["MINOR"]
	if minS == "" {
		return
	}
	if sub != "input" && majS != "13" {
		return
	}
	if majS != "" && majS != "13" {
		return
	}
	if majS == "" && !strings.HasPrefix(props["DEVNAME"], "input/event") {
		return
	}
	minU, err := strconv.ParseUint(minS, 10, 32)
	if err != nil {
		return
	}
	minor := uint32(minU)
	podUID := r.ownerForMinor(minor, action)
	if podUID == "" {
		return
	}
	netnsPath, inode, ok := r.findPodNetns(podUID)
	if !ok {
		klog.V(4).InfoS("uevent 中继：找不到 Pod 的 netns", "podUID", podUID, "minor", minor, "action", action)
		return
	}
	if err := r.deliver(podUID, netnsPath, inode, raw); err != nil {
		klog.ErrorS(err, "uevent 中继投递失败", "podUID", podUID, "minor", minor, "action", action, "netns", netnsPath)
	}
}

func (r *UeventRelay) deliver(podUID, netnsPath string, inode uint64, raw []byte) error {
	r.mu.Lock()
	ch := r.children[inode]
	if ch != nil && (ch.podUID != podUID || ch.netnsPath != netnsPath) {
		r.killChildLocked(ch)
		delete(r.children, inode)
		ch = nil
	}
	if ch == nil {
		var err error
		ch, err = r.spawnChildLocked(podUID, netnsPath, inode)
		if err != nil {
			r.mu.Unlock()
			return err
		}
		r.children[inode] = ch
	}
	r.mu.Unlock()

	frame := make([]byte, 4+len(raw))
	binary.BigEndian.PutUint32(frame[:4], uint32(len(raw)))
	copy(frame[4:], raw)

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, err := ch.stdin.Write(frame); err != nil {
		r.killChildLocked(ch)
		delete(r.children, inode)
		return fmt.Errorf("写入中继子进程失败：%w（stderr：%s）", err, strings.TrimSpace(ch.stderr.String()))
	}
	ch.lastUsed = time.Now()
	return nil
}

func (r *UeventRelay) spawnChildLocked(podUID, netnsPath string, inode uint64) (*relayChild, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("定位 agent 可执行文件失败：%w", err)
	}
	cmd := exec.Command(exe, "uevent-relay", netnsPath)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return nil, err
	}
	errb := &limitedBuffer{}
	cmd.Stderr = errb
	// Note: no Pdeathsig here; Go's Pdeathsig is tied to the spawning thread
	// which may exit and kill the relay. The child exits on stdin EOF when the
	// agent process dies, and cleanupLoop/Stop kill children explicitly.
	klog.InfoS("正在启动 uevent 中继子进程", "exe", exe, "netns", netnsPath, "podUID", podUID)
	if err := cmd.Start(); err != nil {
		stdin.Close()
		return nil, fmt.Errorf("启动中继子进程失败：%w", err)
	}
	klog.InfoS("uevent 中继子进程已启动", "pid", cmd.Process.Pid, "netns", netnsPath)
	readyCh := make(chan error, 1)
	go func() {
		br := bufio.NewReader(stdout)
		line, err := br.ReadString('\n')
		if err == nil && strings.TrimSpace(line) == "READY" {
			readyCh <- nil
			// Keep draining stdout so the child never blocks on writes.
			io.Copy(io.Discard, br)
			return
		}
		if err != nil {
			readyCh <- fmt.Errorf("中继子进程在就绪前失败：%v（stderr：%s）", err, strings.TrimSpace(errb.String()))
		} else {
			readyCh <- fmt.Errorf("中继子进程输出了意外内容 %q", strings.TrimSpace(line))
		}
	}()
	select {
	case rerr := <-readyCh:
		if rerr != nil {
			_ = cmd.Process.Kill()
			stdin.Close()
			_ = cmd.Wait()
			return nil, rerr
		}
	case <-time.After(8 * time.Second):
		_ = cmd.Process.Kill()
		stdin.Close()
		ch := make(chan error, 1)
		go func() { ch <- cmd.Wait() }()
		select {
		case <-ch:
		case <-time.After(time.Second):
		}
		return nil, fmt.Errorf("中继子进程未就绪（netns %s，stderr：%s）", netnsPath, strings.TrimSpace(errb.String()))
	}
	return &relayChild{
		cmd:        cmd,
		stdin:      stdin,
		netnsPath:  netnsPath,
		netnsInode: inode,
		podUID:     podUID,
		lastUsed:   time.Now(),
		stderr:     errb,
	}, nil
}

func (r *UeventRelay) killChildLocked(ch *relayChild) {
	if ch == nil {
		return
	}
	_ = ch.stdin.Close()
	if ch.cmd != nil && ch.cmd.Process != nil {
		_ = ch.cmd.Process.Kill()
		go ch.cmd.Wait()
	}
}

// ExtractPodUIDFromCgroupPath parses a /proc/<pid>/cgroup path and returns
// the canonical Pod UID if present (systemd and cgroupfs driver layouts).
// Only the first kubepods subtree root is trusted, and the Pod component must
// be its immediate child (or the child of its exact QoS slice); deeper
// components merely named kubepods/pod are ignored.
func ExtractPodUIDFromCgroupPath(cgroupContent string) string {
	for _, line := range strings.Split(cgroupContent, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", 3)
		path := line
		if len(parts) == 3 {
			path = parts[2]
		}
		var comps []string
		for _, comp := range strings.Split(path, "/") {
			if comp != "" {
				comps = append(comps, comp)
			}
		}
		for i, comp := range comps {
			if !isKubepodsRootComponent(comp) {
				continue
			}
			if i+1 < len(comps) {
				if uid, ok := parsePodComponent(comps[i+1]); ok {
					return uid
				}
				if isQOSComponent(comps[i+1]) && i+2 < len(comps) {
					if uid, ok := parsePodComponent(comps[i+2]); ok {
						return uid
					}
				}
			}
			break
		}
	}
	return ""
}

func isKubepodsRootComponent(comp string) bool {
	return comp == "kubepods" || comp == "kubepods.slice"
}

func isQOSComponent(comp string) bool {
	switch comp {
	case "burstable", "besteffort", "kubepods-burstable.slice", "kubepods-besteffort.slice":
		return true
	}
	return false
}

func parsePodComponent(comp string) (string, bool) {
	switch {
	case strings.HasPrefix(comp, "pod"):
		if len(comp) != 3+36 {
			return "", false
		}
		return parseUIDExact(comp[3:])
	case strings.HasPrefix(comp, "kubepods-pod"):
		if len(comp) != 12+36+6 || !strings.HasSuffix(comp, ".slice") {
			return "", false
		}
		return parseUIDExact(comp[12:48])
	case strings.HasPrefix(comp, "kubepods-burstable-pod"):
		if len(comp) != 22+36+6 || !strings.HasSuffix(comp, ".slice") {
			return "", false
		}
		return parseUIDExact(comp[22:58])
	case strings.HasPrefix(comp, "kubepods-besteffort-pod"):
		if len(comp) != 23+36+6 || !strings.HasSuffix(comp, ".slice") {
			return "", false
		}
		return parseUIDExact(comp[23:59])
	}
	return "", false
}

// parseUIDExact parses exactly 36 UID chars, allowing '-' or '_' separators.
func parseUIDExact(s string) (string, bool) {
	if len(s) != 36 {
		return "", false
	}
	cand := []byte(s)
	for i := 0; i < 36; i++ {
		switch i {
		case 8, 13, 18, 23:
			if cand[i] != '-' && cand[i] != '_' {
				return "", false
			}
			cand[i] = '-'
		default:
			c := cand[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return "", false
			}
			if c >= 'A' && c <= 'F' {
				cand[i] = c + ('a' - 'A')
			}
		}
	}
	if _, _, err := ParsePodUID(string(cand)); err != nil {
		return "", false
	}
	return string(cand), true
}

func (r *UeventRelay) findPodNetns(podUID string) (string, uint64, bool) {
	r.mu.Lock()
	if c, ok := r.netnsOf[podUID]; ok && c.ok && time.Since(c.checkedAt) < 5*time.Second {
		r.mu.Unlock()
		return c.path, c.inode, true
	}
	r.mu.Unlock()

	entries, err := os.ReadDir(r.cfg.ProcRoot)
	if err != nil {
		return "", 0, false
	}
	// Sort numerically-ish for determinism; prefer a live process with the
	// smallest pid in the pod cgroup.
	var pids []int
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		pids = append(pids, pid)
	}
	sort.Ints(pids)
	var netnsPath string
	var inode uint64
	found := false
	for _, pid := range pids {
		cg, err := os.ReadFile(filepath.Join(r.cfg.ProcRoot, strconv.Itoa(pid), "cgroup"))
		if err != nil {
			continue
		}
		if ExtractPodUIDFromCgroupPath(string(cg)) != podUID {
			continue
		}
		link := filepath.Join(r.cfg.ProcRoot, strconv.Itoa(pid), "ns/net")
		target, err := os.Readlink(link)
		if err != nil {
			continue
		}
		if !strings.HasPrefix(target, "net:[") || !strings.HasSuffix(target, "]") {
			continue
		}
		ino, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(target, "net:["), "]"), 10, 64)
		if err != nil {
			continue
		}
		netnsPath = link
		inode = ino
		found = true
		break
	}
	r.mu.Lock()
	r.netnsOf[podUID] = podNetnsCache{path: netnsPath, inode: inode, checkedAt: time.Now(), ok: found}
	r.mu.Unlock()
	return netnsPath, inode, found
}

func (r *UeventRelay) cleanupLoop() {
	defer r.wg.Done()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.stopCh:
			return
		case <-ticker.C:
			r.cleanup()
		}
	}
}

func (r *UeventRelay) cleanup() {
	// Expire caches.
	r.mu.Lock()
	for k, v := range r.minors {
		if time.Since(v.at) > minorCacheTTL {
			delete(r.minors, k)
		}
	}
	for k, v := range r.netnsOf {
		if time.Since(v.checkedAt) > 30*time.Second {
			delete(r.netnsOf, k)
		}
	}
	children := make([]*relayChild, 0, len(r.children))
	for _, ch := range r.children {
		children = append(children, ch)
	}
	r.mu.Unlock()
	if len(children) == 0 {
		return
	}

	// Collect live network namespace inodes by scanning /proc.
	live := map[uint64]bool{}
	if entries, err := os.ReadDir(r.cfg.ProcRoot); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			if _, err := strconv.Atoi(e.Name()); err != nil {
				continue
			}
			target, err := os.Readlink(filepath.Join(r.cfg.ProcRoot, e.Name(), "ns/net"))
			if err != nil {
				continue
			}
			if strings.HasPrefix(target, "net:[") && strings.HasSuffix(target, "]") {
				if ino, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(target, "net:["), "]"), 10, 64); err == nil {
					live[ino] = true
				}
			}
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for ino, ch := range r.children {
		if !live[ino] {
			klog.InfoS("uevent 中继：netns 已消失，停止中继", "podUID", ch.podUID, "netns", ch.netnsPath)
			r.killChildLocked(ch)
			delete(r.children, ino)
			continue
		}
		if time.Since(ch.lastUsed) > 2*time.Hour {
			r.killChildLocked(ch)
			delete(r.children, ino)
		}
	}
}

// Stop terminates the listener and all relay children.
func (r *UeventRelay) Stop() {
	r.mu.Lock()
	select {
	case <-r.stopCh:
	default:
		close(r.stopCh)
	}
	if r.listener >= 0 {
		_ = unix.Close(r.listener)
		r.listener = -1
	}
	for ino, ch := range r.children {
		r.killChildLocked(ch)
		delete(r.children, ino)
	}
	r.mu.Unlock()
	r.wg.Wait()
}
