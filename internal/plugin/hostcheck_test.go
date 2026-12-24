package plugin

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

type fakeStatInfo struct {
	mode os.FileMode
	sys  any
}

func (f fakeStatInfo) Mode() os.FileMode { return f.mode }
func (f fakeStatInfo) Sys() any          { return f.sys }

type fakeFS struct {
	stats    map[string]fakeStatInfo
	statErrs map[string]error
	dirs     map[string][]string
	readErrs map[string]error
}

func newFakeFS() *fakeFS {
	return &fakeFS{
		stats:    map[string]fakeStatInfo{},
		statErrs: map[string]error{},
		dirs:     map[string][]string{},
		readErrs: map[string]error{},
	}
}

func (f *fakeFS) Stat(name string) (StatInfo, error) {
	if err := f.statErrs[name]; err != nil {
		return nil, err
	}
	if fi, ok := f.stats[name]; ok {
		return fi, nil
	}
	return nil, os.ErrNotExist
}

func (f *fakeFS) ReadDirNames(name string) ([]string, error) {
	if err := f.readErrs[name]; err != nil {
		return nil, err
	}
	if names, ok := f.dirs[name]; ok {
		return append([]string(nil), names...), nil
	}
	return nil, os.ErrNotExist
}

func makeDev(major, minor uint32) uint64 {
	return (uint64(major&0x00000fff) << 8) |
		(uint64(minor & 0x000000ff)) |
		(uint64(minor&0xffffff00) << 12) |
		(uint64(major&0xfffff000) << 32)
}

func charInfo(major, minor, gid uint32, perm os.FileMode) fakeStatInfo {
	return fakeStatInfo{
		mode: os.ModeCharDevice | perm,
		sys:  &syscall.Stat_t{Gid: gid, Rdev: makeDev(major, minor)},
	}
}

func dirInfo(gid uint32, perm os.FileMode) fakeStatInfo {
	return fakeStatInfo{
		mode: os.ModeDir | perm,
		sys:  &syscall.Stat_t{Gid: gid},
	}
}

func writeGroupFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "group")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func validHostFixture(t *testing.T, gid uint32) (*fakeFS, HostConfig) {
	t.Helper()
	fs := newFakeFS()
	fs.stats["/dev/uinput"] = charInfo(10, 223, 0, 0o660)
	fs.stats["/dev/uhid"] = charInfo(10, 239, 0, 0o660)
	fs.stats["/dev/input"] = dirInfo(0, 0o755)
	fs.dirs["/dev/input"] = []string{"event0", "event1", "mice", "event-mouse", "event"}
	fs.stats["/dev/input/event0"] = charInfo(13, 64, gid, 0o660)
	fs.stats["/dev/input/event1"] = charInfo(13, 65, gid, 0o660)
	fs.stats["/run/udev"] = dirInfo(0, 0o755)
	fs.stats["/run/udev/data"] = dirInfo(0, 0o755)
	groupFile := writeGroupFile(t, "root:x:0:\ninput:x:995:\n")
	return fs, HostConfig{
		DevDir:         "/dev",
		GroupFile:      groupFile,
		UdevDir:        "/run/udev",
		InputGroupName: "input",
		FS:             fs,
	}
}

func TestHostCheckerOK(t *testing.T) {
	fs, cfg := validHostFixture(t, 995)
	res := NewHostChecker(cfg).Check()
	if !res.OK {
		t.Fatalf("Check failed: %v", res.Reasons)
	}
	if !res.InputGIDResolved || res.InputGID != 995 {
		t.Fatalf("InputGID = %d resolved=%v, want 995 true", res.InputGID, res.InputGIDResolved)
	}
	if len(res.Reasons) != 0 {
		t.Fatalf("unexpected reasons: %v", res.Reasons)
	}
	_ = fs
}

func TestHostCheckerInputDirGroupTraversal(t *testing.T) {
	_, cfg := validHostFixture(t, 995)
	cfg.FS.(*fakeFS).stats["/dev/input"] = dirInfo(995, 0o750)
	res := NewHostChecker(cfg).Check()
	if !res.OK {
		t.Fatalf("group-traversable /dev/input should pass: %v", res.Reasons)
	}

	cfg.FS.(*fakeFS).stats["/dev/input"] = dirInfo(994, 0o750)
	res = NewHostChecker(cfg).Check()
	if res.OK || !containsSubstring(res.Reasons, "不可遍历") {
		t.Fatalf("expected traversal failure, got ok=%v reasons=%v", res.OK, res.Reasons)
	}
}

