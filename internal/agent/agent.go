package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"k8s.io/klog/v2"

	"uinput-dra-driver/internal/agentapi"
)

// Agent ties together BPF ownership tracking, the control-plane HTTP server,
// persistent registrations and the udev hotplug relay.
type Agent struct {
	cfg    Config
	bootID string

	mu             sync.RWMutex
	bpf            *BPFManager
	st             *StateStore
	relay          *UeventRelay
	stateErr       error
	bpfErr         error
	lastBPFAttempt time.Time
	bpfStartResult *StartResult

	kernel        agentapi.KernelStatus
	kernelReasons []string
	host          agentapi.HostStatus
	hostReasons   []string
	bpfProblems   []string
	relayProblems []string
	isolation     agentapi.HandlerIsolationStatus
	isoBindErr    string
	isoBindLogAt  time.Time
	reasons       []string
	ready         bool
	lastVTCheck   time.Time
	vtSessions    []string
	consoleActive string

	server       *http.Server
	listener     net.Listener
	sockIdentity fileIdentity
	stopOnce     sync.Once
	stopCh       chan struct{}
	wg           sync.WaitGroup
}

// New creates an Agent.
func New(cfg Config) *Agent {
	return &Agent{cfg: cfg, stopCh: make(chan struct{})}
}

func readBootID(procRoot string) (string, error) {
	b, err := os.ReadFile(filepath.Join(procRoot, "sys/kernel/random/boot_id"))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// Run starts the agent and blocks until ctx is cancelled.
func (a *Agent) Run(ctx context.Context) error {
	var err error
	a.bootID, err = readBootID(a.cfg.ProcRoot)
	if err != nil {
		return fmt.Errorf("读取 boot_id 失败：%w", err)
	}
	if err := os.MkdirAll(a.cfg.StateDir, 0o750); err != nil {
		return fmt.Errorf("创建状态目录失败：%w", err)
	}
	if err := a.startServer(); err != nil {
		return err
	}

	a.refreshChecks()
	a.tryStartBPF()
	a.tryBindModule()
	a.refreshChecks()

	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		a.reconcileLoop(ctx)
	}()

	<-ctx.Done()
	klog.InfoS("agent 正在关闭；pinned BPF 状态保留给下一个实例", "ctxErr", ctx.Err())
	a.shutdown()
	return nil
}

func (a *Agent) startServer() error {
	sock := a.cfg.SocketPath
	if err := os.MkdirAll(filepath.Dir(sock), 0o750); err != nil {
		return err
	}
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return fmt.Errorf("监听 %s 失败：%w", sock, err)
	}
	_ = os.Chmod(sock, 0o660)
	if id, ok := statIdentity(sock); ok {
		a.sockIdentity = id
	}
	mux := http.NewServeMux()
	mux.HandleFunc(agentapi.PathStatus, a.handleStatus)
	mux.HandleFunc(agentapi.PathRegister, a.handleRegister)
	mux.HandleFunc(agentapi.PathUnregister, a.handleUnregister)
	mux.HandleFunc(agentapi.PathOwners, a.handleOwners)
	a.listener = ln
	a.server = &http.Server{Handler: mux}
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		if err := a.server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			klog.ErrorS(err, "agent HTTP 服务停止")
		}
	}()
	klog.InfoS("agent 控制 socket 正在监听", "socket", sock)
	return nil
}

func (a *Agent) shutdown() {
	klog.InfoS("agent 开始关闭", "sockIdentity", a.sockIdentity)
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		a.mu.Lock()
		srv := a.server
		relay := a.relay
		bpf := a.bpf
		a.mu.Unlock()
		if srv != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = srv.Shutdown(ctx)
			cancel()
		}
		if relay != nil {
			relay.Stop()
		}
		if bpf != nil {
			// Close fds; pinned links/maps stay alive in bpffs.
			bpf.Close()
		}
		if id, ok := statIdentity(a.cfg.SocketPath); ok && id == a.sockIdentity {
			_ = os.Remove(a.cfg.SocketPath)
		}
	}()
	a.wg.Wait()
}

