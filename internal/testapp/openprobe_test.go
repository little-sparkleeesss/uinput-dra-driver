package testapp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestParseOpenMode(t *testing.T) {
	cases := []struct {
		in        string
		canonical string
		access    int
		wantErr   bool
	}{
		{"", "rw", syscall.O_RDWR, false},
		{"rw", "rw", syscall.O_RDWR, false},
		{"RW", "rw", syscall.O_RDWR, false},
		{"ro", "ro", syscall.O_RDONLY, false},
		{"r", "ro", syscall.O_RDONLY, false},
		{"wo", "wo", syscall.O_WRONLY, false},
		{"rwx", "", 0, true},
		{"write", "wo", syscall.O_WRONLY, false},
	}
	for _, tc := range cases {
		m, err := ParseOpenMode(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseOpenMode(%q) succeeded, want error", tc.in)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseOpenMode(%q): %v", tc.in, err)
			continue
		}
		if m.Canonical != tc.canonical || m.Access != tc.access {
			t.Errorf("ParseOpenMode(%q) = {%q,%#x}, want {%q,%#x}", tc.in, m.Canonical, m.Access, tc.canonical, tc.access)
		}
	}
}

func TestErrnoHelpers(t *testing.T) {
	if got := ErrnoName(syscall.EACCES); got != "EACCES" {
		t.Errorf("ErrnoName(EACCES) = %q", got)
	}
	if got := ErrnoName(syscall.EPERM); got != "EPERM" {
		t.Errorf("ErrnoName(EPERM) = %q", got)
	}
	if got := ErrnoName(nil); got != "" {
		t.Errorf("ErrnoName(nil) = %q", got)
	}
	if got := ErrnoNum(nil); got != 0 {
		t.Errorf("ErrnoNum(nil) = %d", got)
	}
	_, err := os.Open(filepath.Join(t.TempDir(), "missing"))
	if err == nil {
		t.Fatal("os.Open missing succeeded")
	}
	if ErrnoName(err) != "ENOENT" || ErrnoNum(err) != int(syscall.ENOENT) {
		t.Errorf("os.Open missing: name=%q num=%d", ErrnoName(err), ErrnoNum(err))
	}
	if got := ErrnoNameByNum(int(syscall.EACCES)); got != "EACCES" {
		t.Errorf("ErrnoNameByNum(13) = %q", got)
	}
	if got := ErrnoNameByNum(0); got != "" {
		t.Errorf("ErrnoNameByNum(0) = %q", got)
	}
	if got := ErrnoName(plainError("not an errno")); got != "" {
		t.Errorf("ErrnoName(non-errno) = %q", got)
	}
	if got := ErrnoNum(plainError("not an errno")); got != 0 {
		t.Errorf("ErrnoNum(non-errno) = %d", got)
	}
}

type plainError string

func (e plainError) Error() string { return string(e) }

func TestMakeDevDecodeDev(t *testing.T) {
	if got := MakeDev(13, 64); got != 3392 {
		t.Errorf("MakeDev(13,64) = %d, want 3392", got)
	}
	cases := []struct {
		major, minor uint32
		wantDev      uint64
	}{
		{0, 0, 0},
		{13, 64, 0xd40},
		{10, 223, 10<<8 | 223},
		{10, 239, 10<<8 | 239},
		{1, 3, 1<<8 | 3},
		{0xfff, 0xff, 0xfff<<8 | 0xff},
		{0x12345, 0x6789a, 0},
	}
	for _, tc := range cases {
		dev := MakeDev(tc.major, tc.minor)
		if tc.wantDev != 0 || (tc.major == 0 && tc.minor == 0) {
			if dev != tc.wantDev {
				t.Errorf("MakeDev(%#x,%#x) = %#x, want %#x", tc.major, tc.minor, dev, tc.wantDev)
			}
		}
		maj, min := DecodeDev(dev)
		if maj != tc.major || min != tc.minor {
			t.Errorf("DecodeDev(MakeDev(%#x,%#x)) = %#x,%#x", tc.major, tc.minor, maj, min)
		}
	}
	// Known Linux encoding: /dev/null 1:3 -> 0x103; /dev/uinput 10:223 -> 0xa00|0xdf=0xadf.
	if got := MakeDev(1, 3); got != 0x103 {
		t.Errorf("MakeDev(1,3) = %#x, want 0x103", got)
	}
	if got := MakeDev(10, 223); got != 0xadf {
		t.Errorf("MakeDev(10,223) = %#x, want 0xadf", got)
	}
}

