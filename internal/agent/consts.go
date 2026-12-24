package agent

import "fmt"

// Must match bpf/uinput_dra.h.
const (
	OwnerUnknown      = 0
	OwnerHost         = 1
	OwnerPod          = 2
	OwnerUnregistered = 3

	NodeUnknown = 0
	NodeEvdev   = 1
	NodeLegacy  = 2

	InputMajor         = 13
	EvdevLegacyMin     = 64
	EvdevLegacyMax     = 95
	LegacyJoyMin       = 0
	LegacyJoyMax       = 15
	LegacyMouseMin     = 32
	LegacyMouseMax     = 63
	DynamicMinorMin    = 256
	DynamicMinorMax    = 1023
	MaxCgroupDepth     = 16
	LayoutVersionValue = 1

	StateSweepDone     = 0
	StateLayoutVersion = 1
)

// Stat indices (must match enum stat_id in bpf/uinput_dra.h).
const (
	StatOpenAllowed = iota
	StatOpenDeniedUnknownMinor
	StatOpenDeniedOwnerMismatch
	StatOpenDeniedOwnerUnknown
	StatOpenDeniedOtherContainer
	StatClassHost
	StatClassPod
	StatClassOther
	StatMinorUpdateFail
	StatMinorWriteEvdev
	StatMinorWriteLegacy
	StatMinorWriteUnknownDev
	StatMinorDelete
	StatMinorCleanMismatch
	StatInputMapUpdateFail
	StatHidMapUpdateFail
	StatHidParentUntracked
	StatClassPathReadFail
	statCount
)

var statNames = []string{
	StatOpenAllowed:              "open_allowed",
	StatOpenDeniedUnknownMinor:   "open_denied_unknown_minor",
	StatOpenDeniedOwnerMismatch:  "open_denied_owner_mismatch",
	StatOpenDeniedOwnerUnknown:   "open_denied_owner_unknown",
	StatOpenDeniedOtherContainer: "open_denied_other_container",
	StatClassHost:                "class_host",
	StatClassPod:                 "class_pod",
	StatClassOther:               "class_other",
	StatMinorUpdateFail:          "minor_update_fail",
	StatMinorWriteEvdev:          "minor_write_evdev",
	StatMinorWriteLegacy:         "minor_write_legacy",
	StatMinorWriteUnknownDev:     "minor_write_unknown_dev",
	StatMinorDelete:              "minor_delete",
	StatMinorCleanMismatch:       "minor_clean_mismatch",
	StatInputMapUpdateFail:       "input_map_update_fail",
	StatHidMapUpdateFail:         "hid_map_update_fail",
	StatHidParentUntracked:       "hid_parent_untracked",
	StatClassPathReadFail:        "class_path_read_fail",
}

var mapNames = []string{"pods", "hid_creator", "input_owner", "minor_owner", "minor_last_owner", "stats", "state"}

// Program names (ELF SEC function names).
var programNames = []string{
	"uinput_fentry_cdev_add",
	"uinput_fentry_cdev_del",
	"uinput_fentry_evdev_disconnect",
	"uinput_fentry_hid_destroy",
	"uinput_fentry_input_free",
	"uinput_fentry_input_register",
	"uinput_fentry_input_release",
	"uinput_fexit_hid_allocate",
}

const lsmProgramName = "uinput_lsm_file_open"

func kindName(k uint32) string {
	switch k {
	case OwnerHost:
		return "host"
	case OwnerPod:
		return "pod"
	case OwnerUnregistered:
		return "unknown" // non-host kubepods container; same deny bucket as unknown
	default:
		return "unknown"
	}
}

func nodeTypeName(t uint32) string {
	switch t {
	case NodeEvdev:
		return "evdev"
	case NodeLegacy:
		return "legacy"
	default:
		return "unknown"
	}
}

// ErrNotReady is wrapped by registration failures caused by readiness state.
type ErrNotReady struct{ Reasons []string }

func (e *ErrNotReady) Error() string {
	return fmt.Sprintf("agent 未就绪：%v", e.Reasons)
}
