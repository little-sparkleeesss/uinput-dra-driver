package testapp

import (
	"encoding/binary"
	"fmt"
	"syscall"
)

// uhid ABI constants from include/uapi/linux/uhid.h.
const (
	UhidDestroy        = 1
	UhidStart          = 2
	UhidStop           = 3
	UhidOpen           = 4
	UhidClose          = 5
	UhidOutput         = 6
	UhidGetReport      = 9
	UhidGetReportReply = 10
	UhidCreate2        = 11
	UhidInput2         = 12
	UhidSetReport      = 13
	UhidSetReportReply = 14

	UhidMaxDescriptorSize = 4096 // HID_MAX_DESCRIPTOR_SIZE
	UhidDataMax           = 4096

	// UhidEventSize is sizeof(struct uhid_event) as verified against the
	// 7.2 kernel uapi headers with gcc: 4 (type) + 4376 (union, which is
	// 4372-byte create2 payload rounded up to 4-byte union alignment).
	UhidEventSize = 4380

	// Byte offsets inside struct uhid_event (packed outer struct, union
	// placed at offset 4; all create2 fields are at create2-relative
	// offsets 0,128,192,256,258,260,264,268,272,276).
	UhidOffType    = 0
	UhidOffName    = 4
	UhidOffPhys    = 132
	UhidOffUniq    = 196
	UhidOffRdSize  = 260
	UhidOffBus     = 262
	UhidOffVendor  = 264
	UhidOffProduct = 268
	UhidOffVersion = 272
	UhidOffCountry = 276
	UhidOffRdData  = 280

	UhidOffInputSize = 4
	UhidOffInputData = 6

	UhidNameMax = 128 // including NUL
	UhidPhysMax = 64  // including NUL
	UhidUniqMax = 64  // including NUL
)

// CreateUhidOptions configures a UHID_CREATE2 request.
type CreateUhidOptions struct {
	Path    string // defaults to /dev/uhid
	Name    string
	Kind    Kind
	Phys    string
	Uniq    string
	Bus     uint16 // defaults to BUS_USB
	Vendor  uint32
	Product uint32
	Version uint32
	Country uint32
}

// EncodeUhidCreate2 builds a full struct uhid_event (4380 bytes) containing
// UHID_CREATE2 and a per-kind HID report descriptor.
func EncodeUhidCreate2(opts CreateUhidOptions) ([]byte, error) {
	if opts.Name == "" {
		return nil, fmt.Errorf("设备名不能为空")
	}
	if len(opts.Name) >= UhidNameMax {
		return nil, fmt.Errorf("设备名过长：%d 字节（最大 %d）", len(opts.Name), UhidNameMax-1)
	}
	if len(opts.Phys) >= UhidPhysMax {
		return nil, fmt.Errorf("phys 字符串过长：%d 字节（最大 %d）", len(opts.Phys), UhidPhysMax-1)
	}
	if len(opts.Uniq) >= UhidUniqMax {
		return nil, fmt.Errorf("uniq 字符串过长：%d 字节（最大 %d）", len(opts.Uniq), UhidUniqMax-1)
	}
	kind := opts.Kind
	if kind == "" {
		kind = KindKeyboard
	}
	hid, err := HidSpecForKind(kind)
	if err != nil {
		return nil, err
	}
	if len(hid.Descriptor) == 0 || len(hid.Descriptor) > UhidMaxDescriptorSize {
		return nil, fmt.Errorf("HID descriptor 长度无效：%d", len(hid.Descriptor))
	}
	bus := opts.Bus
	if bus == 0 {
		bus = BusUSB
	}

	buf := make([]byte, UhidEventSize)
	binary.LittleEndian.PutUint32(buf[UhidOffType:], UhidCreate2)
	copyNulField(buf[UhidOffName:UhidOffName+UhidNameMax], opts.Name)
	copyNulField(buf[UhidOffPhys:UhidOffPhys+UhidPhysMax], opts.Phys)
	copyNulField(buf[UhidOffUniq:UhidOffUniq+UhidUniqMax], opts.Uniq)
	binary.LittleEndian.PutUint16(buf[UhidOffRdSize:], uint16(len(hid.Descriptor)))
	binary.LittleEndian.PutUint16(buf[UhidOffBus:], bus)
	binary.LittleEndian.PutUint32(buf[UhidOffVendor:], opts.Vendor)
	binary.LittleEndian.PutUint32(buf[UhidOffProduct:], opts.Product)
	binary.LittleEndian.PutUint32(buf[UhidOffVersion:], opts.Version)
	binary.LittleEndian.PutUint32(buf[UhidOffCountry:], opts.Country)
	copy(buf[UhidOffRdData:UhidOffRdData+len(hid.Descriptor)], hid.Descriptor)
	return buf, nil
}