func TestOpenDevice(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "dev")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	res := OpenDevice(path, OpenMode{Canonical: "rw", Access: syscall.O_RDWR}, 0)
	if !res.OK || !res.Opened || res.Errno != 0 || res.ErrnoNum != 0 || res.ErrnoName != "" || res.Error != "" {
		t.Errorf("open rw success result mismatch: %+v", res)
	}
	if res.Action != "open" || res.Path != path || res.Flags != "rw" {
		t.Errorf("open rw fields mismatch: %+v", res)
	}
	// ro mode.
	ro, err := ParseOpenMode("ro")
	if err != nil {
		t.Fatal(err)
	}
	res = OpenDevice(path, ro, 0)
	if !res.Opened || res.Flags != "ro" {
		t.Errorf("open ro mismatch: %+v", res)
	}
	// Missing file.
	missing := filepath.Join(dir, "missing")
	res = OpenDevice(missing, OpenMode{Canonical: "rw", Access: syscall.O_RDWR}, 0)
	if res.OK || res.Opened || res.Errno != int(syscall.ENOENT) || res.ErrnoName != "ENOENT" || res.Error == "" {
		t.Errorf("open missing mismatch: %+v", res)
	}
}

func TestOpenDeviceEACCES(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root; DAC permission bits are bypassed")
	}
	path := filepath.Join(t.TempDir(), "denied")
	if err := os.WriteFile(path, []byte("x"), 0o000); err != nil {
		t.Fatal(err)
	}
	res := OpenDevice(path, OpenMode{Canonical: "rw", Access: syscall.O_RDWR}, 0)
	if res.OK || res.Opened {
		t.Fatalf("open of 000 file succeeded: %+v", res)
	}
	if res.Errno != int(syscall.EACCES) || res.ErrnoNum != int(syscall.EACCES) || res.ErrnoName != "EACCES" {
		t.Errorf("open 000 errno = %d/%d/%q, want EACCES", res.Errno, res.ErrnoNum, res.ErrnoName)
	}
	if res.Error == "" {
		t.Errorf("open 000 error string empty")
	}
}

func TestProbeDir(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"event0", "event1", "mouse0", "mice", "js0", "other", "eventX"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	res := ProbeDir(ProbeOptions{Dir: dir, Flags: "rw"})
	if !res.OK || res.Action != "probe" || res.Dir != dir || res.Flags != "rw" || res.ListOnly {
		t.Fatalf("probe result fields mismatch: %+v", res)
	}
	// Default filter: event* prefix only (eventX matches the event* prefix too).
	if len(res.Results) != 3 {
		t.Fatalf("probe default results = %d (%+v), want 3", len(res.Results), res.Results)
	}
	if res.Results[0].Name != "event0" || res.Results[1].Name != "event1" || res.Results[2].Name != "eventX" {
		t.Errorf("probe results not lexicographic event*: %+v", res.Results)
	}
	for _, r := range res.Results {
		if r.Opened == nil || !*r.Opened || r.Errno == nil || *r.Errno != 0 || r.ErrnoName == nil || *r.ErrnoName != "" {
			t.Errorf("probe expected opened entry, got %+v", r)
		}
	}

	resAll := ProbeDir(ProbeOptions{Dir: dir, Flags: "ro", All: true})
	if !resAll.OK {
		t.Fatalf("probe --all failed: %+v", resAll)
	}
	wantNames := []string{"event0", "event1", "eventX", "js0", "mice", "mouse0"}
	if len(resAll.Results) != len(wantNames) {
		t.Fatalf("probe --all results = %d, want %d: %+v", len(resAll.Results), len(wantNames), resAll.Results)
	}
	for i, want := range wantNames {
		if resAll.Results[i].Name != want {
			t.Errorf("probe --all [%d] = %q, want %q", i, resAll.Results[i].Name, want)
		}
		if resAll.Results[i].Opened == nil || !*resAll.Results[i].Opened {
			t.Errorf("probe --all [%d] not opened: %+v", i, resAll.Results[i])
		}
	}

	resList := ProbeDir(ProbeOptions{Dir: dir, Flags: "rw", ListOnly: true})
	if !resList.OK || !resList.ListOnly {
		t.Fatalf("probe --list-only failed: %+v", resList)
	}
	if len(resList.Results) != 3 {
		t.Fatalf("probe --list-only results = %d, want 3", len(resList.Results))
	}
	for _, r := range resList.Results {
		if r.Opened != nil || r.Errno != nil || r.ErrnoName != nil {
			t.Errorf("list-only entry should not carry open results: %+v", r)
		}
	}
	raw, err := json.Marshal(resList.Results[0])
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["opened"]; ok {
		t.Errorf("list-only JSON unexpectedly contains opened: %s", raw)
	}
	if m["name"] != "event0" || m["path"] != filepath.Join(dir, "event0") {
		t.Errorf("list-only JSON mismatch: %s", raw)
	}
}

