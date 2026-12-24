package agent

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"uinput-dra-driver/internal/agentapi"
)

// ParsePodUID parses a 36-char Kubernetes UID (hex with '-' separators; '_'
// is accepted as a systemd-escaped separator on input) into 16 bytes and
// returns the canonical lowercase dashed form.
func ParsePodUID(s string) ([16]byte, string, error) {
	var out [16]byte
	if len(s) != 36 {
		return out, "", fmt.Errorf("UID 长度无效：%d", len(s))
	}
	canon := []byte(strings.ToLower(s))
	oi := 0
	hi := -1
	for i := 0; i < 36; i++ {
		c := canon[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' && c != '_' {
				return out, "", fmt.Errorf("UID 分隔符位置无效：%d", i)
			}
			canon[i] = '-'
			continue
		}
		var v int
		switch {
		case c >= '0' && c <= '9':
			v = int(c - '0')
		case c >= 'a' && c <= 'f':
			v = int(c-'a') + 10
		default:
			return out, "", fmt.Errorf("UID 字符无效：位置 %d", i)
		}
		if hi < 0 {
			hi = v
		} else {
			if oi < 16 {
				out[oi] = byte((hi << 4) | v)
			}
			oi++
			hi = -1
		}
	}
	if oi != 16 {
		return out, "", errors.New("无效的 UID")
	}
	return out, string(canon), nil
}

