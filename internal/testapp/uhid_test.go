package testapp

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestUhidStructLayout(t *testing.T) {
	// Values verified against the 7.2 kernel uapi headers with gcc:
	// sizeof(struct uhid_event) == 4380, union size 4376, create2 offsets.
	if UhidEventSize != 4380 {
		t.Fatalf("UhidEventSize = %d, want 4380", UhidEventSize)
	}
	offsets := []struct {
		name string
		got  int
		want int
	}{
		{"type", UhidOffType, 0},
		{"name", UhidOffName, 4},
		{"phys", UhidOffPhys, 132},
		{"uniq", UhidOffUniq, 196},
		{"rd_size", UhidOffRdSize, 260},
		{"bus", UhidOffBus, 262},
		{"vendor", UhidOffVendor, 264},
		{"product", UhidOffProduct, 268},
		{"version", UhidOffVersion, 272},
		{"country", UhidOffCountry, 276},
		{"rd_data", UhidOffRdData, 280},
		{"input2_size", UhidOffInputSize, 4},
		{"input2_data", UhidOffInputData, 6},
	}
	for _, o := range offsets {
		if o.got != o.want {
			t.Errorf("offset %s = %d, want %d", o.name, o.got, o.want)
		}
	}
	if UhidOffRdData+UhidMaxDescriptorSize > UhidEventSize {
		t.Errorf("descriptor does not fit in uhid_event: %d > %d", UhidOffRdData+UhidMaxDescriptorSize, UhidEventSize)
	}
	if UhidOffName+UhidNameMax != UhidOffPhys || UhidOffPhys+UhidPhysMax != UhidOffUniq || UhidOffUniq+UhidUniqMax != UhidOffRdSize {
		t.Errorf("create2 string fields are not contiguous")
	}
}

func TestEncodeUhidCreate2(t *testing.T) {
	opts := CreateUhidOptions{
		Name:    "test-kb",
		Kind:    KindKeyboard,
		Phys:    "usb-0000:00:14.0-1/input0",
		Uniq:    "unit-1",
		Bus:     BusUSB,
		Vendor:  0x1234,
		Product: 0x5678,
		Version: 3,
		Country: 42,
	}
	buf, err := EncodeUhidCreate2(opts)
	if err != nil {
		t.Fatalf("EncodeUhidCreate2: %v", err)
	}
	if len(buf) != UhidEventSize {
		t.Fatalf("len = %d, want %d", len(buf), UhidEventSize)
	}
	if got := binary.LittleEndian.Uint32(buf[0:4]); got != UhidCreate2 {
		t.Fatalf("type = %d, want %d", got, UhidCreate2)
	}
	cstr := func(b []byte) string {
		if i := bytes.IndexByte(b, 0); i >= 0 {
			return string(b[:i])
		}
		return string(b)
	}
	if got := cstr(buf[UhidOffName : UhidOffName+UhidNameMax]); got != opts.Name {
		t.Errorf("name = %q, want %q", got, opts.Name)
	}
	if got := cstr(buf[UhidOffPhys : UhidOffPhys+UhidPhysMax]); got != opts.Phys {
		t.Errorf("phys = %q, want %q", got, opts.Phys)
	}
	if got := cstr(buf[UhidOffUniq : UhidOffUniq+UhidUniqMax]); got != opts.Uniq {
		t.Errorf("uniq = %q, want %q", got, opts.Uniq)
	}
	hid, err := HidSpecForKind(KindKeyboard)
	if err != nil {
		t.Fatalf("HidSpecForKind: %v", err)
	}
	rdSize := binary.LittleEndian.Uint16(buf[UhidOffRdSize:])
	if int(rdSize) != len(hid.Descriptor) {
		t.Errorf("rd_size = %d, want %d", rdSize, len(hid.Descriptor))
	}
	if got := binary.LittleEndian.Uint16(buf[UhidOffBus:]); got != BusUSB {
		t.Errorf("bus = %d, want %d", got, BusUSB)
	}
	if got := binary.LittleEndian.Uint32(buf[UhidOffVendor:]); got != opts.Vendor {
		t.Errorf("vendor = %#x, want %#x", got, opts.Vendor)
	}
	if got := binary.LittleEndian.Uint32(buf[UhidOffProduct:]); got != opts.Product {
		t.Errorf("product = %#x, want %#x", got, opts.Product)
	}
	if got := binary.LittleEndian.Uint32(buf[UhidOffVersion:]); got != opts.Version {
		t.Errorf("version = %d, want %d", got, opts.Version)
	}
	if got := binary.LittleEndian.Uint32(buf[UhidOffCountry:]); got != opts.Country {
		t.Errorf("country = %d, want %d", got, opts.Country)
	}
	if !bytes.Equal(buf[UhidOffRdData:UhidOffRdData+int(rdSize)], hid.Descriptor) {
		t.Errorf("rd_data does not match descriptor")
	}
	tail := buf[UhidOffRdData+int(rdSize):]
	for i, b := range tail {
		if b != 0 {
			t.Fatalf("non-zero byte at tail offset %d (0x%x)", UhidOffRdData+int(rdSize)+i, b)
		}
	}
}