// EncodeUhidDestroy builds a full struct uhid_event containing UHID_DESTROY.
func EncodeUhidDestroy() []byte {
	buf := make([]byte, UhidEventSize)
	binary.LittleEndian.PutUint32(buf[UhidOffType:], UhidDestroy)
	return buf
}

// EncodeUhidInput2 builds a UHID_INPUT2 event carrying a HID input report.
func EncodeUhidInput2(report []byte) ([]byte, error) {
	if len(report) > UhidDataMax {
		return nil, fmt.Errorf("input report 过大：%d 字节（最大 %d）", len(report), UhidDataMax)
	}
	buf := make([]byte, UhidEventSize)
	binary.LittleEndian.PutUint32(buf[UhidOffType:], UhidInput2)
	binary.LittleEndian.PutUint16(buf[UhidOffInputSize:], uint16(len(report)))
	copy(buf[UhidOffInputData:UhidOffInputData+len(report)], report)
	return buf, nil
}

// UhidDevice is a device registered through /dev/uhid.
type UhidDevice struct {
	Fd        int
	Name      string
	Kind      Kind
	created   bool
	destroyed bool
}

func writeFull(fd int, buf []byte) error {
	for len(buf) > 0 {
		n, err := syscall.Write(fd, buf)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		if n <= 0 {
			return syscall.EIO
		}
		buf = buf[n:]
	}
	return nil
}

// CreateUhid opens /dev/uhid and writes UHID_CREATE2. The kernel registers the
// HID/input device asynchronously in a workqueue; the returned fd must stay
// open for the device to exist.
func CreateUhid(opts CreateUhidOptions) (*UhidDevice, error) {
	path := opts.Path
	if path == "" {
		path = "/dev/uhid"
	}
	kind := opts.Kind
	if kind == "" {
		kind = KindKeyboard
	}
	ev, err := EncodeUhidCreate2(opts)
	if err != nil {
		return nil, err
	}
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	if err := writeFull(fd, ev); err != nil {
		syscall.Close(fd)
		return nil, fmt.Errorf("写入 UHID_CREATE2 失败：%w", err)
	}
	return &UhidDevice{Fd: fd, Name: opts.Name, Kind: kind, created: true}, nil
}

// SendInput injects a HID input report through UHID_INPUT2.
func (d *UhidDevice) SendInput(report []byte) error {
	if d == nil || d.Fd < 0 || d.destroyed {
		return fmt.Errorf("uhid 设备未打开")
	}
	ev, err := EncodeUhidInput2(report)
	if err != nil {
		return err
	}
	return writeFull(d.Fd, ev)
}

// Close closes the uhid fd without explicitly sending UHID_DESTROY. The kernel
// destroys the HID device when the last fd reference is released.
func (d *UhidDevice) Close() error {
	if d == nil || d.Fd < 0 {
		return nil
	}
	err := syscall.Close(d.Fd)
	d.Fd = -1
	d.destroyed = true
	return err
}

// Destroy sends UHID_DESTROY and closes the fd. It is safe to call multiple
// times.
func (d *UhidDevice) Destroy() error {
	if d == nil || d.Fd < 0 {
		return nil
	}
	var firstErr error
	if !d.destroyed {
		ev := EncodeUhidDestroy()
		if werr := writeFull(d.Fd, ev); werr != nil {
			// EINVAL means the device was already gone; still close.
			if werr != syscall.EINVAL && werr != syscall.EBADF {
				firstErr = werr
			}
		}
		d.destroyed = true
	}
	if err := syscall.Close(d.Fd); err != nil && firstErr == nil {
		firstErr = err
	}
	d.Fd = -1
	return firstErr
}
