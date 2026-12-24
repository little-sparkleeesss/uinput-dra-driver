package plugin

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"uinput-dra-driver/internal/cdi"
)

const (
	// DefaultHostDevDir is the default host /dev path.
	DefaultHostDevDir = "/dev"
	// DefaultHostGroupFile is the default host group database path.
	DefaultHostGroupFile = "/etc/group"
	// DefaultHostUdevDir is the default host udev database directory.
	DefaultHostUdevDir = "/run/udev"
	// DefaultInputGroupName is the default host group granting access to input devices.
	DefaultInputGroupName = "input"
)

// StatInfo is the subset of os.FileInfo needed by the host prerequisite
// checker. It lets tests provide synthetic stat results without creating
// device nodes.
type StatInfo interface {
	Mode() os.FileMode
	Sys() any
}

// FileSystem abstracts the filesystem operations used by HostChecker.
type FileSystem interface {
	Stat(name string) (StatInfo, error)
	ReadDirNames(name string) ([]string, error)
}

type osFileSystem struct{}

func (osFileSystem) Stat(name string) (StatInfo, error) {
	fi, err := os.Stat(name)
	if err != nil {
		return nil, err
	}
	return fi, nil
}

func (osFileSystem) ReadDirNames(name string) ([]string, error) {
	entries, err := os.ReadDir(name)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names, nil
}

// HostConfig configures which host paths are checked.
type HostConfig struct {
	// DevDir is the host /dev directory (default /dev).
	DevDir string
	// GroupFile is the host group database (default /etc/group).
	GroupFile string
	// UdevDir is the host udev database directory (default /run/udev).
	UdevDir string
	// InputGroupName is the host group used for input access (default input).
	InputGroupName string
	// FS overrides filesystem access (used by tests).
	FS FileSystem
}

// HostCheckResult is the outcome of checking the host prerequisites.
type HostCheckResult struct {
	// OK is true only if all prerequisites were met.
	OK bool
	// InputGID is the resolved host input group GID.
	InputGID uint32
	// InputGIDResolved is true if InputGID was successfully parsed.
	InputGIDResolved bool
	// Reasons contains human-readable failure reasons.
	Reasons []string
}

// Reason joins all failure reasons into one string.
func (r HostCheckResult) Reason() string {
	return strings.Join(r.Reasons, "; ")
}

// HostChecker verifies the host prerequisites for publishing and preparing the
// input device capability. It never modifies host state or permissions.
type HostChecker struct {
	cfg HostConfig
	fs  FileSystem
}

// NewHostChecker creates a checker, applying defaults for empty fields.
func NewHostChecker(cfg HostConfig) *HostChecker {
	if cfg.DevDir == "" {
		cfg.DevDir = DefaultHostDevDir
	}
	if cfg.GroupFile == "" {
		cfg.GroupFile = DefaultHostGroupFile
	}
	if cfg.UdevDir == "" {
		cfg.UdevDir = DefaultHostUdevDir
	}
	if cfg.InputGroupName == "" {
		cfg.InputGroupName = DefaultInputGroupName
	}
	if cfg.FS == nil {
		cfg.FS = osFileSystem{}
	}
	return &HostChecker{cfg: cfg, fs: cfg.FS}
}

// Config returns the resolved configuration.
func (c *HostChecker) Config() HostConfig {
	return c.cfg
}

// Check verifies all host prerequisites and returns every reason found.
func (c *HostChecker) Check() HostCheckResult {
	var res HostCheckResult

	gid, gidErr := LookupGroupGID(c.cfg.GroupFile, c.cfg.InputGroupName)
	if gidErr != nil {
		res.Reasons = append(res.Reasons, gidErr.Error())
	} else {
		res.InputGID = gid
		res.InputGIDResolved = true
	}

	devDir := c.cfg.DevDir
	c.checkCharDevice(filepath.Join(devDir, "uinput"), cdi.UinputMajor, cdi.UinputMinor, &res)
	c.checkCharDevice(filepath.Join(devDir, "uhid"), cdi.UhidMajor, cdi.UhidMinor, &res)

	inputDir := filepath.Join(devDir, "input")
	inputExists := c.checkInputDir(inputDir, gid, res.InputGIDResolved, &res)
	if inputExists && res.InputGIDResolved {
		c.checkEventNodes(inputDir, gid, &res)
	}

	c.checkUdevDir(c.cfg.UdevDir, &res)
	c.checkUdevDir(filepath.Join(c.cfg.UdevDir, "data"), &res)

	res.OK = len(res.Reasons) == 0
	return res
}