// FormatPodUID formats 16 UID bytes as canonical lowercase dashed UUID.
func FormatPodUID(b [16]byte) string {
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// ResolveInputGID parses a host group file (e.g. /etc/group) and returns the
// numeric gid of groupName.
func ResolveInputGID(groupFile, groupName string) (uint32, error) {
	f, err := os.Open(groupFile)
	if err != nil {
		return 0, fmt.Errorf("打开宿主 group 文件 %s 失败：%w", groupFile, err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, ":")
		if len(parts) < 3 || parts[0] != groupName {
			continue
		}
		gid, err := strconv.ParseUint(parts[2], 10, 32)
		if err != nil {
			return 0, fmt.Errorf("组 %q 的 gid %q 无效：%w", groupName, parts[2], err)
		}
		return uint32(gid), nil
	}
	if err := sc.Err(); err != nil {
		return 0, fmt.Errorf("读取 %s 失败：%w", groupFile, err)
	}
	return 0, fmt.Errorf("在 %s 中找不到组 %q", groupFile, groupName)
}

type statInfo struct {
	mode  uint32
	uid   uint32
	gid   uint32
	rdev  uint64
	isDir bool
	isChr bool
}

func lstatInfo(path string) (statInfo, error) {
	st := &unix.Stat_t{}
	if err := unix.Lstat(path, st); err != nil {
		return statInfo{}, err
	}
	return statInfo{
		mode:  st.Mode,
		uid:   st.Uid,
		gid:   st.Gid,
		rdev:  uint64(st.Rdev),
		isDir: st.Mode&unix.S_IFMT == unix.S_IFDIR,
		isChr: st.Mode&unix.S_IFMT == unix.S_IFCHR,
	}, nil
}

func (s statInfo) perm() uint32 { return s.mode & 0o777 }

// CheckHost verifies the host input prerequisites that the DRA injection and
// container access depend on. It never modifies host state.
func CheckHost(cfg Config) (agentapi.HostStatus, []string) {
	var st agentapi.HostStatus
	var reasons []string

	gid, err := ResolveInputGID(cfg.HostGroupFile, cfg.InputGroupName)
	if err != nil {
		st.Error = err.Error()
		reasons = append(reasons, "解析 input 组："+err.Error())
	} else {
		st.InputGID = gid
		st.InputGroupName = cfg.InputGroupName
	}

	checkDev := func(name string, wantMajor, wantMinor uint32) (bool, uint32, uint32, string) {
		p := filepath.Join(cfg.HostDevDir, name)
		info, err := lstatInfo(p)
		if err != nil {
			return false, 0, 0, fmt.Sprintf("%s：%v", p, err)
		}
		if !info.isChr {
			return false, 0, 0, fmt.Sprintf("%s：不是字符设备", p)
		}
		maj := unix.Major(info.rdev)
		min := unix.Minor(info.rdev)
		if maj != wantMajor || min != wantMinor {
			return false, maj, min, fmt.Sprintf("%s：期望 %d:%d，实际 %d:%d", p, wantMajor, wantMinor, maj, min)
		}
		return true, maj, min, ""
	}

	ok, maj, min, msg := checkDev("uinput", 10, 223)
	st.DevUinput = ok
	st.UinputMajor, st.UinputMinor = maj, min
	if !ok {
		reasons = append(reasons, msg)
	}
	ok, maj, min, msg = checkDev("uhid", 10, 239)
	st.DevUhid = ok
	st.UhidMajor, st.UhidMinor = maj, min
	if !ok {
		reasons = append(reasons, msg)
	}

	inputDir := filepath.Join(cfg.HostDevDir, "input")
	if info, err := lstatInfo(inputDir); err != nil {
		reasons = append(reasons, fmt.Sprintf("%s：%v", inputDir, err))
	} else if !info.isDir {
		reasons = append(reasons, fmt.Sprintf("%s：不是目录", inputDir))
	} else {
		st.DevInput = true
		traversable := info.perm()&0o001 != 0 || (info.perm()&0o010 != 0 && info.gid == gid)
		if !traversable {
			reasons = append(reasons, fmt.Sprintf("%s：非 root 容器 uid 无法遍历（mode %04o gid %d，input gid %d）", inputDir, info.perm(), info.gid, gid))
		}
	}

	// Verify /dev/input/event* baseline: gid == input gid and group rw.
	eventFound := 0
	if entries, err := os.ReadDir(inputDir); err == nil {
		for _, e := range entries {
			name := e.Name()
			if !strings.HasPrefix(name, "event") {
				continue
			}
			p := filepath.Join(inputDir, name)
			info, err := lstatInfo(p)
			if err != nil {
				reasons = append(reasons, fmt.Sprintf("%s：%v", p, err))
				continue
			}
			if !info.isChr || unix.Major(info.rdev) != InputMajor {
				reasons = append(reasons, fmt.Sprintf("%s：不是 major-13 字符设备", p))
				continue
			}
			eventFound++
			if gid != 0 && info.gid != gid {
				reasons = append(reasons, fmt.Sprintf("%s：gid %d 与 input gid %d 不一致", p, info.gid, gid))
			}
			if info.perm()&0o060 != 0o060 {
				reasons = append(reasons, fmt.Sprintf("%s：组不可读写（mode %04o）", p, info.perm()))
			}
		}
	}
	if eventFound == 0 {
		reasons = append(reasons, fmt.Sprintf("未找到 %s/event* 节点，无法校验宿主输入基线", inputDir))
	}

	udevDir := cfg.HostUdevDir
	if info, err := lstatInfo(udevDir); err != nil {
		reasons = append(reasons, fmt.Sprintf("%s：%v", udevDir, err))
	} else {
		st.RunUdev = true
		if info.perm()&0o005 != 0o005 {
			reasons = append(reasons, fmt.Sprintf("%s：非 root uid 不可读/不可进入（mode %04o）", udevDir, info.perm()))
		}
		dataDir := filepath.Join(udevDir, "data")
		if dinfo, err := lstatInfo(dataDir); err != nil {
			reasons = append(reasons, fmt.Sprintf("%s：%v", dataDir, err))
		} else if dinfo.perm()&0o005 != 0o005 {
			reasons = append(reasons, fmt.Sprintf("%s：非 root uid 不可读/不可进入（mode %04o）", dataDir, dinfo.perm()))
		} else if entries, err := os.ReadDir(dataDir); err == nil {
			checked := 0
			for _, e := range entries {
				name := e.Name()
				if !(strings.HasPrefix(name, "c13:") || strings.HasPrefix(name, "+input:")) {
					continue
				}
				fi, err := lstatInfo(filepath.Join(dataDir, name))
				if err != nil {
					continue
				}
				checked++
				if fi.perm()&0o004 == 0 {
					reasons = append(reasons, fmt.Sprintf("%s/%s：非全局可读（mode %04o）", dataDir, name, fi.perm()))
					break
				}
			}
			_ = checked
		}
	}
	return st, reasons
}

// CheckKernel verifies the kernel feature prerequisites. Actual BPF loading
// is validated separately by the loader.
func CheckKernel(cfg Config) (agentapi.KernelStatus, []string) {
	var st agentapi.KernelStatus
	var reasons []string

	rel, _ := os.ReadFile(filepath.Join(cfg.ProcRoot, "sys/kernel/osrelease"))
	st.Release = strings.TrimSpace(string(rel))
	if st.Release == "" {
		reasons = append(reasons, "无法读取 /proc/sys/kernel/osrelease")
	}

	lsmPath := filepath.Join(cfg.SysfsRoot, "kernel/security/lsm")
	if b, err := os.ReadFile(lsmPath); err == nil {
		st.LSMList = strings.TrimSpace(string(b))
		for _, f := range strings.Split(st.LSMList, ",") {
			if strings.TrimSpace(f) == "bpf" {
				st.BPFLSM = true
			}
		}
		if !st.BPFLSM {
			reasons = append(reasons, fmt.Sprintf("%s（%q）中未包含 bpf；内核 CONFIG_BPF_LSM / lsm= 必须包含 bpf", lsmPath, st.LSMList))
		}
	} else {
		reasons = append(reasons, fmt.Sprintf("读取 %s 失败：%v（CONFIG_BPF_LSM / CONFIG_SECURITY）", lsmPath, err))
	}

	if fi, err := os.Stat(cfg.BTFPath); err != nil || fi.Size() == 0 {
		reasons = append(reasons, fmt.Sprintf("内核 BTF %s 不可读或为空：%v", cfg.BTFPath, err))
	} else {
		st.BTF = true
	}

	// cgroup v2 unified mount check: statfs on <sysfs>/fs/cgroup (works both
	// on the host directly and with host /sys mounted elsewhere), fallback to
	// parsing /proc/mounts.
	const cgroup2Magic = 0x63677270
	var cst unix.Statfs_t
	if err := unix.Statfs(filepath.Join(cfg.SysfsRoot, "fs/cgroup"), &cst); err == nil && cst.Type == cgroup2Magic {
		st.CgroupV2 = true
	}
	if !st.CgroupV2 {
		if b, err := os.ReadFile(filepath.Join(cfg.ProcRoot, "mounts")); err == nil {
			for _, line := range strings.Split(string(b), "\n") {
				fields := strings.Fields(line)
				if len(fields) >= 3 && fields[2] == "cgroup2" && fields[1] == "/sys/fs/cgroup" {
					st.CgroupV2 = true
				}
			}
		}
	}
	if !st.CgroupV2 {
		reasons = append(reasons, "cgroup2 未挂载于 /sys/fs/cgroup")
	}

	if f, err := os.Open(filepath.Join(cfg.ProcRoot, "kallsyms")); err == nil {
		buf := make([]byte, 64)
		n, _ := f.Read(buf)
		f.Close()
		if n > 0 {
			st.KallsymsOK = true
		} else {
			reasons = append(reasons, "无法读取 /proc/kallsyms 以进行诊断")
		}
	} else {
		reasons = append(reasons, "无法读取 /proc/kallsyms 以进行诊断")
	}

	if b, err := os.ReadFile(filepath.Join(cfg.SysfsRoot, "kernel/security/lockdown")); err == nil {
		st.Lockdown = strings.TrimSpace(string(b))
	}
	return st, reasons
}
