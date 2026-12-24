package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
	"k8s.io/klog/v2"
)

// uinputDRAIOCBindMap is _IOW('U', 1, __u32) from kernel/uinput_dra_handler.
const uinputDRAIOCBindMap = uintptr(0x40045501)

func (a *Agent) setModuleBindErr(msg string) {
	a.mu.Lock()
	changed := a.isoBindErr != msg
	a.isoBindErr = msg
	now := time.Now()
	shouldLog := msg != "" && (changed || now.Sub(a.isoBindLogAt) > 30*time.Second)
	if shouldLog {
		a.isoBindLogAt = now
	}
	a.mu.Unlock()
	if shouldLog {
		klog.ErrorS(errors.New(msg), "将 owner map 绑定到内核模块失败")
	}
}

// openModuleDevice opens /dev/uinput_dra_handler. If the host /dev node is not
// directly usable from the container, it creates a temporary device node from
// the misc device's sysfs major:minor and unlinks it immediately after open.
func (a *Agent) openModuleDevice() (int, error) {
	cands := []string{}
	if a.cfg.ModuleDevPath != "" {
		cands = append(cands, a.cfg.ModuleDevPath)
	}
	if a.cfg.HostDevDir != "" {
		cands = append(cands, filepath.Join(a.cfg.HostDevDir, "uinput_dra_handler"))
	}
	var lastErr error
	for _, p := range cands {
		fd, err := unix.Open(p, unix.O_RDWR|unix.O_CLOEXEC, 0)
		if err == nil {
			return fd, nil
		}
		lastErr = err
	}

	devFile := filepath.Join(a.cfg.SysfsRoot, "class/misc", a.cfg.ModuleName, "dev")
	b, err := os.ReadFile(devFile)
	if err != nil {
		if lastErr != nil {
			return -1, fmt.Errorf("打开模块设备失败（%v）；读取 %s 失败：%w", lastErr, devFile, err)
		}
		return -1, err
	}
	parts := strings.Split(strings.TrimSpace(string(b)), ":")
	if len(parts) != 2 {
		return -1, fmt.Errorf("异常的 misc 设备内容 %q", string(b))
	}
	maj, err1 := strconv.ParseUint(parts[0], 10, 32)
	min, err2 := strconv.ParseUint(parts[1], 10, 32)
	if err1 != nil || err2 != nil {
		return -1, fmt.Errorf("解析 misc 设备 %q 失败", string(b))
	}
	dev := unix.Mkdev(uint32(maj), uint32(min))

	tmpDirs := []string{os.TempDir(), a.cfg.StateDir}
	var mkErr error
	for _, dir := range tmpDirs {
		node := filepath.Join(dir, fmt.Sprintf(".uinput_dra_handler-dev-%d", os.Getpid()))
		_ = os.Remove(node)
		if err := unix.Mknod(node, unix.S_IFCHR|0o600, int(dev)); err != nil {
			mkErr = err
			continue
		}
		fd, err := unix.Open(node, unix.O_RDWR|unix.O_CLOEXEC, 0)
		_ = os.Remove(node)
		if err == nil {
			return fd, nil
		}
		mkErr = err
	}
	if mkErr == nil {
		mkErr = lastErr
	}
	return -1, fmt.Errorf("创建模块设备节点失败：%v", mkErr)
}

// tryBindModule binds the agent's pinned input_owner BPF map into the optional
// kernel module once the module is loaded and not yet ready due to an unbound
// map. It is idempotent and called from the reconcile loop.
func (a *Agent) tryBindModule() {
	if a.cfg.HandlerIsolation == "disabled" {
		return
	}
	loaded, _, ready, reason, _ := readModuleParams(a.cfg)
	if !loaded {
		a.setModuleBindErr("")
		return
	}
	if ready == "Y" {
		a.setModuleBindErr("")
		return
	}
	// Only bind when the module reports it is waiting for the map; hook
	// failures or degraded ownership (unknown/missing) cannot be fixed here.
	if reason != "" && !strings.Contains(reason, "owner map 未绑定") {
		return
	}
	a.mu.RLock()
	bm := a.bpf
	a.mu.RUnlock()
	if bm == nil || !bm.initialized {
		return
	}
	m := bm.Map("input_owner")
	if m == nil {
		a.setModuleBindErr("input_owner map 未加载")
		return
	}
	devFD, err := a.openModuleDevice()
	if err != nil {
		a.setModuleBindErr(err.Error())
		return
	}
	defer unix.Close(devFD)
	ufd := uint32(m.FD())
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(devFD), uinputDRAIOCBindMap, uintptr(unsafe.Pointer(&ufd)))
	if errno != 0 {
		a.setModuleBindErr(fmt.Sprintf("ioctl 绑定 input_owner map 失败：%v", errno))
		return
	}
	a.setModuleBindErr("")
}