func (c *HostChecker) checkCharDevice(path string, wantMajor, wantMinor uint32, res *HostCheckResult) {
	fi, err := c.fs.Stat(path)
	if err != nil {
		res.Reasons = append(res.Reasons, fmt.Sprintf("stat %s：%v", path, err))
		return
	}
	if fi == nil {
		res.Reasons = append(res.Reasons, fmt.Sprintf("stat %s：文件信息为空", path))
		return
	}
	if fi.Mode()&os.ModeCharDevice == 0 {
		res.Reasons = append(res.Reasons, fmt.Sprintf("%s 不是字符设备（mode %04o）", path, fi.Mode().Perm()))
		return
	}
	st, ok := syscallStat(fi)
	if !ok {
		res.Reasons = append(res.Reasons, fmt.Sprintf("stat %s：缺少 syscall stat 信息", path))
		return
	}
	major, minor := deviceMajorMinor(uint64(st.Rdev))
	if major != wantMajor || minor != wantMinor {
		res.Reasons = append(res.Reasons, fmt.Sprintf("%s 是设备 %d:%d，期望 %d:%d", path, major, minor, wantMajor, wantMinor))
	}
}

func (c *HostChecker) checkInputDir(path string, gid uint32, gidResolved bool, res *HostCheckResult) bool {
	fi, err := c.fs.Stat(path)
	if err != nil {
		res.Reasons = append(res.Reasons, fmt.Sprintf("stat %s：%v", path, err))
		return false
	}
	if fi == nil {
		res.Reasons = append(res.Reasons, fmt.Sprintf("stat %s：文件信息为空", path))
		return false
	}
	if !fi.Mode().IsDir() {
		res.Reasons = append(res.Reasons, fmt.Sprintf("%s 不是目录", path))
		return false
	}
	perm := fi.Mode().Perm()
	if perm&0o001 != 0 {
		return true
	}
	if gidResolved {
		if st, ok := syscallStat(fi); ok && st.Gid == gid && perm&0o010 != 0 {
			return true
		}
		reason := fmt.Sprintf("%s 对非 root 容器不可遍历：mode %04o 缺少 other execute 及 input gid %d 的组执行权限", path, perm, gid)
		if st, ok := syscallStat(fi); ok {
			reason = fmt.Sprintf("%s 对非 root 容器不可遍历：mode %04o 缺少 other execute 及 input gid %d 的组执行权限（目录 gid=%d）", path, perm, gid, st.Gid)
		}
		res.Reasons = append(res.Reasons, reason)
		return true
	}
	res.Reasons = append(res.Reasons, fmt.Sprintf("%s 对非 root 容器不可遍历：mode %04o 缺少 other execute 且无法解析 input gid", path, perm))
	return true
}