func TestProbeDirEACCESEntry(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root; DAC permission bits are bypassed")
	}
	dir := t.TempDir()
	open := filepath.Join(dir, "event0")
	denied := filepath.Join(dir, "event1")
	if err := os.WriteFile(open, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(denied, nil, 0o000); err != nil {
		t.Fatal(err)
	}
	res := ProbeDir(ProbeOptions{Dir: dir, Flags: "rw"})
	if !res.OK {
		t.Fatalf("probe failed: %+v", res)
	}
	if len(res.Results) != 2 {
		t.Fatalf("got %d results, want 2", len(res.Results))
	}
	if !*res.Results[0].Opened || *res.Results[0].Errno != 0 {
		t.Errorf("event0 unexpected: %+v", res.Results[0])
	}
	r1 := res.Results[1]
	if *r1.Opened || *r1.Errno != int(syscall.EACCES) || *r1.ErrnoName != "EACCES" {
		t.Errorf("event1 unexpected: opened=%v errno=%v name=%v", *r1.Opened, *r1.Errno, *r1.ErrnoName)
	}
}

func TestProbeDirErrors(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	res := ProbeDir(ProbeOptions{Dir: missing, Flags: "rw"})
	if res.OK {
		t.Errorf("probe missing dir OK")
	}
	if res.Errno != int(syscall.ENOENT) || res.ErrnoName != "ENOENT" || res.Error == "" {
		t.Errorf("probe missing dir fields: %+v", res)
	}
	if res.Results == nil || len(res.Results) != 0 {
		t.Errorf("probe missing dir results should be empty non-nil: %#v", res.Results)
	}
}

func TestMknodOpenFailurePaths(t *testing.T) {
	res := MknodOpen(MknodOpenOptions{
		Major: 13,
		Minor: 77,
		Path:  filepath.Join(t.TempDir(), "missing-parent", "node"),
		Flags: "rw",
	})
	if res.OK || res.Opened || res.MknodOK {
		t.Fatalf("mknod unexpectedly succeeded: %+v", res)
	}
	if res.MknodErrno != int(syscall.ENOENT) || res.MknodErrnoName != "ENOENT" || res.MknodError == "" {
		t.Errorf("mknod stage fields: %+v", res)
	}
	if res.Errno != int(syscall.ENOENT) || res.ErrnoName != "ENOENT" || res.Error == "" {
		t.Errorf("top-level error fields: %+v", res)
	}
	if res.Dev != MakeDev(13, 77) {
		t.Errorf("dev = %#x, want %#x", res.Dev, MakeDev(13, 77))
	}

	// Default path derivation from --tmpdir and --minor.
	missingTmp := filepath.Join(t.TempDir(), "no-such-tmp")
	res = MknodOpen(MknodOpenOptions{Major: 13, Minor: 78, TmpDir: missingTmp})
	wantPath := filepath.Join(missingTmp, "testctl-input-78")
	if res.Path != wantPath {
		t.Errorf("default path = %q, want %q", res.Path, wantPath)
	}
	if res.MknodOK || res.MknodErrnoName != "ENOENT" {
		t.Errorf("default path mknod result: %+v", res)
	}

	// Invalid flags string.
	res = MknodOpen(MknodOpenOptions{Major: 13, Minor: 79, Path: filepath.Join(t.TempDir(), "x"), Flags: "bogus"})
	if res.OK || res.Error == "" {
		t.Errorf("invalid flags result: %+v", res)
	}
}

