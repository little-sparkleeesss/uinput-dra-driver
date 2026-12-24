package testapp

import (
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// InputEvent mirrors struct input_event for 64-bit Linux: 16-byte timeval,
// u16 type, u16 code, s32 value = 24 bytes.
type InputEvent struct {
	Type  uint16
	Code  uint16
	Value int32
}

const InputEventSize = 24

// EncodeInputEvent serializes an input_event with a zeroed timestamp (the
// kernel fills in the current time for injected events).
func EncodeInputEvent(ev InputEvent) []byte {
	b := make([]byte, InputEventSize)
	binary.NativeEndian.PutUint16(b[16:18], ev.Type)
	binary.NativeEndian.PutUint16(b[18:20], ev.Code)
	binary.NativeEndian.PutUint32(b[20:24], uint32(ev.Value))
	return b
}

// DecodeInputEvent decodes a 24-byte input_event (used by tests).
func DecodeInputEvent(b []byte) (InputEvent, bool) {
	if len(b) < InputEventSize {
		return InputEvent{}, false
	}
	return InputEvent{
		Type:  binary.NativeEndian.Uint16(b[16:18]),
		Code:  binary.NativeEndian.Uint16(b[18:20]),
		Value: int32(binary.NativeEndian.Uint32(b[20:24])),
	}, true
}

// keyNameToCode maps symbolic evdev key/button names to codes.
var keyNameToCode = map[string]uint16{
	"KEY_ESC": 1, "KEY_1": 2, "KEY_2": 3, "KEY_3": 4, "KEY_4": 5,
	"KEY_5": 6, "KEY_6": 7, "KEY_7": 8, "KEY_8": 9, "KEY_9": 10, "KEY_0": 11,
	"KEY_MINUS": 12, "KEY_EQUAL": 13, "KEY_BACKSPACE": 14, "KEY_TAB": 15,
	"KEY_Q": 16, "KEY_W": 17, "KEY_E": 18, "KEY_R": 19, "KEY_T": 20,
	"KEY_Y": 21, "KEY_U": 22, "KEY_I": 23, "KEY_O": 24, "KEY_P": 25,
	"KEY_LEFTBRACE": 26, "KEY_RIGHTBRACE": 27, "KEY_ENTER": 28, "KEY_LEFTCTRL": 29,
	"KEY_A": 30, "KEY_S": 31, "KEY_D": 32, "KEY_F": 33, "KEY_G": 34,
	"KEY_H": 35, "KEY_J": 36, "KEY_K": 37, "KEY_L": 38,
	"KEY_SEMICOLON": 39, "KEY_APOSTROPHE": 40, "KEY_GRAVE": 41,
	"KEY_LEFTSHIFT": 42, "KEY_BACKSLASH": 43,
	"KEY_Z": 44, "KEY_X": 45, "KEY_C": 46, "KEY_V": 47, "KEY_B": 48,
	"KEY_N": 49, "KEY_M": 50,
	"KEY_COMMA": 51, "KEY_DOT": 52, "KEY_SLASH": 53, "KEY_RIGHTSHIFT": 54,
	"KEY_KPASTERISK": 55, "KEY_LEFTALT": 56, "KEY_SPACE": 57, "KEY_CAPSLOCK": 58,
	"KEY_F1": 59, "KEY_F2": 60, "KEY_F3": 61, "KEY_F4": 62, "KEY_F5": 63,
	"KEY_F6": 64, "KEY_F7": 65, "KEY_F8": 66, "KEY_F9": 67, "KEY_F10": 68,
	"KEY_F11": 87, "KEY_F12": 88,
	"KEY_RIGHTCTRL": 97, "KEY_SYSRQ": 99, "KEY_RIGHTALT": 100,
	"KEY_HOME": 102, "KEY_UP": 103, "KEY_PAGEUP": 104, "KEY_LEFT": 105,
	"KEY_RIGHT": 106, "KEY_END": 107, "KEY_DOWN": 108, "KEY_PAGEDOWN": 109,
	"KEY_INSERT": 110, "KEY_DELETE": 111, "KEY_PAUSE": 119,

	"BTN_LEFT": 0x110, "BTN_RIGHT": 0x111, "BTN_MIDDLE": 0x112,
	"BTN_SIDE": 0x113, "BTN_EXTRA": 0x114,
	"BTN_SOUTH": 0x130, "BTN_A": 0x130, "BTN_EAST": 0x131, "BTN_B": 0x131,
	"BTN_NORTH": 0x133, "BTN_X": 0x133, "BTN_WEST": 0x134, "BTN_Y": 0x134,
	"BTN_TL": 0x136, "BTN_TR": 0x137, "BTN_SELECT": 0x13a, "BTN_START": 0x13b,
	"BTN_MODE": 0x13c, "BTN_THUMBL": 0x13d, "BTN_THUMBR": 0x13e,
}

// ParseKey resolves a symbolic key name ("KEY_A", "BTN_LEFT") or numeric
// value (decimal or 0x-prefixed) to an evdev key code.
func ParseKey(s string) (code uint16, canonical string, err error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, "", fmtErrorf("按键名为空")
	}
	upper := strings.ToUpper(s)
	if c, ok := keyNameToCode[upper]; ok {
		return c, upper, nil
	}
	v, perr := strconv.ParseUint(s, 0, 16)
	if perr != nil {
		return 0, "", fmtErrorf("未知按键 %q", s)
	}
	return uint16(v), s, nil
}

