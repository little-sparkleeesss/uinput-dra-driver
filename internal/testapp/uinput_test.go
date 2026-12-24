package testapp

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

func TestUinputIoctlNumbers(t *testing.T) {
	// Expected values produced by gcc with the 7.2 uapi headers.
	cases := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"UI_DEV_CREATE", ioctlDevCreate, 0x5501},
		{"UI_DEV_DESTROY", ioctlDevDestroy, 0x5502},
		{"UI_DEV_SETUP", ioctlDevSetup, 0x405c5503},
		{"UI_ABS_SETUP", ioctlAbsSetup, 0x401c5504},
		{"UI_SET_EVBIT", ioctlSetEvbit, 0x40045564},
		{"UI_SET_KEYBIT", ioctlSetKeybit, 0x40045565},
		{"UI_SET_RELBIT", ioctlSetRelbit, 0x40045566},
		{"UI_SET_ABSBIT", ioctlSetAbsbit, 0x40045567},
		{"UI_SET_LEDBIT", ioctlSetLedbit, 0x40045569},
		{"UI_SET_PHYS", ioctlSetPhys, 0x4008556c},
		{"UI_SET_PROPBIT", ioctlSetPropbit, 0x4004556e},
		{"UI_GET_SYSNAME(64)", UIGetSysnameReq(64), 0x8040552c},
		{"UI_GET_SYSNAME(0)", UIGetSysnameReq(0), 0x8000552c},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("%s = %#x, want %#x", tc.name, tc.got, tc.want)
		}
	}
	// The kernel matches UI_GET_SYSNAME on cmd & ~IOCSIZE_MASK.
	const iocSizeMask = 0x3fff0000
	if got := UIGetSysnameReq(64) &^ uintptr(iocSizeMask); got != UIGetSysnameReq(0) {
		t.Errorf("UI_GET_SYSNAME mask = %#x, want %#x", got, UIGetSysnameReq(0))
	}
}

func TestUinputStructLayout(t *testing.T) {
	if got := unsafe.Sizeof(UinputSetup{}); got != 92 {
		t.Errorf("sizeof(UinputSetup) = %d, want 92", got)
	}
	if got := unsafe.Sizeof(UinputAbsSetup{}); got != 28 {
		t.Errorf("sizeof(UinputAbsSetup) = %d, want 28", got)
	}
	if got := unsafe.Sizeof(InputAbsinfo{}); got != 24 {
		t.Errorf("sizeof(InputAbsinfo) = %d, want 24", got)
	}
	if got := unsafe.Sizeof(UinputUserDev{}); got != 1116 {
		t.Errorf("sizeof(UinputUserDev) = %d, want 1116", got)
	}
	if got := unsafe.Offsetof(UinputSetup{}.ID); got != 0 {
		t.Errorf("UinputSetup.ID offset = %d, want 0", got)
	}
	if got := unsafe.Offsetof(UinputSetup{}.Name); got != 8 {
		t.Errorf("UinputSetup.Name offset = %d, want 8", got)
	}
	if got := unsafe.Offsetof(UinputSetup{}.FFEffectsMax); got != 88 {
		t.Errorf("UinputSetup.FFEffectsMax offset = %d, want 88", got)
	}
	if got := unsafe.Offsetof(UinputAbsSetup{}.Absinfo); got != 4 {
		t.Errorf("UinputAbsSetup.Absinfo offset = %d, want 4", got)
	}
	if got := unsafe.Offsetof(UinputUserDev{}.Absmax); got != 92 {
		t.Errorf("UinputUserDev.Absmax offset = %d, want 92", got)
	}
	if InputEventSize != 24 {
		t.Errorf("InputEventSize = %d, want 24", InputEventSize)
	}
}

func TestCopyNulField(t *testing.T) {
	var buf [8]byte
	copyNulField(buf[:], "abc")
	if string(buf[:3]) != "abc" || buf[3] != 0 {
		t.Errorf("copyNulField short: %q", buf)
	}
	copyNulField(buf[:], "abcdefghij")
	if buf[7] != 0 {
		t.Errorf("copyNulField did not NUL-terminate long value: %q", buf)
	}
	if string(buf[:7]) != "abcdefg" {
		t.Errorf("copyNulField truncated to %q, want abcdefg", buf[:7])
	}
}

func TestCreateUinputValidationAndOpenError(t *testing.T) {
	if _, err := CreateUinput(CreateUinputOptions{Name: "", Kind: KindKeyboard}); err == nil {
		t.Errorf("empty name accepted")
	}
	if _, err := CreateUinput(CreateUinputOptions{Name: strings.Repeat("a", 80), Kind: KindKeyboard}); err == nil {
		t.Errorf("too-long name accepted")
	}
	if _, err := CreateUinput(CreateUinputOptions{Name: "x", Kind: Kind("joystick")}); err == nil {
		t.Errorf("bad kind accepted")
	}
	missing := filepath.Join(t.TempDir(), "no-such-uinput")
	_, err := CreateUinput(CreateUinputOptions{Path: missing, Name: "x", Kind: KindKeyboard})
	if err == nil {
		t.Fatalf("CreateUinput on missing path succeeded")
	}
	if ErrnoName(err) != "ENOENT" || ErrnoNum(err) != int(syscall.ENOENT) {
		t.Errorf("missing path error = %v (errnoName=%q errno=%d), want ENOENT", err, ErrnoName(err), ErrnoNum(err))
	}
}

func TestUinputDeviceDestroyNilAndClosed(t *testing.T) {
	var d *UinputDevice
	if err := d.Destroy(); err != nil {
		t.Errorf("nil Destroy returned %v", err)
	}
	// An already closed device should be a no-op.
	closed := &UinputDevice{Fd: -1, created: true}
	if err := closed.Destroy(); err != nil {
		t.Errorf("closed Destroy returned %v", err)
	}
}
