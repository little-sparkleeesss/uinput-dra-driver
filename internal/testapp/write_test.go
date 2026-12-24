package testapp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestEncodeInputEvent(t *testing.T) {
	ev := InputEvent{Type: EvKey, Code: KeyA, Value: 1}
	b := EncodeInputEvent(ev)
	if len(b) != 24 {
		t.Fatalf("len = %d, want 24", len(b))
	}
	for i := 0; i < 16; i++ {
		if b[i] != 0 {
			t.Fatalf("timestamp byte %d = %#x, want 0", i, b[i])
		}
	}
	// On amd64 (little endian), type=1 at 16, code=30 at 18, value=1 at 20.
	if b[16] != 1 || b[17] != 0 || b[18] != 30 || b[19] != 0 || b[20] != 1 || b[21] != 0 {
		t.Errorf("encoded bytes mismatch: % x", b)
	}
	got, ok := DecodeInputEvent(b)
	if !ok || got != ev {
		t.Errorf("DecodeInputEvent = %+v, %v, want %+v", got, ok, ev)
	}
	if _, ok := DecodeInputEvent(b[:23]); ok {
		t.Errorf("DecodeInputEvent accepted short buffer")
	}
	neg := InputEvent{Type: EvRel, Code: RelWheel, Value: -5}
	got, ok = DecodeInputEvent(EncodeInputEvent(neg))
	if !ok || got != neg {
		t.Errorf("negative value roundtrip = %+v, %v", got, ok)
	}
}

func TestParseKey(t *testing.T) {
	good := map[string]uint16{
		"KEY_A": 30, "KEY_Z": 44, "KEY_Q": 16, "KEY_M": 50, "KEY_0": 11,
		"KEY_ENTER": 28, "KEY_SPACE": 57, "KEY_LEFTCTRL": 29,
		"key_leftctrl": 29,
		"BTN_LEFT":     0x110, "BTN_SOUTH": 0x130, "BTN_A": 0x130,
		"30": 30, "0x1e": 30,
	}
	for in, want := range good {
		code, canonical, err := ParseKey(in)
		if err != nil {
			t.Errorf("ParseKey(%q): %v", in, err)
			continue
		}
		if code != want {
			t.Errorf("ParseKey(%q) code = %d, want %d", in, code, want)
		}
		if canonical == "" {
			t.Errorf("ParseKey(%q) empty canonical", in)
		}
	}
	for _, bad := range []string{"", "   ", "KEY_NOT_A_KEY", "70000", "-1", "0x10000"} {
		if _, _, err := ParseKey(bad); err == nil {
			t.Errorf("ParseKey(%q) succeeded, want error", bad)
		}
	}
}

func TestWriteKeysTempFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.bin")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	res := WriteEvents(WriteEventsOptions{
		Path: path, Kind: KindKeyboard, Key: KeyA, KeyName: "KEY_A",
		Count: 2, IntervalMs: 0, Action: "write-keys",
	})
	if !res.OK || res.Events != 8 || res.Action != "write-keys" || res.Count != 2 || res.IntervalMs != 0 {
		t.Fatalf("write result mismatch: %+v", res)
	}
	if res.Key != int(KeyA) || res.KeyName != "KEY_A" || res.Kind != "keyboard" {
		t.Errorf("write result metadata mismatch: %+v", res)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != 8*InputEventSize {
		t.Fatalf("file size = %d, want %d", len(data), 8*InputEventSize)
	}
	want := []InputEvent{
		{Type: EvKey, Code: KeyA, Value: 1},
		{Type: EvSyn, Code: SynReport, Value: 0},
		{Type: EvKey, Code: KeyA, Value: 0},
		{Type: EvSyn, Code: SynReport, Value: 0},
		{Type: EvKey, Code: KeyA, Value: 1},
		{Type: EvSyn, Code: SynReport, Value: 0},
		{Type: EvKey, Code: KeyA, Value: 0},
		{Type: EvSyn, Code: SynReport, Value: 0},
	}
	for i, w := range want {
		got, ok := DecodeInputEvent(data[i*InputEventSize : (i+1)*InputEventSize])
		if !ok || got != w {
			t.Errorf("event[%d] = %+v, want %+v", i, got, w)
		}
	}
}

func TestWriteMouseTempFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mouse.bin")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	res := WriteEvents(WriteEventsOptions{Path: path, Kind: KindMouse, Count: 1, IntervalMs: 0})
	if !res.OK || res.Events != 7 {
		t.Fatalf("mouse write result: %+v", res)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []InputEvent{
		{Type: EvRel, Code: RelX, Value: 5},
		{Type: EvRel, Code: RelY, Value: 5},
		{Type: EvSyn, Code: SynReport, Value: 0},
		{Type: EvKey, Code: BtnLeft, Value: 1},
		{Type: EvSyn, Code: SynReport, Value: 0},
		{Type: EvKey, Code: BtnLeft, Value: 0},
		{Type: EvSyn, Code: SynReport, Value: 0},
	}
	if len(data) != len(want)*InputEventSize {
		t.Fatalf("file size = %d, want %d", len(data), len(want)*InputEventSize)
	}
	for i, w := range want {
		got, ok := DecodeInputEvent(data[i*InputEventSize : (i+1)*InputEventSize])
		if !ok || got != w {
			t.Errorf("event[%d] = %+v, want %+v", i, got, w)
		}
	}
}

func TestWriteEventsErrors(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	res := WriteEvents(WriteEventsOptions{Path: missing, Kind: KindKeyboard, Key: KeyA, Count: 1, IntervalMs: 0})
	if res.OK || res.Errno != int(syscall.ENOENT) || res.ErrnoName != "ENOENT" || res.Error == "" {
		t.Errorf("missing path result: %+v", res)
	}
	if res.Events != 0 {
		t.Errorf("events written on open failure = %d", res.Events)
	}

	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	res = WriteEvents(WriteEventsOptions{Path: path, Kind: Kind("gamepad"), Count: 1})
	if res.OK || res.Error == "" {
		t.Errorf("bad kind accepted: %+v", res)
	}
	res = WriteEvents(WriteEventsOptions{Path: path, Kind: KindKeyboard, Key: KeyA, Count: -1})
	if res.OK || res.Error == "" {
		t.Errorf("negative count accepted: %+v", res)
	}
	res = WriteEvents(WriteEventsOptions{Path: path, Kind: KindKeyboard, Key: KeyA, Count: 1, IntervalMs: -1})
	if res.OK || res.Error == "" {
		t.Errorf("negative interval accepted: %+v", res)
	}
	// Count=0 is allowed and writes nothing.
	res = WriteEvents(WriteEventsOptions{Path: path, Kind: KindKeyboard, Key: KeyA, Count: 0})
	if !res.OK || res.Events != 0 {
		t.Errorf("count=0 result: %+v", res)
	}
	// Default keyboard key is KEY_A; default action is write-events.
	res = WriteEvents(WriteEventsOptions{Path: path, Kind: KindKeyboard, Count: 1, IntervalMs: 0})
	if !res.OK || res.Events != 4 || res.Key != int(KeyA) || res.KeyName != "KEY_A" || res.Action != "write-events" {
		t.Errorf("defaults result: %+v", res)
	}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"ok", "action", "path", "kind", "key", "keyName", "count", "intervalMs", "events", "errno", "errnoNum", "errnoName"} {
		if _, ok := m[k]; !ok {
			t.Errorf("write JSON missing key %q: %s", k, raw)
		}
	}
}