func TestBindMountOpenFailureCleanup(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "mnt")
	src := filepath.Join(base, "nonexistent-src")
	start := time.Now()
	res := BindMountOpen(BindMountOpenOptions{Src: src, Dir: dir, Flags: "rw"})
	_ = start
	if res.OK || res.Opened || res.MountOK {
		t.Fatalf("bind mount unexpectedly succeeded: %+v", res)
	}
	if res.MountErrnoName == "" || res.MountErrno == 0 {
		t.Errorf("missing mount errno: %+v", res)
	}
	// Non-root lacks CAP_SYS_ADMIN (EPERM); root resolves the missing src (ENOENT).
	if res.MountErrnoName != "EPERM" && res.MountErrnoName != "ENOENT" && res.MountErrnoName != "EACCES" {
		t.Errorf("unexpected mount errno: %s (%d)", res.MountErrnoName, res.MountErrno)
	}
	if !res.Cleaned {
		t.Errorf("cleanup not reported: %+v", res)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("mount dir %s still exists after cleanup (err=%v)", dir, err)
	}
	if _, err := os.Stat(res.Target); !os.IsNotExist(err) {
		t.Errorf("mount target %s still exists after cleanup (err=%v)", res.Target, err)
	}
}

func TestBindMountOpenValidation(t *testing.T) {
	res := BindMountOpen(BindMountOpenOptions{Dir: t.TempDir()})
	if res.OK || res.Error == "" {
		t.Errorf("empty src accepted: %+v", res)
	}
	res = BindMountOpen(BindMountOpenOptions{Src: "/", Dir: t.TempDir()})
	if res.OK || res.Error == "" {
		t.Errorf("root src accepted: %+v", res)
	}
	res = BindMountOpen(BindMountOpenOptions{Src: "/x", Dir: t.TempDir(), Flags: "nope"})
	if res.OK || res.Error == "" {
		t.Errorf("invalid flags accepted: %+v", res)
	}
}

func TestResultJSONShapes(t *testing.T) {
	raw, err := json.Marshal(OpenResult{OK: false, Action: "open", Path: "/dev/input/event3", Flags: "rw", Opened: false, Errno: 13, ErrnoNum: 13, ErrnoName: "EACCES", Error: "permission denied"})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"ok", "action", "path", "flags", "opened", "errno", "errnoNum", "errnoName", "error"} {
		if _, ok := m[k]; !ok {
			t.Errorf("open JSON missing key %q: %s", k, raw)
		}
	}
	if m["errno"].(float64) != 13 || m["errnoName"].(string) != "EACCES" || m["opened"].(bool) {
		t.Errorf("open JSON values mismatch: %s", raw)
	}

	cr := CreateResult{
		OK: true, Action: "create-uinput", Kind: "keyboard", Name: "kb",
		Node: "/dev/input/event9", Minor: 73, Major: 13, InputName: "input9",
		Syspath: "/sys/devices/virtual/input/input9", Discovered: true,
	}
	raw, err = json.Marshal(cr)
	if err != nil {
		t.Fatal(err)
	}
	m = map[string]any{}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"ok", "action", "kind", "name", "node", "minor", "major", "inputName", "syspath", "discovered"} {
		if _, ok := m[k]; !ok {
			t.Errorf("create JSON missing key %q: %s", k, raw)
		}
	}
	if m["node"] != "/dev/input/event9" || m["minor"].(float64) != 73 || m["major"].(float64) != 13 || m["syspath"] != "/sys/devices/virtual/input/input9" {
		t.Errorf("create JSON values mismatch: %s", raw)
	}
}