func (c *HostChecker) checkEventNodes(inputDir string, gid uint32, res *HostCheckResult) {
	names, err := c.fs.ReadDirNames(inputDir)
	if err != nil {
		res.Reasons = append(res.Reasons, fmt.Sprintf("读取目录 %s 失败：%v", inputDir, err))
		return
	}
	found := false
	var detail string
	for _, name := range names {
		if !isEventNodeName(name) {
			continue
		}
		found = true
		path := filepath.Join(inputDir, name)
		fi, err := c.fs.Stat(path)
		if err != nil {
			if detail == "" {
				detail = fmt.Sprintf("%s: %v", name, err)
			}
			continue
		}
		if fi == nil {
			continue
		}
		perm := fi.Mode().Perm()
		st, ok := syscallStat(fi)
		if ok && st.Gid == gid && perm&0o060 == 0o060 {
			return
		}
		if detail == "" {
			if ok {
				detail = fmt.Sprintf("%s gid=%d mode=%04o", name, st.Gid, perm)
			} else {
				detail = fmt.Sprintf("%s mode=%04o（缺少 syscall stat 信息）", name, perm)
			}
		}
	}
	if !found {
		res.Reasons = append(res.Reasons, fmt.Sprintf("%s 中没有 event* 节点", inputDir))
		return
	}
	reason := fmt.Sprintf("没有任何 %s/event* 节点具有 gid %d 且组可读写权限", inputDir, gid)
	if detail != "" {
		reason += "（例如 " + detail + "）"
	}
	res.Reasons = append(res.Reasons, reason)
}

func (c *HostChecker) checkUdevDir(path string, res *HostCheckResult) {
	fi, err := c.fs.Stat(path)
	if err != nil {
		res.Reasons = append(res.Reasons, fmt.Sprintf("stat %s：%v", path, err))
		return
	}
	if fi == nil {
		res.Reasons = append(res.Reasons, fmt.Sprintf("stat %s：文件信息为空", path))
		return
	}
	if !fi.Mode().IsDir() {
		res.Reasons = append(res.Reasons, fmt.Sprintf("%s 不是目录", path))
		return
	}
	perm := fi.Mode().Perm()
	if perm&0o005 != 0o005 {
		res.Reasons = append(res.Reasons, fmt.Sprintf("%s 对 other 不可读/不可进入：mode %04o 缺少 other read+execute", path, perm))
	}
}

func isEventNodeName(name string) bool {
	const prefix = "event"
	if !strings.HasPrefix(name, prefix) || len(name) == len(prefix) {
		return false
	}
	for _, r := range name[len(prefix):] {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func syscallStat(fi StatInfo) (*syscall.Stat_t, bool) {
	if fi == nil || fi.Sys() == nil {
		return nil, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return nil, false
	}
	return st, true
}

// deviceMajorMinor decodes the Linux dev_t encoding used in syscall.Stat_t.Rdev.
func deviceMajorMinor(dev uint64) (uint32, uint32) {
	major := uint32(((dev & 0x00000000000fff00) >> 8) | ((dev & 0xfffff00000000000) >> 32))
	minor := uint32((dev & 0x00000000000000ff) | ((dev & 0x00000ffffff00000) >> 12))
	return major, minor
}

// LookupGroupGID reads the host group file and returns the GID of groupName.
func LookupGroupGID(path, groupName string) (uint32, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("读取宿主 group 文件 %s 失败：%w", path, err)
	}
	gid, err := ParseGroupGID(data, groupName)
	if err != nil {
		return 0, fmt.Errorf("宿主 group 文件 %s：%w", path, err)
	}
	return gid, nil
}

// ParseGroupGID parses an /etc/group formatted file and returns the GID of
// groupName. Missing, malformed or conflicting entries are errors.
func ParseGroupGID(content []byte, groupName string) (uint32, error) {
	if groupName == "" {
		return 0, errors.New("组名为空")
	}
	var foundGID uint32
	found := false
	for i, raw := range strings.Split(string(content), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) == 0 || fields[0] != groupName {
			continue
		}
		if len(fields) < 3 {
			return 0, fmt.Errorf("第 %d 行：组 %q 的条目格式错误", i+1, groupName)
		}
		gid64, err := strconv.ParseUint(fields[2], 10, 32)
		if err != nil {
			return 0, fmt.Errorf("第 %d 行：组 %q 的 gid %q 无效：%w", i+1, groupName, fields[2], err)
		}
		gid := uint32(gid64)
		if found && gid != foundGID {
			return 0, fmt.Errorf("组 %q 存在冲突的 gid：%d 与 %d", groupName, foundGID, gid)
		}
		found = true
		foundGID = gid
	}
	if !found {
		return 0, fmt.Errorf("找不到组 %q", groupName)
	}
	return foundGID, nil
}