// WriteResult is the JSON result of write-keys / write-events.
type WriteResult struct {
	OK         bool   `json:"ok"`
	Action     string `json:"action"`
	Path       string `json:"path"`
	Kind       string `json:"kind,omitempty"`
	Key        int    `json:"key,omitempty"`
	KeyName    string `json:"keyName,omitempty"`
	Count      int    `json:"count"`
	IntervalMs int    `json:"intervalMs"`
	Events     int    `json:"events"`
	Errno      int    `json:"errno"`
	ErrnoNum   int    `json:"errnoNum"`
	ErrnoName  string `json:"errnoName"`
	Error      string `json:"error,omitempty"`
}

// WriteEventsOptions configures WriteEvents.
type WriteEventsOptions struct {
	Path       string
	Kind       Kind
	Key        uint16 // keyboard only; defaults to KEY_A
	KeyName    string
	Count      int
	IntervalMs int
	Action     string // defaults to "write-events"
}

func writeEvent(fd int, ev InputEvent) error {
	buf := EncodeInputEvent(ev)
	for {
		n, err := syscall.Write(fd, buf)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		if n != len(buf) {
			return fmtErrorf("写入不完整：%d/%d", n, len(buf))
		}
		return nil
	}
}

func sleepMs(ms int) {
	if ms > 0 {
		time.Sleep(time.Duration(ms) * time.Millisecond)
	}
}

// WriteEvents injects a test event sequence into an evdev node (or any write
// target accepting input_event records, e.g. a uinput fd).
func WriteEvents(opts WriteEventsOptions) WriteResult {
	action := opts.Action
	if action == "" {
		action = "write-events"
	}
	kind := opts.Kind
	if kind == "" {
		kind = KindKeyboard
	}
	res := WriteResult{
		Action:     action,
		Path:       opts.Path,
		Kind:       string(kind),
		Key:        int(opts.Key),
		KeyName:    opts.KeyName,
		Count:      opts.Count,
		IntervalMs: opts.IntervalMs,
	}
	if opts.Count < 0 {
		res.Error = "count 必须 >= 0"
		return res
	}
	if opts.IntervalMs < 0 {
		res.Error = "interval-ms 必须 >= 0"
		return res
	}
	if kind != KindKeyboard && kind != KindMouse {
		res.Error = fmt.Sprintf("write-events 不支持 kind %q（需要 keyboard|mouse）", kind)
		return res
	}
	if kind == KindKeyboard && opts.Key == 0 {
		opts.Key = KeyA
		if opts.KeyName == "" {
			opts.KeyName = "KEY_A"
		}
		res.Key = int(opts.Key)
		res.KeyName = opts.KeyName
	}

	fd, err := syscall.Open(opts.Path, syscall.O_RDWR|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	if err != nil {
		res.Errno = ErrnoNum(err)
		res.ErrnoNum = res.Errno
		res.ErrnoName = ErrnoName(err)
		res.Error = err.Error()
		return res
	}
	defer syscall.Close(fd)

	written := 0
	fail := func(err error) WriteResult {
		res.Events = written
		res.Errno = ErrnoNum(err)
		res.ErrnoNum = res.Errno
		res.ErrnoName = ErrnoName(err)
		res.Error = err.Error()
		return res
	}
	for i := 0; i < opts.Count; i++ {
		if kind == KindKeyboard {
			seq := []InputEvent{
				{Type: EvKey, Code: opts.Key, Value: 1},
				{Type: EvSyn, Code: SynReport, Value: 0},
			}
			for _, ev := range seq {
				if err := writeEvent(fd, ev); err != nil {
					return fail(err)
				}
				written++
			}
			sleepMs(opts.IntervalMs)
			seq = []InputEvent{
				{Type: EvKey, Code: opts.Key, Value: 0},
				{Type: EvSyn, Code: SynReport, Value: 0},
			}
			for _, ev := range seq {
				if err := writeEvent(fd, ev); err != nil {
					return fail(err)
				}
				written++
			}
		} else {
			seq := []InputEvent{
				{Type: EvRel, Code: RelX, Value: 5},
				{Type: EvRel, Code: RelY, Value: 5},
				{Type: EvSyn, Code: SynReport, Value: 0},
				{Type: EvKey, Code: BtnLeft, Value: 1},
				{Type: EvSyn, Code: SynReport, Value: 0},
			}
			for _, ev := range seq {
				if err := writeEvent(fd, ev); err != nil {
					return fail(err)
				}
				written++
			}
			sleepMs(opts.IntervalMs)
			seq = []InputEvent{
				{Type: EvKey, Code: BtnLeft, Value: 0},
				{Type: EvSyn, Code: SynReport, Value: 0},
			}
			for _, ev := range seq {
				if err := writeEvent(fd, ev); err != nil {
					return fail(err)
				}
				written++
			}
		}
		if i+1 < opts.Count {
			sleepMs(opts.IntervalMs)
		}
	}
	res.OK = true
	res.Events = written
	return res
}
