package agent

import "time"

// Config controls the node eBPF agent.
type Config struct {
	SocketPath     string
	StateDir       string
	BPFPinDir      string // e.g. /sys/fs/bpf/uinput-dra
	SysfsRoot      string // e.g. /sys
	ProcRoot       string // e.g. /proc
	BTFPath        string // e.g. /sys/kernel/btf/vmlinux
	HostDevDir     string // host /dev (may be /host/dev in a container)
	HostGroupFile  string // host /etc/group
	HostUdevDir    string // host /run/udev
	InputGroupName string

	HandlerIsolation string // auto|enabled|disabled
	ModuleName       string // optional kernel module name
	ModuleSysfsDir   string // /sys/module/<name> by default
	ModuleDevPath    string // optional /dev/uinput_dra_handler path

	EnableUeventRelay bool
	ReconcileInterval time.Duration
	HealthInterval    time.Duration

	PodMapSize   uint32
	HidMapSize   uint32
	InputMapSize uint32
	MinorMapSize uint32

	Version string
}

// DefaultConfig returns the default node agent configuration.
func DefaultConfig() Config {
	return Config{
		SocketPath:        "/var/lib/uinput-dra/agent.sock",
		StateDir:          "/var/lib/uinput-dra",
		BPFPinDir:         "/sys/fs/bpf/uinput-dra",
		SysfsRoot:         "/sys",
		ProcRoot:          "/proc",
		BTFPath:           "/sys/kernel/btf/vmlinux",
		HostDevDir:        "/dev",
		HostGroupFile:     "/etc/group",
		HostUdevDir:       "/run/udev",
		InputGroupName:    "input",
		HandlerIsolation:  "auto",
		ModuleName:        "uinput_dra_handler",
		ModuleDevPath:     "/dev/uinput_dra_handler",
		EnableUeventRelay: true,
		ReconcileInterval: 2 * time.Second,
		HealthInterval:    2 * time.Second,
		PodMapSize:        4096,
		HidMapSize:        16384,
		InputMapSize:      16384,
		MinorMapSize:      4096,
		Version:           "0.1.0",
	}
}
