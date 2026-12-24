package testapp

import (
	"os"
	"strconv"
	"strings"
	"syscall"
)

// CgroupEntry is one line of /proc/self/cgroup.
type CgroupEntry struct {
	Hierarchy   string `json:"hierarchy"`
	Controllers string `json:"controllers"`
	Path        string `json:"path"`
}

// SelfInfo is the JSON result of the info subcommand.
type SelfInfo struct {
	OK            bool          `json:"ok"`
	Action        string        `json:"action"`
	PID           int           `json:"pid"`
	UID           int           `json:"uid"`
	EUID          int           `json:"euid"`
	GID           int           `json:"gid"`
	EGID          int           `json:"egid"`
	Groups        []int         `json:"groups"`
	CapInh        string        `json:"capInh"`
	CapPrm        string        `json:"capPrm"`
	CapEff        string        `json:"capEff"`
	CapBnd        string        `json:"capBnd"`
	CapAmb        string        `json:"capAmb"`
	NoNewPrivs    string        `json:"noNewPrivs,omitempty"`
	Seccomp       string        `json:"seccomp,omitempty"`
	SELinux       string        `json:"selinux"`
	SELinuxError  string        `json:"selinuxError,omitempty"`
	Cgroup        string        `json:"cgroup"`
	CgroupPath    string        `json:"cgroupPath"`
	CgroupEntries []CgroupEntry `json:"cgroupEntries"`
	UIDMap        string        `json:"uidMap"`
	GIDMap        string        `json:"gidMap"`
	UIDMapRaw     string        `json:"uid_map"`
	GIDMapRaw     string        `json:"gid_map"`
	StatusError   string        `json:"statusError,omitempty"`
}

func parseStatusFields(data string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(data, "\n") {
		line = strings.TrimRight(line, "\r")
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		out[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return out
}

func parseProcGroups(statusGroups string) []int {
	fields := strings.Fields(statusGroups)
	groups := make([]int, 0, len(fields))
	for _, f := range fields {
		n, err := strconv.Atoi(f)
		if err != nil {
			continue
		}
		groups = append(groups, n)
	}
	return groups
}

// ReadSelfInfo gathers process credentials, capabilities, SELinux label and
// cgroup placement from /proc/self.
func ReadSelfInfo() SelfInfo {
	info := SelfInfo{
		OK:            true,
		Action:        "info",
		PID:           os.Getpid(),
		UID:           os.Getuid(),
		EUID:          os.Geteuid(),
		GID:           os.Getgid(),
		EGID:          os.Getegid(),
		Groups:        []int{},
		CgroupEntries: []CgroupEntry{},
	}

	statusData, err := os.ReadFile("/proc/self/status")
	if err != nil {
		info.StatusError = err.Error()
	} else {
		fields := parseStatusFields(string(statusData))
		groups := parseProcGroups(fields["Groups"])
		if groups != nil {
			info.Groups = groups
		}
		info.CapInh = fields["CapInh"]
		info.CapPrm = fields["CapPrm"]
		info.CapEff = fields["CapEff"]
		info.CapBnd = fields["CapBnd"]
		info.CapAmb = fields["CapAmb"]
		info.NoNewPrivs = fields["NoNewPrivs"]
		info.Seccomp = fields["Seccomp"]
	}
	if len(info.Groups) == 0 {
		if groups, gerr := syscall.Getgroups(); gerr == nil {
			info.Groups = groups
		}
	}

	if label, err := os.ReadFile("/proc/self/attr/current"); err == nil {
		info.SELinux = strings.TrimRight(string(label), "\x00\r\n ")
	} else {
		info.SELinuxError = err.Error()
	}

	if data, err := os.ReadFile("/proc/self/cgroup"); err == nil {
		raw := strings.TrimRight(string(data), "\r\n")
		info.Cgroup = raw
		for _, line := range strings.Split(raw, "\n") {
			if line == "" {
				continue
			}
			parts := strings.SplitN(line, ":", 3)
			if len(parts) != 3 {
				continue
			}
			e := CgroupEntry{Hierarchy: parts[0], Controllers: parts[1], Path: parts[2]}
			info.CgroupEntries = append(info.CgroupEntries, e)
			if parts[0] == "0" && parts[1] == "" {
				info.CgroupPath = parts[2]
			} else if info.CgroupPath == "" {
				info.CgroupPath = parts[2]
			}
		}
	}

	if data, err := os.ReadFile("/proc/self/uid_map"); err == nil {
		info.UIDMap = strings.TrimRight(string(data), "\r\n")
	}
	if data, err := os.ReadFile("/proc/self/gid_map"); err == nil {
		info.GIDMap = strings.TrimRight(string(data), "\r\n")
	}
	info.UIDMapRaw = info.UIDMap
	info.GIDMapRaw = info.GIDMap
	return info
}