func TestEncodeUhidCreate2DefaultsAndLimits(t *testing.T) {
	// Default kind=keyboard, bus=BUS_USB.
	buf, err := EncodeUhidCreate2(CreateUhidOptions{Name: "x"})
	if err != nil {
		t.Fatalf("default encode: %v", err)
	}
	if got := binary.LittleEndian.Uint16(buf[UhidOffBus:]); got != BusUSB {
		t.Errorf("default bus = %d, want %d", got, BusUSB)
	}
	kb, _ := HidSpecForKind(KindKeyboard)
	if got := binary.LittleEndian.Uint16(buf[UhidOffRdSize:]); int(got) != len(kb.Descriptor) {
		t.Errorf("default descriptor size = %d, want keyboard %d", got, len(kb.Descriptor))
	}

	for _, kind := range []Kind{KindKeyboard, KindMouse, KindGamepad, KindTouch} {
		hid, err := HidSpecForKind(kind)
		if err != nil {
			t.Fatalf("HidSpecForKind(%s): %v", kind, err)
		}
		if len(hid.Descriptor) == 0 || len(hid.Descriptor) > UhidMaxDescriptorSize {
			t.Errorf("%s: invalid descriptor length %d", kind, len(hid.Descriptor))
		}
		buf, err := EncodeUhidCreate2(CreateUhidOptions{Name: "dev-" + string(kind), Kind: kind})
		if err != nil {
			t.Errorf("%s: encode: %v", kind, err)
			continue
		}
		if got := binary.LittleEndian.Uint16(buf[UhidOffRdSize:]); int(got) != len(hid.Descriptor) {
			t.Errorf("%s: rd_size = %d, want %d", kind, got, len(hid.Descriptor))
		}
	}

	// Name at the exact limit (127 bytes + NUL) is accepted.
	maxName := string(bytes.Repeat([]byte("a"), UhidNameMax-1))
	buf, err = EncodeUhidCreate2(CreateUhidOptions{Name: maxName, Kind: KindKeyboard})
	if err != nil {
		t.Fatalf("max-length name rejected: %v", err)
	}
	if buf[UhidOffName+UhidNameMax-1] != 0 {
		t.Errorf("name field not NUL terminated at max length")
	}
	for _, tc := range []struct {
		name string
		opts CreateUhidOptions
	}{
		{"empty name", CreateUhidOptions{Kind: KindKeyboard}},
		{"long name", CreateUhidOptions{Name: string(bytes.Repeat([]byte("a"), UhidNameMax)), Kind: KindKeyboard}},
		{"long phys", CreateUhidOptions{Name: "x", Phys: string(bytes.Repeat([]byte("p"), UhidPhysMax)), Kind: KindKeyboard}},
		{"long uniq", CreateUhidOptions{Name: "x", Uniq: string(bytes.Repeat([]byte("u"), UhidUniqMax)), Kind: KindKeyboard}},
		{"bad kind", CreateUhidOptions{Name: "x", Kind: Kind("joystick")}},
	} {
		if _, err := EncodeUhidCreate2(tc.opts); err == nil {
			t.Errorf("%s: expected error", tc.name)
		}
	}
}

func TestEncodeUhidDestroyAndInput2(t *testing.T) {
	d := EncodeUhidDestroy()
	if len(d) != UhidEventSize {
		t.Fatalf("destroy len = %d, want %d", len(d), UhidEventSize)
	}
	if got := binary.LittleEndian.Uint32(d[0:4]); got != UhidDestroy {
		t.Fatalf("destroy type = %d, want %d", got, UhidDestroy)
	}
	for i, b := range d[4:] {
		if b != 0 {
			t.Fatalf("destroy payload not zero at %d", i+4)
		}
	}

	report := []byte{0x01, 0x02, 0x03, 0x04}
	ev, err := EncodeUhidInput2(report)
	if err != nil {
		t.Fatalf("EncodeUhidInput2: %v", err)
	}
	if len(ev) != UhidEventSize {
		t.Fatalf("input2 len = %d, want %d", len(ev), UhidEventSize)
	}
	if got := binary.LittleEndian.Uint32(ev[0:4]); got != UhidInput2 {
		t.Fatalf("input2 type = %d, want %d", got, UhidInput2)
	}
	if got := binary.LittleEndian.Uint16(ev[UhidOffInputSize:]); got != uint16(len(report)) {
		t.Fatalf("input2 size = %d, want %d", got, len(report))
	}
	if !bytes.Equal(ev[UhidOffInputData:UhidOffInputData+len(report)], report) {
		t.Fatalf("input2 data mismatch")
	}
	if _, err := EncodeUhidInput2(make([]byte, UhidDataMax+1)); err == nil {
		t.Errorf("oversized input report accepted")
	}
	if _, err := EncodeUhidInput2(make([]byte, UhidDataMax)); err != nil {
		t.Errorf("max-size input report rejected: %v", err)
	}
}
