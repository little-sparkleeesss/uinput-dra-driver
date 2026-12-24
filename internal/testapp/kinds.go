package testapp

import "fmt"

// fmtErrorf is a tiny indirection so the package keeps a single import style.
func fmtErrorf(format string, args ...any) error {
	return fmt.Errorf(format, args...)
}

// AbsSpec describes one absolute axis for UI_SET_ABSBIT / UI_ABS_SETUP.
type AbsSpec struct {
	Code uint16
	Info InputAbsinfo
}

// UinputSpec describes the capabilities programmed into a uinput device.
type UinputSpec struct {
	Kind     Kind
	EVBits   []uint16
	KeyBits  []uint16
	RelBits  []uint16
	LedBits  []uint16
	PropBits []uint16
	Abs      []AbsSpec
}

// absRange builds an AbsSpec with the usual min/max and zero fuzz/flat.
func absRange(code uint16, min, max int32) AbsSpec {
	return AbsSpec{
		Code: code,
		Info: InputAbsinfo{Minimum: min, Maximum: max},
	}
}

func uint16Range(start, end int) []uint16 {
	out := make([]uint16, 0, end-start+1)
	for i := start; i <= end; i++ {
		out = append(out, uint16(i))
	}
	return out
}

func keyboardKeyBits() []uint16 {
	bits := []uint16{
		KeyEsc,
		KeyEnter, KeyLeftCtrl, KeyLeftShift, KeyRightShift, KeyLeftAlt,
		KeySpace, KeyCapsLock, KeyRightCtrl, KeyRightAlt,
		KeyHome, KeyUp, KeyPageUp, KeyLeft, KeyRight, KeyEnd, KeyDown,
		KeyPageDown, KeyInsert, KeyDelete, KeyPause, KeySysRq,
		KeyLeftBrace, KeyRightBrace, KeyBackslash, KeySemicolon,
		KeyApostrophe, KeyGrave, KeyComma, KeyDot, KeySlash, KeyKPAsterisk,
	}
	// Number row: 1..9 then 0, minus, equal.
	bits = append(bits, uint16Range(2, 13)...)
	// QWERTY rows (exact evdev order).
	bits = append(bits, uint16Range(16, 25)...) // Q..P
	bits = append(bits, uint16Range(30, 38)...) // A..L
	bits = append(bits, uint16Range(44, 50)...) // Z..M
	// Function keys F1..F10, F11, F12.
	bits = append(bits, uint16Range(59, 68)...)
	bits = append(bits, KeyF11, KeyF12)
	// Backspace, Tab.
	bits = append(bits, KeyBackspace, KeyTab)
	return bits
}

// UinputSpecForKind returns the capability set used for a virtual device of
// the given kind.
func UinputSpecForKind(k Kind) (UinputSpec, error) {
	switch k {
	case KindKeyboard:
		return UinputSpec{
			Kind:    k,
			EVBits:  []uint16{EvKey, EvLed},
			KeyBits: keyboardKeyBits(),
			LedBits: []uint16{LedNumL, LedCapsL, LedScrollL},
		}, nil

	case KindMouse:
		return UinputSpec{
			Kind:     k,
			EVBits:   []uint16{EvKey, EvRel},
			KeyBits:  []uint16{BtnLeft, BtnRight, BtnMiddle, BtnSide, BtnExtra},
			RelBits:  []uint16{RelX, RelY, RelWheel, RelHWheel},
			PropBits: []uint16{InputPropPointer},
		}, nil

	case KindGamepad:
		return UinputSpec{
			Kind:   k,
			EVBits: []uint16{EvKey, EvAbs},
			KeyBits: []uint16{
				BtnSouth, BtnEast, BtnNorth, BtnWest,
				BtnTL, BtnTR, BtnSelect, BtnStart, BtnMode,
				BtnThumbL, BtnThumbR,
			},
			Abs: []AbsSpec{
				absRange(AbsX, -32768, 32767),
				absRange(AbsY, -32768, 32767),
				absRange(AbsZ, 0, 255),
				absRange(AbsRX, -32768, 32767),
				absRange(AbsRY, -32768, 32767),
				absRange(AbsRZ, 0, 255),
				absRange(AbsHat0X, -1, 1),
				absRange(AbsHat0Y, -1, 1),
			},
		}, nil

	case KindTouch:
		return UinputSpec{
			Kind:     k,
			EVBits:   []uint16{EvKey, EvAbs},
			KeyBits:  []uint16{BtnTouch, BtnToolFinger},
			PropBits: []uint16{InputPropDirect},
			Abs: []AbsSpec{
				absRange(AbsX, 0, 4095),
				absRange(AbsY, 0, 4095),
				absRange(AbsMTSlot, 0, 9),
				absRange(AbsMTTrackingID, -1, 65535),
				absRange(AbsMTPositionX, 0, 4095),
				absRange(AbsMTPositionY, 0, 4095),
				absRange(AbsMTPressure, 0, 255),
			},
		}, nil

	default:
		return UinputSpec{}, fmtErrorf("不支持的 kind %q", k)
	}
}

