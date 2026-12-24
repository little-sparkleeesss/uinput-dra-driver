package testapp

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type fakeInput struct {
	inputName string
	eventName string
	name      string
	uniq      string
	phys      string
	major     int
	minor     int
}

// addFakeInput creates a realistic sysfs layout under root:
//
//	devices/virtual/input/<inputName>/name,uniq,phys
//	devices/virtual/input/<inputName>/<eventName>/{dev,device -> ../../<inputName>}
//	class/input/<eventName> -> ../../devices/virtual/input/<inputName>/<eventName>
func addFakeInputErr(root string, f fakeInput) error {
	if f.major == 0 && f.minor == 0 {
		f.major, f.minor = 13, 64
	}
	if f.inputName == "" {
		f.inputName = "input0"
	}
	if f.eventName == "" {
		f.eventName = "event0"
	}
	inputDir := filepath.Join(root, "devices", "virtual", "input", f.inputName)
	eventDir := filepath.Join(inputDir, f.eventName)
	if err := os.MkdirAll(eventDir, 0o755); err != nil {
		return fmt.Errorf("mkdir eventDir: %w", err)
	}
	writeFile := func(path, content string) error {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			return fmt.Errorf("write %s: %w", path, err)
		}
		return nil
	}
	if err := writeFile(filepath.Join(inputDir, "name"), f.name+"\n"); err != nil {
		return err
	}
	if f.uniq != "" {
		if err := writeFile(filepath.Join(inputDir, "uniq"), f.uniq+"\n"); err != nil {
			return err
		}
	}
	if f.phys != "" {
		if err := writeFile(filepath.Join(inputDir, "phys"), f.phys+"\n"); err != nil {
			return err
		}
	}
	if err := writeFile(filepath.Join(eventDir, "dev"), fmt.Sprintf("%d:%d\n", f.major, f.minor)); err != nil {
		return err
	}
	if err := os.Symlink(filepath.Join("..", "..", f.inputName), filepath.Join(eventDir, "device")); err != nil {
		return fmt.Errorf("symlink device: %w", err)
	}
	classDir := filepath.Join(root, "class", "input")
	if err := os.MkdirAll(classDir, 0o755); err != nil {
		return fmt.Errorf("mkdir class/input: %w", err)
	}
	link := filepath.Join(classDir, f.eventName)
	target := filepath.Join("..", "..", "devices", "virtual", "input", f.inputName, f.eventName)
	if err := os.Symlink(target, link); err != nil {
		return fmt.Errorf("symlink class event: %w", err)
	}
	// Also add non-event class entries to verify they are ignored.
	for _, extra := range []string{f.inputName, "mice", "mouse0"} {
		_ = os.Symlink("devices/virtual/input/"+f.inputName, filepath.Join(classDir, extra))
	}
	return nil
}

func addFakeInput(t *testing.T, root string, f fakeInput) {
	t.Helper()
	if err := addFakeInputErr(root, f); err != nil {
		t.Fatal(err)
	}
}

func TestListEventNodesRealistic(t *testing.T) {
	root := t.TempDir()
	addFakeInput(t, root, fakeInput{inputName: "input0", eventName: "event0", name: "Test Keyboard", uniq: "u0", phys: "p0", major: 13, minor: 64})
	addFakeInput(t, root, fakeInput{inputName: "input1", eventName: "event3", name: "Test Mouse", major: 13, minor: 67})
	nodes, err := ListEventNodes(root)
	if err != nil {
		t.Fatalf("ListEventNodes: %v", err)
	}
	if len(nodes) != 2 {
		t.Fatalf("got %d nodes, want 2: %+v", len(nodes), nodes)
	}
	n := nodes[0]
	if n.EventName != "event0" || n.Index != 0 || n.Name != "Test Keyboard" || n.Uniq != "u0" || n.Phys != "p0" {
		t.Errorf("event0 metadata mismatch: %+v", n)
	}
	if n.Major != 13 || n.Minor != 64 {
		t.Errorf("event0 dev = %d:%d, want 13:64", n.Major, n.Minor)
	}
	if n.InputName != "input0" {
		t.Errorf("event0 InputName = %q, want input0", n.InputName)
	}
	wantDev, _ := filepath.EvalSymlinks(filepath.Join(root, "devices", "virtual", "input", "input0"))
	if n.DeviceDir != wantDev {
		t.Errorf("event0 DeviceDir = %q, want %q", n.DeviceDir, wantDev)
	}
	if n.DevPath != filepath.Join(root, "class", "input", "event0") {
		t.Errorf("event0 DevPath = %q", n.DevPath)
	}
	if nodes[1].EventName != "event3" || nodes[1].Index != 3 || nodes[1].InputName != "input1" || nodes[1].Minor != 67 {
		t.Errorf("event3 metadata mismatch: %+v", nodes[1])
	}
}

