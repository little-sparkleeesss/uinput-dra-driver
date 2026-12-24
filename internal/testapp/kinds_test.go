package testapp

import "testing"

// hidBits summarizes a HID report descriptor parsed with a minimal short-item
// parser (all items emitted by kinds.go are short items).
type hidBits struct {
	inputBits  int
	outputBits int
	featBits   int
	maxDepth   int
	endDepth   int
}

func parseHIDDescriptor(t *testing.T, d []byte) hidBits {
	t.Helper()
	var (
		repSize  int
		repCount int
		res      hidBits
		depth    int
		haveSize bool
		haveCnt  bool
	)
	readUnsigned := func(b []byte) int {
		v := 0
		for i := len(b) - 1; i >= 0; i-- {
			v = (v << 8) | int(b[i])
		}
		return v
	}
	readSigned := func(b []byte) int {
		v := readUnsigned(b)
		if len(b) > 0 {
			sign := 1 << (8*len(b) - 1)
			if v&sign != 0 {
				v -= sign << 1
			}
		}
		return v
	}
	for i := 0; i < len(d); {
		b := d[i]
		i++
		if b == 0xFE {
			t.Fatalf("unexpected long item at %d", i-1)
		}
		sizeCode := int(b & 0x03)
		size := sizeCode
		if sizeCode == 3 {
			size = 4
		}
		if i+size > len(d) {
			t.Fatalf("truncated item at %d: need %d bytes, have %d", i-1, size, len(d)-i)
		}
		data := d[i : i+size]
		i += size
		typ := (b >> 2) & 0x03
		tag := (b >> 4) & 0x0F
		switch typ {
		case 0: // Main
			switch tag {
			case 0x8: // Input
				if !haveSize || !haveCnt {
					t.Fatalf("Input without Report Size/Count at %d", i)
				}
				res.inputBits += repSize * repCount
			case 0x9: // Output
				if !haveSize || !haveCnt {
					t.Fatalf("Output without Report Size/Count at %d", i)
				}
				res.outputBits += repSize * repCount
			case 0xB: // Feature
				if !haveSize || !haveCnt {
					t.Fatalf("Feature without Report Size/Count at %d", i)
				}
				res.featBits += repSize * repCount
			case 0xA: // Collection
				if size == 0 {
					t.Fatalf("Collection without type at %d", i)
				}
				depth++
				if depth > res.maxDepth {
					res.maxDepth = depth
				}
			case 0xC: // End Collection
				depth--
				if depth < 0 {
					t.Fatalf("End Collection without matching Collection at %d", i)
				}
			}
		case 1: // Global
			switch tag {
			case 0x7: // Report Size
				repSize = readUnsigned(data)
				haveSize = true
			case 0x9: // Report Count
				repCount = readUnsigned(data)
				haveCnt = true
			case 0x1: // Logical Minimum (signed check)
				_ = readSigned(data)
			case 0x2: // Logical Maximum
				_ = readSigned(data)
			case 0x0: // Usage Page
				if readUnsigned(data) == 0 {
					t.Fatalf("zero usage page at %d", i)
				}
			}
		case 2: // Local
			// no state needed
		case 3:
			t.Fatalf("reserved item type at %d", i-1)
		}
	}
	res.endDepth = depth
	if depth != 0 {
		t.Fatalf("unbalanced collections: depth=%d", depth)
	}
	return res
}

func TestHIDDescriptors(t *testing.T) {
	want := map[Kind]struct {
		inBytes  int
		inBits   int
		outBits  int
		featBits int
	}{
		// keyboard: 8-byte input report (modifiers, reserved, 6 keycodes),
		// 1-byte LED output report.
		KindKeyboard: {inBytes: 8, inBits: 64, outBits: 8, featBits: 0},
		// mouse: buttons+pad (1), X, Y, wheel = 4 bytes.
		KindMouse: {inBytes: 4, inBits: 32, outBits: 0, featBits: 0},
		// gamepad: 16 buttons (2), hat+pad (1), X/Y/Rx/Ry (8) = 11 bytes.
		KindGamepad: {inBytes: 11, inBits: 88, outBits: 0, featBits: 0},
		// touch: tip+range (1), X/Y (4) = 5 bytes.
		KindTouch: {inBytes: 5, inBits: 40, outBits: 0, featBits: 0},
	}
	for kind, w := range want {
		spec, err := HidSpecForKind(kind)
		if err != nil {
			t.Fatalf("HidSpecForKind(%s): %v", kind, err)
		}
		if spec.Kind != kind {
			t.Errorf("%s: kind mismatch %s", kind, spec.Kind)
		}
		if spec.InputReportBytes != w.inBytes {
			t.Errorf("%s: InputReportBytes = %d, want %d", kind, spec.InputReportBytes, w.inBytes)
		}
		bits := parseHIDDescriptor(t, spec.Descriptor)
		if bits.maxDepth == 0 {
			t.Errorf("%s: no collections", kind)
		}
		if bits.inputBits != w.inBits {
			t.Errorf("%s: input bits = %d, want %d", kind, bits.inputBits, w.inBits)
		}
		if bits.inputBits/8 != spec.InputReportBytes || bits.inputBits%8 != 0 {
			t.Errorf("%s: input bits %d inconsistent with report bytes %d", kind, bits.inputBits, spec.InputReportBytes)
		}
		if bits.outputBits != w.outBits {
			t.Errorf("%s: output bits = %d, want %d", kind, bits.outputBits, w.outBits)
		}
		if bits.featBits != w.featBits {
			t.Errorf("%s: feature bits = %d, want %d", kind, bits.featBits, w.featBits)
		}
		// Mutating the returned descriptor must not affect the shared copy.
		orig := spec.Descriptor[0]
		spec.Descriptor[0] ^= 0xff
		spec2, _ := HidSpecForKind(kind)
		if spec2.Descriptor[0] != orig {
			t.Errorf("%s: descriptor slice aliased", kind)
		}
	}
	if _, err := HidSpecForKind(Kind("joystick")); err == nil {
		t.Errorf("HidSpecForKind accepted unsupported kind")
	}
}