// ValidateAbsSpec performs the same sanity checks the kernel applies in
// uinput_validate_absinfo, so callers get a clear error before ioctl.
func ValidateAbsSpec(a AbsSpec) error {
	if a.Info.Maximum < a.Info.Minimum && !(a.Info.Minimum == 0 && a.Info.Maximum == 0) {
		return fmtErrorf("abs 轴 0x%x：max %d < min %d", a.Code, a.Info.Maximum, a.Info.Minimum)
	}
	if a.Info.Flat < 0 || a.Info.Flat > a.Info.Maximum-a.Info.Minimum {
		return fmtErrorf("abs 轴 0x%x：flat %d 超出范围", a.Code, a.Info.Flat)
	}
	if a.Code == AbsMTSlot && a.Info.Maximum > 99 {
		return fmtErrorf("abs 轴 ABS_MT_SLOT：max %d 超过 99", a.Info.Maximum)
	}
	return nil
}

// HID report descriptors (single application collection each, so the kernel
// exposes input_dev->name equal to the requested device name without a
// " Keyboard"/" Mouse" suffix).
var (
	hidKeyboardDescriptor = []byte{
		0x05, 0x01, // Usage Page (Generic Desktop)
		0x09, 0x06, // Usage (Keyboard)
		0xA1, 0x01, // Collection (Application)
		0x05, 0x07, //   Usage Page (Keyboard/Keypad)
		0x19, 0xE0, //   Usage Minimum (LeftControl)
		0x29, 0xE7, //   Usage Maximum (Right GUI)
		0x15, 0x00, //   Logical Minimum (0)
		0x25, 0x01, //   Logical Maximum (1)
		0x75, 0x01, //   Report Size (1)
		0x95, 0x08, //   Report Count (8)
		0x81, 0x02, //   Input (Data,Var,Abs)      ; modifier byte
		0x95, 0x01, //   Report Count (1)
		0x75, 0x08, //   Report Size (8)
		0x81, 0x01, //   Input (Const,Array,Abs)   ; reserved byte
		0x95, 0x05, //   Report Count (5)
		0x75, 0x01, //   Report Size (1)
		0x05, 0x08, //   Usage Page (LEDs)
		0x19, 0x01, //   Usage Minimum (Num Lock)
		0x29, 0x05, //   Usage Maximum (Kana)
		0x91, 0x02, //   Output (Data,Var,Abs)     ; 5 LED bits
		0x95, 0x01, //   Report Count (1)
		0x75, 0x03, //   Report Size (3)
		0x91, 0x01, //   Output (Const,Array,Abs)  ; 3 pad bits
		0x95, 0x06, //   Report Count (6)
		0x75, 0x08, //   Report Size (8)
		0x15, 0x00, //   Logical Minimum (0)
		0x25, 0x65, //   Logical Maximum (101)
		0x05, 0x07, //   Usage Page (Keyboard/Keypad)
		0x19, 0x00, //   Usage Minimum (0)
		0x29, 0x65, //   Usage Maximum (101)
		0x81, 0x00, //   Input (Data,Array,Abs)    ; 6 keycodes
		0xC0, // End Collection
	}

	hidMouseDescriptor = []byte{
		0x05, 0x01, // Usage Page (Generic Desktop)
		0x09, 0x02, // Usage (Mouse)
		0xA1, 0x01, // Collection (Application)
		0x09, 0x01, //   Usage (Pointer)
		0xA1, 0x00, //   Collection (Physical)
		0x05, 0x09, //     Usage Page (Button)
		0x19, 0x01, //     Usage Minimum (Button 1)
		0x29, 0x03, //     Usage Maximum (Button 3)
		0x15, 0x00, //     Logical Minimum (0)
		0x25, 0x01, //     Logical Maximum (1)
		0x95, 0x03, //     Report Count (3)
		0x75, 0x01, //     Report Size (1)
		0x81, 0x02, //     Input (Data,Var,Abs)  ; 3 buttons
		0x95, 0x01, //     Report Count (1)
		0x75, 0x05, //     Report Size (5)
		0x81, 0x03, //     Input (Const,Var,Abs) ; 5 pad bits
		0x05, 0x01, //     Usage Page (Generic Desktop)
		0x09, 0x30, //     Usage (X)
		0x09, 0x31, //     Usage (Y)
		0x15, 0x81, //     Logical Minimum (-127)
		0x25, 0x7F, //     Logical Maximum (127)
		0x75, 0x08, //     Report Size (8)
		0x95, 0x02, //     Report Count (2)
		0x81, 0x06, //     Input (Data,Var,Rel)  ; X, Y
		0x09, 0x38, //     Usage (Wheel)
		0x15, 0x81, //     Logical Minimum (-127)
		0x25, 0x7F, //     Logical Maximum (127)
		0x75, 0x08, //     Report Size (8)
		0x95, 0x01, //     Report Count (1)
		0x81, 0x06, //     Input (Data,Var,Rel)  ; Wheel
		0xC0, //   End Collection (Physical)
		0xC0, // End Collection (Application)
	}

	hidGamepadDescriptor = []byte{
		0x05, 0x01, // Usage Page (Generic Desktop)
		0x09, 0x05, // Usage (Game Pad)
		0xA1, 0x01, // Collection (Application)
		0x05, 0x09, //   Usage Page (Button)
		0x19, 0x01, //   Usage Minimum (Button 1)
		0x29, 0x10, //   Usage Maximum (Button 16)
		0x15, 0x00, //   Logical Minimum (0)
		0x25, 0x01, //   Logical Maximum (1)
		0x75, 0x01, //   Report Size (1)
		0x95, 0x10, //   Report Count (16)
		0x81, 0x02, //   Input (Data,Var,Abs)   ; 16 buttons
		0x05, 0x01, //   Usage Page (Generic Desktop)
		0x09, 0x39, //   Usage (Hat switch)
		0x15, 0x00, //   Logical Minimum (0)
		0x25, 0x07, //   Logical Maximum (7)
		0x35, 0x00, //   Physical Minimum (0)
		0x46, 0x3B, 0x01, // Physical Maximum (315)
		0x65, 0x14, //   Unit (Eng Rot: Angular Pos)
		0x75, 0x04, //   Report Size (4)
		0x95, 0x01, //   Report Count (1)
		0x81, 0x42, //   Input (Data,Var,Abs,Null) ; hat
		0x75, 0x04, //   Report Size (4)
		0x95, 0x01, //   Report Count (1)
		0x81, 0x03, //   Input (Const,Var,Abs)  ; 4 pad bits
		0x09, 0x30, //   Usage (X)
		0x09, 0x31, //   Usage (Y)
		0x09, 0x33, //   Usage (Rx)
		0x09, 0x34, //   Usage (Ry)
		0x16, 0x00, 0x80, // Logical Minimum (-32768)
		0x26, 0xFF, 0x7F, // Logical Maximum (32767)
		0x75, 0x10, //   Report Size (16)
		0x95, 0x04, //   Report Count (4)
		0x81, 0x02, //   Input (Data,Var,Abs)   ; X,Y,Rx,Ry
		0xC0, // End Collection
	}

	hidTouchDescriptor = []byte{
		0x05, 0x0D, // Usage Page (Digitizer)
		0x09, 0x04, // Usage (Touch Screen)
		0xA1, 0x01, // Collection (Application)
		0x09, 0x22, //   Usage (Finger)
		0xA1, 0x02, //   Collection (Logical)
		0x05, 0x0D, //     Usage Page (Digitizer)
		0x09, 0x42, //     Usage (Tip Switch)
		0x09, 0x32, //     Usage (In Range)
		0x15, 0x00, //     Logical Minimum (0)
		0x25, 0x01, //     Logical Maximum (1)
		0x75, 0x01, //     Report Size (1)
		0x95, 0x02, //     Report Count (2)
		0x81, 0x02, //     Input (Data,Var,Abs)  ; 2 bits
		0x75, 0x06, //     Report Size (6)
		0x95, 0x01, //     Report Count (1)
		0x81, 0x03, //     Input (Const,Var,Abs) ; 6 pad bits
		0x05, 0x01, //     Usage Page (Generic Desktop)
		0x09, 0x30, //     Usage (X)
		0x09, 0x31, //     Usage (Y)
		0x15, 0x00, //     Logical Minimum (0)
		0x26, 0xFF, 0x0F, // Logical Maximum (4095)
		0x75, 0x10, //     Report Size (16)
		0x95, 0x02, //     Report Count (2)
		0x81, 0x02, //     Input (Data,Var,Abs)  ; X,Y
		0xC0, //   End Collection (Logical)
		0xC0, // End Collection (Application)
	}
)

// HidSpec describes a HID report descriptor used for UHID_CREATE2.
type HidSpec struct {
	Kind             Kind
	Descriptor       []byte
	InputReportBytes int
}

// HidSpecForKind returns the HID report descriptor for a virtual UHID device.
func HidSpecForKind(k Kind) (HidSpec, error) {
	switch k {
	case KindKeyboard:
		return HidSpec{Kind: k, Descriptor: append([]byte(nil), hidKeyboardDescriptor...), InputReportBytes: 8}, nil
	case KindMouse:
		return HidSpec{Kind: k, Descriptor: append([]byte(nil), hidMouseDescriptor...), InputReportBytes: 4}, nil
	case KindGamepad:
		return HidSpec{Kind: k, Descriptor: append([]byte(nil), hidGamepadDescriptor...), InputReportBytes: 11}, nil
	case KindTouch:
		return HidSpec{Kind: k, Descriptor: append([]byte(nil), hidTouchDescriptor...), InputReportBytes: 5}, nil
	default:
		return HidSpec{}, fmtErrorf("不支持的 kind %q", k)
	}
}