func TestListEventNodesUeventFallbackAndRawSymlink(t *testing.T) {
	root := t.TempDir()
	classDir := filepath.Join(root, "class", "input")
	if err := os.MkdirAll(filepath.Join(classDir, "event7"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Plain directory with only a uevent file (no device/name, no dev).
	uevent := "NAME=\"Uevent Device\"\nMAJOR=13\nMINOR=70\nUNIQ=\"uq\"\nPHYS=\"ph\"\n"
	if err := os.WriteFile(filepath.Join(classDir, "event7", "uevent"), []byte(uevent), 0o644); err != nil {
		t.Fatal(err)
	}
	// Dangling class symlink: target directory does not exist, but the
	// symlink path still reveals input8.
	if err := os.Symlink("../../devices/virtual/input/input8/event8", filepath.Join(classDir, "event8")); err != nil {
		t.Fatal(err)
	}
	nodes, err := ListEventNodes(root)
	if err != nil {
		t.Fatalf("ListEventNodes: %v", err)
	}
	if len(nodes) != 2 {
		t.Fatalf("got %d nodes, want 2: %+v", len(nodes), nodes)
	}
	n7, n8 := nodes[0], nodes[1]
	if n7.EventName != "event7" || n7.Name != "Uevent Device" || n7.Uniq != "uq" || n7.Phys != "ph" || n7.Major != 13 || n7.Minor != 70 {
		t.Errorf("uevent fallback mismatch: %+v", n7)
	}
	if n7.InputName != "" {
		t.Errorf("event7 should have no InputName, got %q", n7.InputName)
	}
	if n8.EventName != "event8" || n8.InputName != "input8" {
		t.Errorf("raw symlink fallback mismatch: %+v", n8)
	}
	if n8.Major != -1 || n8.Minor != -1 || n8.Name != "" {
		t.Errorf("event8 should have unknown metadata, got %+v", n8)
	}
}

func TestListEventNodesErrors(t *testing.T) {
	if _, err := ListEventNodes(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Errorf("expected error for missing class dir")
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "class", "input"), 0o755); err != nil {
		t.Fatal(err)
	}
	nodes, err := ListEventNodes(root)
	if err != nil {
		t.Fatalf("empty class dir: %v", err)
	}
	if len(nodes) != 0 {
		t.Errorf("got %d nodes in empty dir", len(nodes))
	}
}

func TestNameMatches(t *testing.T) {
	cases := []struct {
		actual, want string
		ok           bool
	}{
		{"kb", "kb", true},
		{"kb Keyboard", "kb", true},
		{"kb Mouse", "kb", true},
		{"kb Touchscreen", "kb", true},
		{"kb Other", "kb", false},
		{"kb2", "kb", false},
		{"kb  Keyboard", "kb", false},
		{"x kb", "kb", false},
		{"kb", "kb ", false},
		{"", "kb", false},
		{"kb", "", false},
	}
	for _, tc := range cases {
		if got := NameMatches(tc.actual, tc.want); got != tc.ok {
			t.Errorf("NameMatches(%q, %q) = %v, want %v", tc.actual, tc.want, got, tc.ok)
		}
	}
}

func TestDiscoverByNameWithSnapshot(t *testing.T) {
	root := t.TempDir()
	addFakeInput(t, root, fakeInput{inputName: "input0", eventName: "event0", name: "same-name", major: 13, minor: 64})
	snap, err := GetEventSnapshot(root)
	if err != nil {
		t.Fatalf("GetEventSnapshot: %v", err)
	}
	// New device with the same name but different minor/input.
	addFakeInput(t, root, fakeInput{inputName: "input1", eventName: "event1", name: "same-name", major: 13, minor: 65})
	n, err := DiscoverEventNode(DiscoverOptions{
		SysfsRoot:    root,
		Name:         "same-name",
		Before:       &snap,
		Timeout:      time.Second,
		PollInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("DiscoverEventNode: %v", err)
	}
	if n.EventName != "event1" {
		t.Errorf("discovered %s, want new node event1 (old node must be ignored)", n.EventName)
	}
	if n.Minor != 65 || n.InputName != "input1" {
		t.Errorf("discovered metadata mismatch: %+v", n)
	}
}

func TestDiscoverPrefersUniqAndPhys(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "class", "input"), 0o755); err != nil {
		t.Fatal(err)
	}
	snap, err := GetEventSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	addFakeInput(t, root, fakeInput{inputName: "input2", eventName: "event2", name: "dup", uniq: "other", phys: "physA", major: 13, minor: 66})
	addFakeInput(t, root, fakeInput{inputName: "input3", eventName: "event3", name: "dup", uniq: "mine", phys: "physB", major: 13, minor: 67})
	n, err := DiscoverEventNode(DiscoverOptions{
		SysfsRoot:    root,
		Name:         "dup",
		Uniq:         "mine",
		Phys:         "physB",
		Before:       &snap,
		Timeout:      time.Second,
		PollInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("DiscoverEventNode: %v", err)
	}
	if n.EventName != "event3" {
		t.Errorf("discovered %s, want event3 (uniq/phys match)", n.EventName)
	}
}

func TestDiscoverByInputNameAndSuffix(t *testing.T) {
	root := t.TempDir()
	addFakeInput(t, root, fakeInput{inputName: "input4", eventName: "event4", name: "kernel-added Keyboard", major: 13, minor: 68})
	// InputName match ignores the name.
	n, err := DiscoverEventNode(DiscoverOptions{
		SysfsRoot: root,
		InputName: "input4",
		Name:      "unrelated",
		Timeout:   time.Second,
	})
	if err != nil {
		t.Fatalf("InputName discover: %v", err)
	}
	if n.EventName != "event4" {
		t.Errorf("got %s, want event4", n.EventName)
	}
	// Name matching tolerates a kernel HID suffix.
	n2, err := DiscoverEventNode(DiscoverOptions{
		SysfsRoot: root,
		Name:      "kernel-added",
		Timeout:   time.Second,
	})
	if err != nil {
		t.Fatalf("suffix discover: %v", err)
	}
	if n2.EventName != "event4" {
		t.Errorf("got %s, want event4", n2.EventName)
	}
}

func TestDiscoverTimeout(t *testing.T) {
	root := t.TempDir()
	addFakeInput(t, root, fakeInput{inputName: "input0", eventName: "event0", name: "existing", major: 13, minor: 64})
	start := time.Now()
	_, err := DiscoverEventNode(DiscoverOptions{
		SysfsRoot:    root,
		Name:         "missing",
		Timeout:      80 * time.Millisecond,
		PollInterval: 10 * time.Millisecond,
	})
	if !errors.Is(err, ErrDiscoveryTimeout) {
		t.Fatalf("err = %v, want ErrDiscoveryTimeout", err)
	}
	if elapsed := time.Since(start); elapsed < 60*time.Millisecond {
		t.Errorf("timeout returned too early: %v", elapsed)
	}
}

func TestDiscoverUnavailable(t *testing.T) {
	// Missing class/input directory.
	_, err := DiscoverEventNode(DiscoverOptions{SysfsRoot: filepath.Join(t.TempDir(), "nope"), Name: "x", Timeout: 200 * time.Millisecond})
	if !errors.Is(err, ErrSysfsUnavailable) {
		t.Errorf("missing sysfs err = %v, want ErrSysfsUnavailable", err)
	}

	// Empty class/input directory: reported unavailable after ZeroGrace.
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "class", "input"), 0o755); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = DiscoverEventNode(DiscoverOptions{
		SysfsRoot: root,
		Name:      "x",
		Timeout:   time.Second,
		ZeroGrace: 20 * time.Millisecond,
	})
	if !errors.Is(err, ErrSysfsUnavailable) {
		t.Errorf("empty class dir err = %v, want ErrSysfsUnavailable", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Errorf("empty class dir took too long: %v", elapsed)
	}

	// Event entries whose metadata is entirely unreadable.
	root2 := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root2, "class", "input", "event0"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = DiscoverEventNode(DiscoverOptions{
		SysfsRoot: root2,
		Name:      "x",
		Timeout:   time.Second,
		ZeroGrace: 20 * time.Millisecond,
	})
	if !errors.Is(err, ErrSysfsUnavailable) {
		t.Errorf("unreadable metadata err = %v, want ErrSysfsUnavailable", err)
	}
}