func TestHostCheckerFailures(t *testing.T) {
	tests := []struct {
		name       string
		mutate     func(*fakeFS, *HostConfig)
		wantReason string
	}{
		{
			name: "missing uinput",
			mutate: func(fs *fakeFS, _ *HostConfig) {
				delete(fs.stats, "/dev/uinput")
			},
			wantReason: "/dev/uinput",
		},
		{
			name: "uinput wrong major minor",
			mutate: func(fs *fakeFS, _ *HostConfig) {
				fs.stats["/dev/uinput"] = charInfo(10, 222, 0, 0o660)
			},
			wantReason: "期望 10:223",
		},
		{
			name: "uinput not char",
			mutate: func(fs *fakeFS, _ *HostConfig) {
				fs.stats["/dev/uinput"] = fakeStatInfo{mode: 0o660, sys: &syscall.Stat_t{}}
			},
			wantReason: "不是字符设备",
		},
		{
			name: "uhid wrong minor",
			mutate: func(fs *fakeFS, _ *HostConfig) {
				fs.stats["/dev/uhid"] = charInfo(10, 238, 0, 0o660)
			},
			wantReason: "期望 10:239",
		},
		{
			name: "input dir not dir",
			mutate: func(fs *fakeFS, _ *HostConfig) {
				fs.stats["/dev/input"] = charInfo(13, 64, 995, 0o660)
			},
			wantReason: "不是目录",
		},
		{
			name: "input dir not traversable",
			mutate: func(fs *fakeFS, _ *HostConfig) {
				fs.stats["/dev/input"] = dirInfo(0, 0o700)
			},
			wantReason: "不可遍历",
		},
		{
			name: "no event nodes",
			mutate: func(fs *fakeFS, _ *HostConfig) {
				fs.dirs["/dev/input"] = []string{"mice", "js0"}
			},
			wantReason: "中没有 event* 节点",
		},
		{
			name: "event wrong gid",
			mutate: func(fs *fakeFS, _ *HostConfig) {
				fs.stats["/dev/input/event0"] = charInfo(13, 64, 1000, 0o660)
				fs.stats["/dev/input/event1"] = charInfo(13, 65, 1000, 0o660)
			},
			wantReason: "没有任何 /dev/input/event* 节点具有 gid 995",
		},
		{
			name: "event lacks group write",
			mutate: func(fs *fakeFS, _ *HostConfig) {
				fs.stats["/dev/input/event0"] = charInfo(13, 64, 995, 0o640)
				fs.stats["/dev/input/event1"] = charInfo(13, 65, 995, 0o600)
			},
			wantReason: "组可读写",
		},
		{
			name: "event read dir error",
			mutate: func(fs *fakeFS, _ *HostConfig) {
				fs.readErrs["/dev/input"] = errors.New("permission denied")
			},
			wantReason: "读取目录 /dev/input",
		},
		{
			name: "udev missing",
			mutate: func(fs *fakeFS, _ *HostConfig) {
				delete(fs.stats, "/run/udev")
			},
			wantReason: "stat /run/udev",
		},
		{
			name: "udev data not readable by other",
			mutate: func(fs *fakeFS, _ *HostConfig) {
				fs.stats["/run/udev/data"] = dirInfo(0, 0o750)
			},
			wantReason: "/run/udev/data 对 other 不可读/不可进入",
		},
		{
			name: "group missing",
			mutate: func(_ *fakeFS, cfg *HostConfig) {
				cfg.GroupFile = writeGroupFile(t, "root:x:0:\n")
			},
			wantReason: `找不到组 "input"`,
		},
		{
			name: "group file missing",
			mutate: func(_ *fakeFS, cfg *HostConfig) {
				cfg.GroupFile = filepath.Join(t.TempDir(), "does-not-exist")
			},
			wantReason: "读取宿主 group 文件",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fs, cfg := validHostFixture(t, 995)
			tc.mutate(fs, &cfg)
			res := NewHostChecker(cfg).Check()
			if res.OK {
				t.Fatalf("Check unexpectedly OK")
			}
			if !containsSubstring(res.Reasons, tc.wantReason) {
				t.Fatalf("reasons %q do not contain %q", res.Reason(), tc.wantReason)
			}
		})
	}
}