type fileIdentity struct {
	dev uint64
	ino uint64
}

func statIdentity(path string) (fileIdentity, bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return fileIdentity{}, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fileIdentity{}, false
	}
	return fileIdentity{dev: uint64(st.Dev), ino: st.Ino}, true
}

// tryStartBPF attempts to load/reuse BPF objects and start dependent parts.
func (a *Agent) tryStartBPF() {
	a.mu.RLock()
	already := a.bpf != nil && a.bpf.initialized
	a.mu.RUnlock()
	if already {
		return
	}
	now := time.Now()
	a.mu.Lock()
	if now.Sub(a.lastBPFAttempt) < 2*time.Second {
		a.mu.Unlock()
		return
	}
	a.lastBPFAttempt = now
	a.mu.Unlock()

	bm := NewBPFManager(a.cfg)
	res, err := bm.Start()
	if err != nil {
		bm.Close()
		a.mu.Lock()
		a.bpfErr = err
		a.bpfProblems = []string{"BPF 初始化失败：" + err.Error()}
		a.mu.Unlock()
		klog.ErrorS(err, "BPF 初始化失败")
		return
	}

	st, stErr := OpenStateStore(a.cfg.StateDir, a.bootID, bm.Map("pods"))
	if stErr != nil {
		bm.Close()
		a.mu.Lock()
		a.stateErr = stErr
		a.bpfErr = nil
		a.mu.Unlock()
		klog.ErrorS(stErr, "打开 agent 状态失败")
		return
	}

	relay := NewUeventRelay(a.cfg, bm, st)
	relayErr := relay.Start()
	var relayProblems []string
	if relayErr != nil {
		relayProblems = append(relayProblems, "uevent 中继："+relayErr.Error())
		if a.cfg.EnableUeventRelay {
			klog.ErrorS(relayErr, "uevent 中继启动失败")
		}
	}

	a.mu.Lock()
	a.bpf = bm
	a.bpfErr = nil
	a.stateErr = nil
	a.bpfProblems = nil
	a.bpfStartResult = res
	a.st = st
	a.relay = relay
	a.relayProblems = relayProblems
	a.mu.Unlock()
	klog.InfoS("BPF agent 已初始化", "sweepInserted", res.SweepInserted, "sweepSkipped", res.SweepSkipped, "oldPinsRemoved", res.OldPinsRemoved)
}

// refreshChecks re-evaluates host/kernel/isolation prerequisites and caches
// them. It does not depend on BPF state.
func (a *Agent) refreshChecks() {
	kernel, kreasons := CheckKernel(a.cfg)
	host, hreasons := CheckHost(a.cfg)
	a.mu.RLock()
	lastVT, vt := a.lastVTCheck, a.vtSessions
	console := a.consoleActive
	bmForCount := a.bpf
	bindErr := a.isoBindErr
	a.mu.RUnlock()
	if time.Since(lastVT) > 5*time.Second || len(vt) == 0 {
		vt = detectActiveVTSessions(a.cfg.ProcRoot, a.cfg.SysfsRoot)
		console = readConsoleActive(a.cfg.SysfsRoot)
	}
	nonHostInputs, inputsKnown := 0, false
	if bmForCount != nil && bmForCount.initialized {
		if n, err := bmForCount.CountNonHostInputDevices(); err == nil {
			nonHostInputs, inputsKnown = n, true
		}
	}
	iso := detectHandlerIsolationWithExisting(a.cfg, vt, console, nonHostInputs, inputsKnown)
	if bindErr != "" && iso.ModuleLoaded && !iso.ModuleReady {
		iso.Reason += "；agent 绑定：" + bindErr
	}

	a.mu.Lock()
	a.lastVTCheck = time.Now()
	a.vtSessions = vt
	a.consoleActive = console
	a.kernel = kernel
	a.kernelReasons = kreasons
	a.host = host
	a.hostReasons = hreasons
	a.isolation = iso
	if a.bpf != nil {
		a.bpfProblems = a.bpf.CheckHealth()
	} else if a.bpfErr == nil {
		a.bpfProblems = []string{"BPF 未初始化"}
	}
	if a.relay != nil {
		if ok, reason := a.relay.Ready(); !ok {
			a.relayProblems = []string{"uevent 中继：" + reason}
		} else {
			a.relayProblems = nil
		}
	}
	a.recomputeReadyLocked()
	a.mu.Unlock()
}