func TestDiscoverAppearsDuringZeroGrace(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "class", "input"), 0o755); err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() {
		time.Sleep(30 * time.Millisecond)
		errc <- addFakeInputErr(root, fakeInput{inputName: "input9", eventName: "event9", name: "late", major: 13, minor: 73})
	}()
	n, err := DiscoverEventNode(DiscoverOptions{
		SysfsRoot:    root,
		Name:         "late",
		Timeout:      time.Second,
		PollInterval: 5 * time.Millisecond,
		ZeroGrace:    500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("DiscoverEventNode: %v", err)
	}
	if n.EventName != "event9" || n.Minor != 73 {
		t.Errorf("unexpected node: %+v", n)
	}
	if err := <-errc; err != nil {
		t.Fatalf("late fake input creation failed: %v", err)
	}
}

func TestSnapshotNewness(t *testing.T) {
	root := t.TempDir()
	addFakeInput(t, root, fakeInput{inputName: "input0", eventName: "event0", name: "a", uniq: "u", phys: "p", major: 13, minor: 64})
	snap, err := GetEventSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := ListEventNodes(root)
	if err != nil {
		t.Fatal(err)
	}
	if isNewEvent(nodes[0], snap) {
		t.Errorf("existing event reported as new")
	}
	// Same event name but different identity must count as new.
	changed := nodes[0]
	changed.Minor = 99
	if !isNewEvent(changed, snap) {
		t.Errorf("identity change not detected as new")
	}
	// Missing from snapshot counts as new.
	missing := nodes[0]
	missing.EventName = "event5"
	if !isNewEvent(missing, snap) {
		t.Errorf("event absent from snapshot not reported new")
	}
	if !isNewEvent(nodes[0], nil) {
		t.Errorf("nil snapshot should treat nodes as eligible")
	}
}

