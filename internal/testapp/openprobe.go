package testapp

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// OpenMode is a parsed access mode for device opening.
type OpenMode struct {
	Canonical string // "rw", "ro", "wo"
	Access    int    // syscall.O_RDWR / O_RDONLY / O_WRONLY
}

// ParseOpenMode parses --flags/--mode values. The empty string defaults to rw.
func ParseOpenMode(s string) (OpenMode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "rw", "rdwr", "r+":
		return OpenMode{Canonical: "rw", Access: syscall.O_RDWR}, nil
	case "ro", "r", "read":
		return OpenMode{Canonical: "ro", Access: syscall.O_RDONLY}, nil
	case "wo", "w", "write":
		return OpenMode{Canonical: "wo", Access: syscall.O_WRONLY}, nil
	default:
		return OpenMode{}, fmtErrorf("无效的 flags %q（需要 rw 或 ro）", s)
	}
}

// TryOpen opens path with the given mode. Non-blocking and close-on-exec are
// always applied; non-blocking prevents a probe from hanging on odd devices.
func TryOpen(path string, mode OpenMode, nonblock bool) (int, error) {
	flags := mode.Access | syscall.O_CLOEXEC
	if nonblock {
		flags |= syscall.O_NONBLOCK
	}
	return syscall.Open(path, flags, 0)
}

// OpenResult is the JSON result of the open subcommand.
type OpenResult struct {
	OK        bool   `json:"ok"`
	Action    string `json:"action"`
	Path      string `json:"path"`
	Flags     string `json:"flags"`
	Opened    bool   `json:"opened"`
	Errno     int    `json:"errno"`
	ErrnoNum  int    `json:"errnoNum"`
	ErrnoName string `json:"errnoName"`
	Error     string `json:"error"`
}

// OpenDevice opens path, optionally holds it open for hold, and reports the
// outcome without failing on permission errors.
func OpenDevice(path string, mode OpenMode, hold time.Duration) OpenResult {
	res := OpenResult{
		Action: "open",
		Path:   path,
		Flags:  mode.Canonical,
	}
	fd, err := TryOpen(path, mode, true)
	if err != nil {
		res.Errno = ErrnoNum(err)
		res.ErrnoNum = res.Errno
		res.ErrnoName = ErrnoName(err)
		res.Error = err.Error()
		return res
	}
	if hold > 0 {
		time.Sleep(hold)
	}
	syscall.Close(fd)
	res.OK = true
	res.Opened = true
	return res
}

// ProbeOptions configures ProbeDir.
type ProbeOptions struct {
	Dir      string
	Flags    string
	All      bool
	ListOnly bool
}

// ProbeEntry is one directory entry reported by the probe subcommand.
type ProbeEntry struct {
	Path      string  `json:"path"`
	Name      string  `json:"name"`
	Opened    *bool   `json:"opened,omitempty"`
	Errno     *int    `json:"errno,omitempty"`
	ErrnoNum  *int    `json:"errnoNum,omitempty"`
	ErrnoName *string `json:"errnoName,omitempty"`
}

// ProbeResult is the JSON result of the probe subcommand.
type ProbeResult struct {
	OK        bool         `json:"ok"`
	Action    string       `json:"action"`
	Dir       string       `json:"dir"`
	Flags     string       `json:"flags"`
	ListOnly  bool         `json:"listOnly"`
	Results   []ProbeEntry `json:"results"`
	Errno     int          `json:"errno"`
	ErrnoNum  int          `json:"errnoNum"`
	ErrnoName string       `json:"errnoName"`
	Error     string       `json:"error,omitempty"`
}

func probeNameMatch(name string, all bool) bool {
	if strings.HasPrefix(name, "event") {
		return true
	}
	if !all {
		return false
	}
	return strings.HasPrefix(name, "mouse") || name == "mice" || strings.HasPrefix(name, "js")
}