func (a *Agent) recomputeReadyLocked() {
	var reasons []string
	reasons = append(reasons, a.kernelReasons...)
	reasons = append(reasons, a.hostReasons...)
	if a.stateErr != nil {
		reasons = append(reasons, "状态："+a.stateErr.Error())
	}
	if a.bpfErr != nil {
		reasons = append(reasons, "BPF："+a.bpfErr.Error())
	} else if a.bpf == nil {
		reasons = append(reasons, "BPF：未初始化")
	}
	reasons = append(reasons, a.bpfProblems...)
	if a.cfg.EnableUeventRelay {
		reasons = append(reasons, a.relayProblems...)
	}
	if a.isolation.Requested == "enabled" && a.isolation.Active != "full" {
		reasons = append(reasons, "handlerIsolation 为 enabled，但 full 模式未激活："+a.isolation.Reason)
	}
	if a.isolation.Active == "unhealthy" {
		reasons = append(reasons, "handlerIsolation 状态异常："+a.isolation.Reason)
	}
	if a.bpf != nil && a.bpf.initialized && !a.bpf.sweepDone {
		reasons = append(reasons, "初始 sweep 未完成")
	}
	if a.bpf != nil && a.bpf.initialized && !a.bpf.LSMReady() {
		reasons = append(reasons, "BPF LSM 链接未附加/未 pin")
	}
	a.reasons = dedupStrings(reasons)
	a.ready = len(a.reasons) == 0 && a.bpf != nil && a.bpf.initialized && a.st != nil
}

func dedupStrings(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func (a *Agent) reconcileLoop(ctx context.Context) {
	interval := a.cfg.ReconcileInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.stopCh:
			return
		case <-t.C:
			a.tryStartBPF()
			a.tryBindModule()
			a.refreshChecks()
		}
	}
}

func (a *Agent) snapshotStatus() agentapi.Status {
	a.mu.RLock()
	ready := a.ready
	reasons := append([]string(nil), a.reasons...)
	kernel := a.kernel
	host := a.host
	isolation := a.isolation
	bpf := a.bpf
	st := a.st
	var links []agentapi.LinkStatus
	var maps map[string]agentapi.MapStats
	stats := map[string]uint64{}
	sweepDone := false
	sweepCount := 0
	if bpf != nil {
		links = bpf.LinkStatuses()
		maps = bpf.MapCounts()
		stats = bpf.ReadStats()
		sweepDone = bpf.sweepDone
		sweepCount = bpf.sweepCount
	}
	bootID := a.bootID
	a.mu.RUnlock()

	status := agentapi.Status{
		Ready:            ready,
		Version:          a.cfg.Version,
		BootID:           bootID,
		Mode:             isolation.Active,
		Reasons:          reasons,
		HandlerIsolation: isolation,
		Kernel:           kernel,
		Host:             host,
		Links:            links,
		Maps:             maps,
		Stats:            stats,
		InitialSweepDone: sweepDone,
		SweepHostDevices: sweepCount,
		GeneratedAt:      time.Now().UTC(),
	}
	if st != nil {
		status.RegisteredPods = st.RegisteredPods()
	}
	if status.Mode == "" {
		status.Mode = "baseline"
	}
	return status
}
