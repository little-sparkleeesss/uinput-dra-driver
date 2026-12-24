package testapp

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"syscall"
	"unsafe"
)

// uinput ABI constants from include/uapi/linux/uinput.h. The ioctl numbers
// are computed from the _IOW/_IO macros and are verified by unit tests.
const (
	UinputMaxNameSize  = 80
	UinputMaxPhysSize  = 1024
	UinputUserDevSize  = 1116
	UinputSetupSize    = 92
	UinputAbsSetupSize = 28
	InputAbsinfoSize   = 24

	ioctlDevCreate  = uintptr(0x5501)     // _IO('U', 1)
	ioctlDevDestroy = uintptr(0x5502)     // _IO('U', 2)
	ioctlDevSetup   = uintptr(0x405c5503) // _IOW('U', 3, struct uinput_setup)
	ioctlAbsSetup   = uintptr(0x401c5504) // _IOW('U', 4, struct uinput_abs_setup)
	ioctlSetEvbit   = uintptr(0x40045564) // _IOW('U', 100, int)
	ioctlSetKeybit  = uintptr(0x40045565) // _IOW('U', 101, int)
	ioctlSetRelbit  = uintptr(0x40045566) // _IOW('U', 102, int)
	ioctlSetAbsbit  = uintptr(0x40045567) // _IOW('U', 103, int)
	ioctlSetLedbit  = uintptr(0x40045569) // _IOW('U', 105, int)
	ioctlSetPhys    = uintptr(0x4008556c) // _IOW('U', 108, char *)
	ioctlSetPropbit = uintptr(0x4004556e) // _IOW('U', 110, int)
)

const (
	iocNrBits    = 0
	iocTypeBits  = 8
	iocSizeBits  = 16
	iocDirBits   = 30
	iocNrShift   = 0
	iocTypeShift = 8
	iocSizeShift = 16
	iocDirShift  = 30
	iocRead      = 2
)

func ioc(dir, typ, nr, size uintptr) uintptr {
	return (dir << iocDirShift) | (typ << iocTypeShift) | (nr << iocNrShift) | (size << iocSizeShift)
}

// UIGetSysnameReq computes the variable-size UI_GET_SYSNAME request number for
// a buffer of length bytes.
func UIGetSysnameReq(length int) uintptr {
	return ioc(iocRead, 'U', 44, uintptr(length))
}

// InputID mirrors struct input_id.
type InputID struct {
	BusType uint16
	Vendor  uint16
	Product uint16
	Version uint16
}

// UinputSetup mirrors struct uinput_setup (92 bytes).
type UinputSetup struct {
	ID           InputID
	Name         [UinputMaxNameSize]byte
	FFEffectsMax uint32
}

// InputAbsinfo mirrors struct input_absinfo (24 bytes).
type InputAbsinfo struct {
	Value      int32
	Minimum    int32
	Maximum    int32
	Fuzz       int32
	Flat       int32
	Resolution int32
}

// UinputAbsSetup mirrors struct uinput_abs_setup (28 bytes). The explicit Pad
// field reproduces the C compiler's alignment padding after the __u16 code.
type UinputAbsSetup struct {
	Code    uint16
	Pad     uint16
	Absinfo InputAbsinfo
}

// UinputUserDev mirrors struct uinput_user_dev (1116 bytes), used only as a
// fallback for kernels that do not implement UI_DEV_SETUP.
type UinputUserDev struct {
	ID           InputID
	Name         [UinputMaxNameSize]byte
	FFEffectsMax uint32
	Absmax       [64]int32
	Absmin       [64]int32
	Absfuzz      [64]int32
	Absflat      [64]int32
}

func ioctl(fd int, req uintptr, arg uintptr) error {
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, arg)
	if e != 0 {
		return e
	}
	return nil
}

func ioctlPtr(fd int, req uintptr, ptr unsafe.Pointer) error {
	return ioctl(fd, req, uintptr(ptr))
}

// copyNulField copies s into dst, truncating to len(dst)-1 if necessary and
// guaranteeing NUL termination.
func copyNulField(dst []byte, s string) {
	if len(dst) == 0 {
		return
	}
	n := len(s)
	if n > len(dst)-1 {
		n = len(dst) - 1
	}
	copy(dst[:n], s[:n])
	if n < len(dst) {
		dst[n] = 0
	} else {
		dst[len(dst)-1] = 0
	}
}