// ProbeDir enumerates input nodes in dir (lexicographically) and, unless
// ListOnly is set, attempts a non-blocking open of each.
func ProbeDir(opts ProbeOptions) ProbeResult {
	dir := opts.Dir
	if dir == "" {
		dir = "/dev/input"
	}
	mode, err := ParseOpenMode(opts.Flags)
	if err != nil {
		// Callers normally validate earlier; report as an operation error.
		res := ProbeResult{Action: "probe", Dir: dir, Results: []ProbeEntry{}}
		res.Error = err.Error()
		return res
	}
	res := ProbeResult{
		Action:   "probe",
		Dir:      dir,
		Flags:    mode.Canonical,
		ListOnly: opts.ListOnly,
		Results:  []ProbeEntry{},
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		res.Errno = ErrnoNum(err)
		res.ErrnoNum = res.Errno
		res.ErrnoName = ErrnoName(err)
		res.Error = err.Error()
		return res
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if probeNameMatch(e.Name(), opts.All) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for _, name := range names {
		path := filepath.Join(dir, name)
		entry := ProbeEntry{Path: path, Name: name}
		if !opts.ListOnly {
			fd, err := TryOpen(path, mode, true)
			opened := err == nil
			if opened {
				syscall.Close(fd)
			}
			errno := ErrnoNum(err)
			errnoNum := errno
			errnoName := ErrnoName(err)
			entry.Opened = &opened
			entry.Errno = &errno
			entry.ErrnoNum = &errnoNum
			entry.ErrnoName = &errnoName
		}
		res.Results = append(res.Results, entry)
	}
	res.OK = true
	return res
}

// MakeDev encodes (major, minor) into a Linux dev_t using the same glibc
// layout as makedev()/new_encode_dev().
func MakeDev(major, minor uint32) uint64 {
	return uint64(minor&0xff) |
		(uint64(major&0xfff) << 8) |
		((uint64(minor) &^ uint64(0xff)) << 12) |
		((uint64(major) &^ uint64(0xfff)) << 32)
}

// DecodeDev decodes a Linux dev_t into major and minor.
func DecodeDev(dev uint64) (major, minor uint32) {
	major = uint32(((dev >> 8) & 0xfff) | ((dev >> 32) &^ uint64(0xfff)))
	minor = uint32((dev & 0xff) | ((dev >> 12) &^ uint64(0xff)))
	return major, minor
}

// MknodOpenOptions configures MknodOpen.
type MknodOpenOptions struct {
	Major  int
	Minor  int
	Path   string
	TmpDir string
	Flags  string
	HoldMs int
}

// MknodResult is the JSON result of the mknod-open subcommand.
type MknodResult struct {
	OK             bool   `json:"ok"`
	Action         string `json:"action"`
	Path           string `json:"path"`
	Major          int    `json:"major"`
	Minor          int    `json:"minor"`
	Dev            uint64 `json:"dev"`
	Flags          string `json:"flags"`
	MknodOK        bool   `json:"mknodOk"`
	MknodErrno     int    `json:"mknodErrno"`
	MknodErrnoName string `json:"mknodErrnoName"`
	MknodError     string `json:"mknodError,omitempty"`
	Opened         bool   `json:"opened"`
	Errno          int    `json:"errno"`
	ErrnoNum       int    `json:"errnoNum"`
	ErrnoName      string `json:"errnoName"`
	Error          string `json:"error,omitempty"`
}

// MknodOpen creates a temporary character device node with mknod(2), opens
// it, and removes the node again. It clearly separates mknod failures (e.g.
// missing CAP_MKNOD) from open failures (e.g. EACCES from LSM/device cgroup).
func MknodOpen(opts MknodOpenOptions) MknodResult {
	res := MknodResult{
		Action: "mknod-open",
		Major:  opts.Major,
		Minor:  opts.Minor,
	}
	if opts.Major < 0 || opts.Minor < 0 {
		res.Error = "major 和 minor 必须 >= 0"
		return res
	}
	mode, err := ParseOpenMode(opts.Flags)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.Flags = mode.Canonical
	path := opts.Path
	if path == "" {
		tmp := opts.TmpDir
		if tmp == "" {
			tmp = "/tmp"
		}
		path = filepath.Join(tmp, fmt.Sprintf("testctl-input-%d", opts.Minor))
	}
	res.Path = path
	dev := MakeDev(uint32(opts.Major), uint32(opts.Minor))
	res.Dev = dev

	if err := syscall.Mknod(path, syscall.S_IFCHR|0600, int(dev)); err != nil {
		res.MknodErrno = ErrnoNum(err)
		res.MknodErrnoName = ErrnoName(err)
		res.MknodError = err.Error()
		res.Errno = res.MknodErrno
		res.ErrnoNum = res.MknodErrno
		res.ErrnoName = res.MknodErrnoName
		res.Error = "mknod 失败：" + err.Error()
		return res
	}
	res.MknodOK = true
	defer syscall.Unlink(path)

	fd, err := TryOpen(path, mode, true)
	if err != nil {
		res.Errno = ErrnoNum(err)
		res.ErrnoNum = res.Errno
		res.ErrnoName = ErrnoName(err)
		res.Error = err.Error()
		return res
	}
	if opts.HoldMs > 0 {
		time.Sleep(time.Duration(opts.HoldMs) * time.Millisecond)
	}
	syscall.Close(fd)
	res.OK = true
	res.Opened = true
	return res
}

// BindMountOpenOptions configures BindMountOpen.
type BindMountOpenOptions struct {
	Src    string
	Dir    string
	Flags  string
	HoldMs int
	Keep   bool // leave mount in place (debug only; not exposed by CLI)
}

// BindMountResult is the JSON result of the bind-mount-open subcommand.
type BindMountResult struct {
	OK             bool   `json:"ok"`
	Action         string `json:"action"`
	Src            string `json:"src"`
	Dir            string `json:"dir"`
	Target         string `json:"target"`
	Flags          string `json:"flags"`
	MountOK        bool   `json:"mountOk"`
	MountErrno     int    `json:"mountErrno"`
	MountErrnoNum  int    `json:"mountErrnoNum"`
	MountErrnoName string `json:"mountErrnoName"`
	MountError     string `json:"mountError,omitempty"`
	Opened         bool   `json:"opened"`
	Errno          int    `json:"errno"`
	ErrnoNum       int    `json:"errnoNum"`
	ErrnoName      string `json:"errnoName"`
	Error          string `json:"error,omitempty"`
	Cleaned        bool   `json:"cleaned"`
}

// BindMountOpen bind-mounts a single source path (typically a character device
// node) to a temporary file under Dir, opens the mount target, and cleans the
// mount up again.
func BindMountOpen(opts BindMountOpenOptions) (res BindMountResult) {
	res = BindMountResult{
		Action: "bind-mount-open",
		Src:    opts.Src,
		Dir:    opts.Dir,
	}
	mode, err := ParseOpenMode(opts.Flags)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.Flags = mode.Canonical
	if opts.Src == "" {
		res.Error = "必须提供 src 路径"
		return res
	}
	dir := opts.Dir
	if dir == "" {
		dir = fmt.Sprintf("/tmp/testctl-mnt-%d", os.Getpid())
		res.Dir = dir
	}
	base := filepath.Base(filepath.Clean(opts.Src))
	if base == "." || base == "/" || base == "" {
		res.Error = fmt.Sprintf("无法从 %q 推导挂载目标名", opts.Src)
		return res
	}
	target := filepath.Join(dir, base)
	res.Target = target

	createdDir := false
	if st, err := os.Stat(dir); err != nil {
		if !os.IsNotExist(err) {
			res.Errno = ErrnoNum(err)
			res.ErrnoNum = res.Errno
			res.ErrnoName = ErrnoName(err)
			res.Error = "stat 目录失败：" + err.Error()
			return res
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			res.Errno = ErrnoNum(err)
			res.ErrnoNum = res.Errno
			res.ErrnoName = ErrnoName(err)
			res.Error = "mkdir 失败：" + err.Error()
			return res
		}
		createdDir = true
	} else if !st.IsDir() {
		res.Error = fmt.Sprintf("%s 已存在且不是目录", dir)
		return res
	}

	createdTarget := false
	fd, err := syscall.Open(target, syscall.O_RDWR|syscall.O_CREAT|syscall.O_EXCL|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0o600)
	if err == syscall.EEXIST {
		fd, err = syscall.Open(target, syscall.O_RDWR|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
	} else if err == nil {
		createdTarget = true
	}
	if err != nil {
		res.Errno = ErrnoNum(err)
		res.ErrnoNum = res.Errno
		res.ErrnoName = ErrnoName(err)
		res.Error = "创建挂载目标失败：" + err.Error()
		if createdDir {
			os.Remove(dir)
		}
		return res
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		syscall.Close(fd)
		res.Errno = ErrnoNum(err)
		res.ErrnoNum = res.Errno
		res.ErrnoName = ErrnoName(err)
		res.Error = "fstat 挂载目标失败：" + err.Error()
		if createdTarget {
			syscall.Unlink(target)
		}
		if createdDir {
			os.Remove(dir)
		}
		return res
	}
	syscall.Close(fd)
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG {
		res.Error = fmt.Sprintf("%s 不是普通文件", target)
		if createdTarget {
			syscall.Unlink(target)
		}
		if createdDir {
			os.Remove(dir)
		}
		return res
	}

	mounted := false
	cleaned := false
	cleanup := func() {
		if opts.Keep || cleaned {
			return
		}
		okCleanup := true
		if mounted {
			if err := syscall.Unmount(target, syscall.MNT_DETACH); err != nil && err != syscall.EINVAL {
				okCleanup = false
			} else {
				mounted = false
			}
		}
		if !mounted {
			if createdTarget {
				if err := syscall.Unlink(target); err != nil && err != syscall.ENOENT {
					okCleanup = false
				}
			}
			if createdDir {
				if err := syscall.Rmdir(dir); err != nil && err != syscall.ENOENT && err != syscall.ENOTEMPTY {
					okCleanup = false
				}
			}
		}
		cleaned = true
		res.Cleaned = okCleanup
	}
	defer cleanup()

	if err := syscall.Mount(opts.Src, target, "", syscall.MS_BIND, ""); err != nil {
		res.MountErrno = ErrnoNum(err)
		res.MountErrnoNum = res.MountErrno
		res.MountErrnoName = ErrnoName(err)
		res.MountError = err.Error()
		res.Errno = res.MountErrno
		res.ErrnoNum = res.MountErrno
		res.ErrnoName = res.MountErrnoName
		res.Error = "mount 失败：" + err.Error()
		return res
	}
	res.MountOK = true
	mounted = true

	fd, err = TryOpen(target, mode, true)
	if err != nil {
		res.Errno = ErrnoNum(err)
		res.ErrnoNum = res.Errno
		res.ErrnoName = ErrnoName(err)
		res.Error = err.Error()
		return res
	}
	if opts.HoldMs > 0 {
		time.Sleep(time.Duration(opts.HoldMs) * time.Millisecond)
	}
	syscall.Close(fd)
	res.OK = true
	res.Opened = true
	return res
}