func TestUinputSpecs(t *testing.T) {
	keyboard, err := UinputSpecForKind(KindKeyboard)
	if err != nil {
		t.Fatalf("keyboard: %v", err)
	}
	if !containsU16(keyboard.EVBits, EvKey) {
		t.Errorf("keyboard missing EV_KEY")
	}
	// Letters occupy non-contiguous evdev ranges: Q..P=16..25, A..L=30..38,
	// Z..M=44..50.
	wantLetters := map[uint16]string{
		16: "Q", 17: "W", 18: "E", 19: "R", 20: "T", 21: "Y", 22: "U",
		23: "I", 24: "O", 25: "P",
		30: "A", 31: "S", 32: "D", 33: "F", 34: "G", 35: "H", 36: "J",
		37: "K", 38: "L",
		44: "Z", 45: "X", 46: "C", 47: "V", 48: "B", 49: "N", 50: "M",
	}
	for code := range wantLetters {
		if !containsU16(keyboard.KeyBits, code) {
			t.Errorf("keyboard missing letter key code %d (%s)", code, wantLetters[code])
		}
	}
	for _, code := range []uint16{KeyEnter, KeySpace, KeyLeftCtrl, KeyLeftShift, KeyLeftAlt, KeyEsc, KeyTab, KeyBackspace, KeyF1, KeyF12, KeyDelete} {
		if !containsU16(keyboard.KeyBits, code) {
			t.Errorf("keyboard missing key code %d", code)
		}
	}
	if len(keyboard.Abs) != 0 {
		t.Errorf("keyboard unexpectedly has abs axes")
	}
	if !containsU16(keyboard.LedBits, LedNumL) {
		t.Errorf("keyboard missing LED bits")
	}

	mouse, err := UinputSpecForKind(KindMouse)
	if err != nil {
		t.Fatalf("mouse: %v", err)
	}
	for _, ev := range []uint16{EvKey, EvRel} {
		if !containsU16(mouse.EVBits, ev) {
			t.Errorf("mouse missing EV %d", ev)
		}
	}
	for _, code := range []uint16{BtnLeft, BtnRight, BtnMiddle} {
		if !containsU16(mouse.KeyBits, code) {
			t.Errorf("mouse missing button %#x", code)
		}
	}
	for _, code := range []uint16{RelX, RelY, RelWheel} {
		if !containsU16(mouse.RelBits, code) {
			t.Errorf("mouse missing rel %d", code)
		}
	}

	gamepad, err := UinputSpecForKind(KindGamepad)
	if err != nil {
		t.Fatalf("gamepad: %v", err)
	}
	if !containsU16(gamepad.EVBits, EvKey) || !containsU16(gamepad.EVBits, EvAbs) {
		t.Errorf("gamepad missing EV_KEY/EV_ABS")
	}
	if !containsU16(gamepad.KeyBits, BtnSouth) || !containsU16(gamepad.KeyBits, BtnStart) {
		t.Errorf("gamepad missing buttons")
	}
	if len(gamepad.Abs) < 4 {
		t.Errorf("gamepad has only %d axes", len(gamepad.Abs))
	}
	if !hasAbs(gamepad, AbsX) || !hasAbs(gamepad, AbsHat0X) {
		t.Errorf("gamepad missing ABS_X or ABS_HAT0X")
	}

	touch, err := UinputSpecForKind(KindTouch)
	if err != nil {
		t.Fatalf("touch: %v", err)
	}
	if !containsU16(touch.KeyBits, BtnTouch) {
		t.Errorf("touch missing BTN_TOUCH")
	}
	if !hasAbs(touch, AbsMTSlot) || !hasAbs(touch, AbsMTPositionX) {
		t.Errorf("touch missing multitouch axes")
	}

	for _, spec := range []UinputSpec{keyboard, mouse, gamepad, touch} {
		for _, a := range spec.Abs {
			if err := ValidateAbsSpec(a); err != nil {
				t.Errorf("%s: invalid abs spec: %v", spec.Kind, err)
			}
		}
	}
	if _, err := UinputSpecForKind(Kind("joystick")); err == nil {
		t.Errorf("UinputSpecForKind accepted unsupported kind")
	}
}

func TestValidateAbsSpec(t *testing.T) {
	good := []AbsSpec{
		absRange(AbsX, -32768, 32767),
		absRange(AbsHat0X, -1, 1),
		absRange(AbsMTSlot, 0, 9),
	}
	for _, a := range good {
		if err := ValidateAbsSpec(a); err != nil {
			t.Errorf("good spec rejected: %v", err)
		}
	}
	bad := []AbsSpec{
		absRange(AbsX, 10, 5),
		{Code: AbsX, Info: InputAbsinfo{Minimum: 0, Maximum: 100, Flat: 101}},
		{Code: AbsX, Info: InputAbsinfo{Minimum: 0, Maximum: 100, Flat: -1}},
		absRange(AbsMTSlot, 0, 100),
	}
	for _, a := range bad {
		if err := ValidateAbsSpec(a); err == nil {
			t.Errorf("bad spec accepted: %+v", a)
		}
	}
}

func containsU16(list []uint16, v uint16) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func hasAbs(spec UinputSpec, code uint16) bool {
	for _, a := range spec.Abs {
		if a.Code == code {
			return true
		}
	}
	return false
}
