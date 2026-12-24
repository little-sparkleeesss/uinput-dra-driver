package testapp

// Device kinds accepted by create-uinput, create-uhid and write-events.
type Kind string

const (
	KindKeyboard Kind = "keyboard"
	KindMouse    Kind = "mouse"
	KindGamepad  Kind = "gamepad"
	KindTouch    Kind = "touch"
)

// ParseKind validates a --kind value.
func ParseKind(s string) (Kind, error) {
	switch Kind(s) {
	case KindKeyboard, KindMouse, KindGamepad, KindTouch:
		return Kind(s), nil
	default:
		return "", fmtErrorf("不支持的 kind %q（需要 keyboard|mouse|gamepad|touch）", s)
	}
}

// Linux input event types/codes from include/uapi/linux/input-event-codes.h.
const (
	EvSyn = 0x00
	EvKey = 0x01
	EvRel = 0x02
	EvAbs = 0x03
	EvLed = 0x11

	SynReport = 0x00

	RelX      = 0x00
	RelY      = 0x01
	RelHWheel = 0x06
	RelWheel  = 0x08

	AbsX            = 0x00
	AbsY            = 0x01
	AbsZ            = 0x02
	AbsRX           = 0x03
	AbsRY           = 0x04
	AbsRZ           = 0x05
	AbsHat0X        = 0x10
	AbsHat0Y        = 0x11
	AbsMTSlot       = 0x2f
	AbsMTPositionX  = 0x35
	AbsMTPositionY  = 0x36
	AbsMTTrackingID = 0x39
	AbsMTPressure   = 0x3a

	BtnLeft       = 0x110
	BtnRight      = 0x111
	BtnMiddle     = 0x112
	BtnSide       = 0x113
	BtnExtra      = 0x114
	BtnSouth      = 0x130
	BtnEast       = 0x131
	BtnNorth      = 0x133
	BtnWest       = 0x134
	BtnTL         = 0x136
	BtnTR         = 0x137
	BtnSelect     = 0x13a
	BtnStart      = 0x13b
	BtnMode       = 0x13c
	BtnThumbL     = 0x13d
	BtnThumbR     = 0x13e
	BtnToolFinger = 0x145
	BtnTouch      = 0x14a

	InputPropPointer = 0x00
	InputPropDirect  = 0x01

	LedNumL    = 0x00
	LedCapsL   = 0x01
	LedScrollL = 0x02

	BusUSB       = 0x03
	BusBluetooth = 0x05
	BusVirtual   = 0x06

	// Keyboard key codes (from input-event-codes.h; note that letter codes
	// are not contiguous in alphabetical order).
	KeyEsc        = 1
	KeyBackspace  = 14
	KeyTab        = 15
	KeyQ          = 16
	KeyP          = 25
	KeyLeftBrace  = 26
	KeyRightBrace = 27
	KeyEnter      = 28
	KeyLeftCtrl   = 29
	KeyA          = 30
	KeyL          = 38
	KeySemicolon  = 39
	KeyApostrophe = 40
	KeyGrave      = 41
	KeyLeftShift  = 42
	KeyBackslash  = 43
	KeyZ          = 44
	KeyM          = 50
	KeyComma      = 51
	KeyDot        = 52
	KeySlash      = 53
	KeyRightShift = 54
	KeyKPAsterisk = 55
	KeyLeftAlt    = 56
	KeySpace      = 57
	KeyCapsLock   = 58
	KeyF1         = 59
	KeyF10        = 68
	KeyF11        = 87
	KeyF12        = 88
	KeySysRq      = 99
	KeyRightCtrl  = 97
	KeyRightAlt   = 100
	KeyHome       = 102
	KeyUp         = 103
	KeyPageUp     = 104
	KeyLeft       = 105
	KeyRight      = 106
	KeyEnd        = 107
	KeyDown       = 108
	KeyPageDown   = 109
	KeyInsert     = 110
	KeyDelete     = 111
	KeyPause      = 119
)