func TestParseDevFileAndEventNodePath(t *testing.T) {
	if maj, min, ok := ParseDevFile("13:64\n"); !ok || maj != 13 || min != 64 {
		t.Errorf("ParseDevFile(13:64) = %d,%d,%v", maj, min, ok)
	}
	if _, _, ok := ParseDevFile("bogus"); ok {
		t.Errorf("ParseDevFile accepted bogus")
	}
	if got := EventNodePath("", "event3"); got != "/dev/input/event3" {
		t.Errorf("EventNodePath default = %q", got)
	}
	if got := EventNodePath("/tmp/dev/input", "event3"); got != filepath.Join("/tmp/dev/input", "event3") {
		t.Errorf("EventNodePath custom = %q", got)
	}
}

func TestDiscoverDoesNotMatchPrefixByName(t *testing.T) {
	root := t.TempDir()
	addFakeInput(t, root, fakeInput{inputName: "input0", eventName: "event0", name: "kb2", major: 13, minor: 64})
	_, err := DiscoverEventNode(DiscoverOptions{
		SysfsRoot:    root,
		Name:         "kb",
		Timeout:      50 * time.Millisecond,
		PollInterval: 10 * time.Millisecond,
	})
	if !errors.Is(err, ErrDiscoveryTimeout) {
		t.Errorf("err = %v, want ErrDiscoveryTimeout", err)
	}
}