func TestHostCheckerCollectsMultipleReasons(t *testing.T) {
	fs, cfg := validHostFixture(t, 995)
	delete(fs.stats, "/dev/uinput")
	fs.stats["/run/udev/data"] = dirInfo(0, 0o700)
	res := NewHostChecker(cfg).Check()
	if res.OK || len(res.Reasons) < 2 {
		t.Fatalf("expected multiple reasons, got ok=%v reasons=%v", res.OK, res.Reasons)
	}
}

func containsSubstring(list []string, substr string) bool {
	for _, s := range list {
		if strings.Contains(s, substr) {
			return true
		}
	}
	return false
}

func TestParseGroupGID(t *testing.T) {
	tests := []struct {
		name    string
		content string
		group   string
		want    uint32
		wantErr string
	}{
		{name: "simple", content: "root:x:0:\ninput:x:995:\n", group: "input", want: 995},
		{name: "comments and blanks", content: "# comment\n\nroot:x:0:\ninput:x:42:alice,bob\n", group: "input", want: 42},
		{name: "crlf", content: "root:x:0:\r\ninput:x:77:\r\n", group: "input", want: 77},
		{name: "duplicate same gid", content: "input:x:5:\ninput:x:5:\n", group: "input", want: 5},
		{name: "duplicate conflicting gid", content: "input:x:5:\ninput:x:6:\n", group: "input", wantErr: "存在冲突的 gid"},
		{name: "malformed matching", content: "input:x\n", group: "input", wantErr: "条目格式错误"},
		{name: "invalid gid", content: "input:x:abc:\n", group: "input", wantErr: "无效"},
		{name: "missing", content: "root:x:0:\n", group: "input", wantErr: "找不到组"},
		{name: "empty name", content: "input:x:1:\n", group: "", wantErr: "为空"},
		{name: "substring not matched", content: "input2:x:9:\n", group: "input", wantErr: "找不到组"},
		{name: "negative gid", content: "input:x:-1:\n", group: "input", wantErr: "无效"},
		{name: "overflow gid", content: "input:x:4294967296:\n", group: "input", wantErr: "无效"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gid, err := ParseGroupGID([]byte(tc.content), tc.group)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got gid=%d err=%v, want error containing %q", gid, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if gid != tc.want {
				t.Fatalf("gid = %d, want %d", gid, tc.want)
			}
		})
	}
}

func TestLookupGroupGID(t *testing.T) {
	path := writeGroupFile(t, "root:x:0:\ninput:x:1234:\n")
	gid, err := LookupGroupGID(path, "input")
	if err != nil || gid != 1234 {
		t.Fatalf("LookupGroupGID = %d, %v", gid, err)
	}
	if _, err := LookupGroupGID(filepath.Join(t.TempDir(), "missing"), "input"); err == nil {
		t.Fatalf("expected error for missing group file")
	}
}

func TestDeviceMajorMinor(t *testing.T) {
	cases := []struct {
		major, minor uint32
	}{
		{10, 223},
		{10, 239},
		{13, 64},
		{4095, 1048575},
		{0, 0},
	}
	for _, tc := range cases {
		dev := makeDev(tc.major, tc.minor)
		gotMajor, gotMinor := deviceMajorMinor(dev)
		if gotMajor != tc.major || gotMinor != tc.minor {
			t.Errorf("makeDev(%d,%d) -> %d:%d", tc.major, tc.minor, gotMajor, gotMinor)
		}
	}
	// known Linux encoding for 10:223 is 2783
	if got := makeDev(10, 223); got != 2783 {
		t.Errorf("makeDev(10,223) = %d, want 2783", got)
	}
}

func TestIsEventNodeName(t *testing.T) {
	for name, want := range map[string]bool{
		"event0":     true,
		"event123":   true,
		"event":      false,
		"event-":     false,
		"event0x":    false,
		"eventmouse": false,
		"mice":       false,
		"by-id":      false,
		"event00":    true,
	} {
		if got := isEventNodeName(name); got != want {
			t.Errorf("isEventNodeName(%q) = %v, want %v", name, got, want)
		}
	}
}
