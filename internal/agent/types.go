package agent

// Go mirrors of the BPF map value types. Sizes must match bpf/uinput_dra.h.

type podUIDKey [16]byte

type podReg struct {
	Present uint32
	Pad     uint32
}

type genOwner struct {
	Kind     uint32
	Pad      uint32
	PodUID   [16]byte
	CgroupID uint64
	Gen      uint64
}

type minorOwner struct {
	Kind      uint32
	NodeType  uint32
	PodUID    [16]byte
	CgroupID  uint64
	InputDev  uint64
	DevPtr    uint64
	Gen       uint64
	CreatedNS uint64
}

const (
	sizePodReg     = 8
	sizeGenOwner   = 40
	sizeMinorOwner = 64
)