// CreateUinputOptions configures a uinput virtual device.
type CreateUinputOptions struct {
	Path    string // defaults to /dev/uinput
	Name    string
	Kind    Kind
	Phys    string
	Vendor  uint16
	Product uint16
	Version uint16
	BusType uint16 // defaults to BUS_USB
}

// UinputDevice is a created uinput device owning an open /dev/uinput fd.
type UinputDevice struct {
	Fd        int
	Name      string
	Kind      Kind
	InputName string // sysfs inputN reported by UI_GET_SYSNAME, if available
	created   bool
	destroyed bool
}

// CreateUinput opens /dev/uinput, programs capabilities and registers the
// device with UI_DEV_CREATE. On success the caller must call Destroy (or
// simply close the fd via Destroy) to remove the device.
func CreateUinput(opts CreateUinputOptions) (*UinputDevice, error) {
	path := opts.Path
	if path == "" {
		path = "/dev/uinput"
	}
	if opts.Name == "" {
		return nil, fmtErrorf("设备名不能为空")
	}
	if len(opts.Name) >= UinputMaxNameSize {
		return nil, fmtErrorf("设备名过长：%d 字节（最大 %d）", len(opts.Name), UinputMaxNameSize-1)
	}
	if len(opts.Phys) >= UinputMaxPhysSize {
		return nil, fmtErrorf("phys 字符串过长：%d 字节（最大 %d）", len(opts.Phys), UinputMaxPhysSize-1)
	}
	kind := opts.Kind
	if kind == "" {
		kind = KindKeyboard
	}
	spec, err := UinputSpecForKind(kind)
	if err != nil {
		return nil, err
	}
	for _, a := range spec.Abs {
		if err := ValidateAbsSpec(a); err != nil {
			return nil, err
		}
	}

	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			syscall.Close(fd)
		}
	}()

	for _, ev := range spec.EVBits {
		if err := ioctl(fd, ioctlSetEvbit, uintptr(ev)); err != nil {
			return nil, fmt.Errorf("UI_SET_EVBIT(%d) 失败：%w", ev, err)
		}
	}
	for _, code := range spec.KeyBits {
		if err := ioctl(fd, ioctlSetKeybit, uintptr(code)); err != nil {
			return nil, fmt.Errorf("UI_SET_KEYBIT(%d) 失败：%w", code, err)
		}
	}
	for _, code := range spec.RelBits {
		if err := ioctl(fd, ioctlSetRelbit, uintptr(code)); err != nil {
			return nil, fmt.Errorf("UI_SET_RELBIT(%d) 失败：%w", code, err)
		}
	}
	for _, code := range spec.LedBits {
		if err := ioctl(fd, ioctlSetLedbit, uintptr(code)); err != nil {
			return nil, fmt.Errorf("UI_SET_LEDBIT(%d) 失败：%w", code, err)
		}
	}
	for _, code := range spec.PropBits {
		if err := ioctl(fd, ioctlSetPropbit, uintptr(code)); err != nil {
			return nil, fmt.Errorf("UI_SET_PROPBIT(%d) 失败：%w", code, err)
		}
	}
	for _, a := range spec.Abs {
		if err := ioctl(fd, ioctlSetAbsbit, uintptr(a.Code)); err != nil {
			return nil, fmt.Errorf("UI_SET_ABSBIT(%d) 失败：%w", a.Code, err)
		}
		setup := UinputAbsSetup{Code: a.Code, Absinfo: a.Info}
		if err := ioctlPtr(fd, ioctlAbsSetup, unsafe.Pointer(&setup)); err != nil {
			return nil, fmt.Errorf("UI_ABS_SETUP(%d) 失败：%w", a.Code, err)
		}
		runtime.KeepAlive(&setup)
	}

	if opts.Phys != "" {
		phys := append([]byte(opts.Phys), 0)
		if err := ioctlPtr(fd, ioctlSetPhys, unsafe.Pointer(&phys[0])); err != nil {
			return nil, fmt.Errorf("UI_SET_PHYS 失败：%w", err)
		}
		runtime.KeepAlive(phys)
	}

	bus := opts.BusType
	if bus == 0 {
		bus = BusUSB
	}
	setup := UinputSetup{
		ID: InputID{
			BusType: bus,
			Vendor:  opts.Vendor,
			Product: opts.Product,
			Version: opts.Version,
		},
	}
	copyNulField(setup.Name[:], opts.Name)
	if err := ioctlPtr(fd, ioctlDevSetup, unsafe.Pointer(&setup)); err != nil {
		runtime.KeepAlive(&setup)
		if !errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.ENOTTY) {
			return nil, fmt.Errorf("UI_DEV_SETUP 失败：%w", err)
		}
		// Old kernels: fall back to writing struct uinput_user_dev.
		legacy := UinputUserDev{
			ID:           setup.ID,
			Name:         setup.Name,
			FFEffectsMax: 0,
		}
		for _, a := range spec.Abs {
			if int(a.Code) < len(legacy.Absmax) {
				legacy.Absmax[a.Code] = a.Info.Maximum
				legacy.Absmin[a.Code] = a.Info.Minimum
				legacy.Absfuzz[a.Code] = a.Info.Fuzz
				legacy.Absflat[a.Code] = a.Info.Flat
			}
		}
		raw := unsafe.Slice((*byte)(unsafe.Pointer(&legacy)), int(unsafe.Sizeof(legacy)))
		buf := append([]byte(nil), raw...)
		runtime.KeepAlive(&legacy)
		n, werr := syscall.Write(fd, buf)
		if werr != nil {
			return nil, fmt.Errorf("写入 legacy uinput_user_dev 失败：%w", werr)
		}
		if n != UinputUserDevSize {
			return nil, fmt.Errorf("legacy uinput_user_dev 写入不完整：%d/%d", n, UinputUserDevSize)
		}
	} else {
		runtime.KeepAlive(&setup)
	}

	if err := ioctl(fd, ioctlDevCreate, 0); err != nil {
		return nil, fmt.Errorf("UI_DEV_CREATE 失败：%w", err)
	}

	dev := &UinputDevice{
		Fd:      fd,
		Name:    opts.Name,
		Kind:    kind,
		created: true,
	}

	// UI_GET_SYSNAME returns the "inputN" name of the newly created device.
	// It is best effort: discovery can still match by device name.
	var nameBuf [64]byte
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), UIGetSysnameReq(len(nameBuf)), uintptr(unsafe.Pointer(&nameBuf[0]))); e == 0 {
		if idx := strings.IndexByte(string(nameBuf[:]), 0); idx > 0 {
			dev.InputName = string(nameBuf[:idx])
		} else if idx < 0 {
			dev.InputName = string(nameBuf[:])
		}
	}
	runtime.KeepAlive(&nameBuf)

	ok = true
	return dev, nil
}

// SendEvent injects one input_event through the uinput fd. The event is
// buffered by the kernel until SYN_REPORT; callers can use SendSyn afterwards.
func (d *UinputDevice) SendEvent(evType, code uint16, value int32) error {
	if d == nil || d.Fd < 0 || d.destroyed {
		return fmtErrorf("uinput 设备未打开")
	}
	buf := EncodeInputEvent(InputEvent{Type: evType, Code: code, Value: value})
	for {
		n, err := syscall.Write(d.Fd, buf)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		if n != len(buf) {
			return fmtErrorf("uinput 写入不完整：%d/%d", n, len(buf))
		}
		return nil
	}
}

// Destroy sends UI_DEV_DESTROY and closes the uinput fd. It is safe to call
// multiple times.
func (d *UinputDevice) Destroy() error {
	if d == nil || d.Fd < 0 {
		return nil
	}
	var firstErr error
	if !d.destroyed {
		if err := ioctl(d.Fd, ioctlDevDestroy, 0); err != nil {
			firstErr = err
		}
		d.destroyed = true
	}
	if err := syscall.Close(d.Fd); err != nil && firstErr == nil {
		firstErr = err
	}
	d.Fd = -1
	return firstErr
}
