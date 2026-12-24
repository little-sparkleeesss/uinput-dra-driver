package testapp

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func runCLI(t *testing.T, args ...string) (code int, raw string, m map[string]any, stderr string) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	code = Run(args, &outBuf, &errBuf)
	raw = outBuf.String()
	stderr = errBuf.String()
	if raw == "" {
		return code, raw, nil, stderr
	}
	lines := strings.Split(strings.TrimSuffix(raw, "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected exactly one JSON line on stdout, got %d: %q", len(lines), raw)
	}
	m = map[string]any{}
	if err := json.Unmarshal([]byte(lines[0]), &m); err != nil {
		t.Fatalf("stdout is not valid JSON (%v): %q", err, raw)
	}
	return code, raw, m, stderr
}

func TestCLIUsageErrors(t *testing.T) {
	code, _, m, _ := runCLI(t)
	if code != 2 || m["ok"] != false || m["action"] != "usage" || m["error"] == "" {
		t.Errorf("no args: code=%d m=%v", code, m)
	}
	code, _, m, _ = runCLI(t, "bogus")
	if code != 2 || m["ok"] != false || m["error"] == "" {
		t.Errorf("unknown command: code=%d m=%v", code, m)
	}
	code, _, m, _ = runCLI(t, "open", "--path", "/x", "--flags", "wat")
	if code != 2 || m["ok"] != false || m["action"] != "open" {
		t.Errorf("bad flags: code=%d m=%v", code, m)
	}
	code, _, m, _ = runCLI(t, "open")
	if code != 2 || m["action"] != "open" {
		t.Errorf("open missing path: code=%d m=%v", code, m)
	}
	code, _, m, _ = runCLI(t, "open", "--path", "/x", "extra")
	if code != 2 || m["ok"] != false {
		t.Errorf("extra arg: code=%d m=%v", code, m)
	}
	code, _, m, _ = runCLI(t, "mknod-open")
	if code != 2 || m["action"] != "mknod-open" {
		t.Errorf("mknod missing minor: code=%d m=%v", code, m)
	}
	code, _, m, _ = runCLI(t, "mknod-open", "--minor", "64", "--major", "9999999")
	if code != 2 || m["action"] != "mknod-open" {
		t.Errorf("mknod bad major: code=%d m=%v", code, m)
	}
	code, _, m, _ = runCLI(t, "bind-mount-open", "--dir", "/tmp/x")
	if code != 2 || m["action"] != "bind-mount-open" {
		t.Errorf("bind-mount missing src: code=%d m=%v", code, m)
	}
	code, _, m, _ = runCLI(t, "sleep", "--ms", "-5")
	if code != 2 || m["action"] != "sleep" {
		t.Errorf("sleep negative: code=%d m=%v", code, m)
	}
	code, _, m, _ = runCLI(t, "probe", "--dir", "/tmp", "--flags", "invalid")
	if code != 2 || m["action"] != "probe" {
		t.Errorf("probe bad flags: code=%d m=%v", code, m)
	}
}

func TestDefaultDeviceName(t *testing.T) {
	a := defaultDeviceName()
	b := defaultDeviceName()
	if a == b {
		t.Errorf("defaultDeviceName returned duplicate %q", a)
	}
	if !strings.HasPrefix(a, "testctl-") {
		t.Errorf("defaultDeviceName = %q, want testctl- prefix", a)
	}
}

func TestCLIHelp(t *testing.T) {
	var outBuf, errBuf bytes.Buffer
	code := Run([]string{"--help"}, &outBuf, &errBuf)
	if code != 0 {
		t.Errorf("--help exit = %d, want 0", code)
	}
	if outBuf.Len() != 0 {
		t.Errorf("--help wrote to stdout: %q", outBuf.String())
	}
	if !strings.Contains(errBuf.String(), "create-uinput") {
		t.Errorf("--help output missing commands")
	}
}

func TestCLIInfo(t *testing.T) {
	code, _, m, _ := runCLI(t, "info")
	if code != 0 {
		t.Fatalf("info exit = %d m=%v", code, m)
	}
	if m["ok"] != true || m["action"] != "info" {
		t.Errorf("info header mismatch: %v", m)
	}
	if int(m["uid"].(float64)) != os.Getuid() || int(m["euid"].(float64)) != os.Geteuid() {
		t.Errorf("info uid/euid mismatch: %v", m)
	}
	if int(m["gid"].(float64)) != os.Getgid() || int(m["egid"].(float64)) != os.Getegid() {
		t.Errorf("info gid/egid mismatch: %v", m)
	}
	if _, ok := m["groups"].([]any); !ok {
		t.Errorf("info groups not an array: %T", m["groups"])
	}
	for _, k := range []string{"capEff", "selinux", "cgroup", "cgroupPath", "uidMap", "gidMap", "pid"} {
		if _, ok := m[k]; !ok {
			t.Errorf("info missing key %q: %v", k, m)
		}
	}
	if _, ok := m["cgroupEntries"].([]any); !ok {
		t.Errorf("info cgroupEntries not an array: %T", m["cgroupEntries"])
	}
}

func TestCLISleep(t *testing.T) {
	start := time.Now()
	code, _, m, _ := runCLI(t, "sleep", "--ms", "30")
	elapsed := time.Since(start)
	if code != 0 || m["ok"] != true || m["action"] != "sleep" || int(m["ms"].(float64)) != 30 {
		t.Errorf("sleep result: code=%d m=%v", code, m)
	}
	if elapsed < 20*time.Millisecond {
		t.Errorf("sleep returned too early: %v", elapsed)
	}
}

func TestCLIVersion(t *testing.T) {
	code, _, m, _ := runCLI(t, "version")
	if code != 0 || m["ok"] != true || m["name"] != "uinput-dra-testctl" || m["version"] == "" {
		t.Errorf("version result: code=%d m=%v", code, m)
	}
}

func TestCLIOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, m, _ := runCLI(t, "open", "--path", path, "--flags", "rw")
	if code != 0 || m["ok"] != true || m["opened"] != true || m["action"] != "open" || m["flags"] != "rw" {
		t.Errorf("open rw: code=%d m=%v", code, m)
	}
	if m["errno"].(float64) != 0 || m["errnoName"] != "" || m["error"] != "" {
		t.Errorf("open rw success fields: %v", m)
	}
	code, _, m, _ = runCLI(t, "open", "--path", path, "--mode", "ro", "--hold-ms", "5")
	if code != 0 || m["opened"] != true || m["flags"] != "ro" {
		t.Errorf("open ro: code=%d m=%v", code, m)
	}
	missing := filepath.Join(t.TempDir(), "missing")
	code, _, m, _ = runCLI(t, "open", "--path", missing)
	if code != 1 || m["ok"] != false || m["opened"] != false || m["errno"].(float64) != 2 || m["errnoName"] != "ENOENT" || m["error"] == "" {
		t.Errorf("open missing: code=%d m=%v", code, m)
	}
}

func TestCLIOpenEACCES(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root; DAC permission bits are bypassed")
	}
	path := filepath.Join(t.TempDir(), "denied")
	if err := os.WriteFile(path, nil, 0o000); err != nil {
		t.Fatal(err)
	}
	code, _, m, _ := runCLI(t, "open", "--path", path, "--flags", "rw")
	if code != 1 || m["ok"] != false || m["opened"] != false {
		t.Fatalf("open denied: code=%d m=%v", code, m)
	}
	if m["errno"].(float64) != 13 || m["errnoNum"].(float64) != 13 || m["errnoName"] != "EACCES" {
		t.Errorf("open denied errno fields: %v", m)
	}
}

func TestCLIProbe(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"event0", "mouse0", "mice", "other"} {
		if err := os.WriteFile(filepath.Join(dir, n), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	code, _, m, _ := runCLI(t, "probe", "--dir", dir)
	if code != 0 || m["ok"] != true || m["action"] != "probe" || m["dir"] != dir {
		t.Fatalf("probe default: code=%d m=%v", code, m)
	}
	results := m["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("probe default results = %v", results)
	}
	r0 := results[0].(map[string]any)
	if r0["name"] != "event0" || r0["opened"] != true || r0["errno"].(float64) != 0 {
		t.Errorf("probe event0 entry: %v", r0)
	}
	if r0["errnoName"] != "" {
		t.Errorf("probe event0 errnoName: %v", r0)
	}

	code, _, m, _ = runCLI(t, "probe", "--dir", dir, "--all", "--list-only")
	if code != 0 || m["ok"] != true || m["listOnly"] != true {
		t.Fatalf("probe list-only: code=%d m=%v", code, m)
	}
	results = m["results"].([]any)
	if len(results) != 3 {
		t.Fatalf("probe --all results: %v", results)
	}
	for _, raw := range results {
		e := raw.(map[string]any)
		if _, ok := e["opened"]; ok {
			t.Errorf("list-only entry has opened: %v", e)
		}
	}

	missing := filepath.Join(t.TempDir(), "missing")
	code, _, m, _ = runCLI(t, "probe", "--dir", missing)
	if code != 1 || m["ok"] != false || m["errnoName"] != "ENOENT" || m["error"] == "" {
		t.Errorf("probe missing: code=%d m=%v", code, m)
	}
}

func TestCLIMknodOpenFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "no-such-dir", "node")
	code, _, m, _ := runCLI(t, "mknod-open", "--major", "13", "--minor", "64", "--path", path)
	if code != 1 || m["ok"] != false || m["opened"] != false {
		t.Fatalf("mknod failure: code=%d m=%v", code, m)
	}
	if m["mknodOk"] != false || m["mknodErrnoName"] != "ENOENT" || m["mknodErrno"].(float64) != 2 {
		t.Errorf("mknod stage fields: %v", m)
	}
	if m["path"] != path || m["major"].(float64) != 13 || m["minor"].(float64) != 64 {
		t.Errorf("mknod identity fields: %v", m)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("mknod path unexpectedly exists")
	}
}

func TestCLIBindMountOpenFailure(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "missing-src")
	dir := filepath.Join(base, "mnt")
	code, _, m, _ := runCLI(t, "bind-mount-open", "--src", src, "--dir", dir)
	if code != 1 || m["ok"] != false || m["opened"] != false || m["mountOk"] != false {
		t.Fatalf("bind-mount failure: code=%d m=%v", code, m)
	}
	if m["mountErrnoName"] == "" || m["mountError"] == "" {
		t.Errorf("bind-mount error fields: %v", m)
	}
	if m["cleaned"] != true {
		t.Errorf("bind-mount cleaned flag: %v", m)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("bind-mount dir left behind")
	}
}

func TestCLIWriteKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.bin")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, m, _ := runCLI(t, "write-keys", "--path", path, "--count", "2", "--key", "KEY_A", "--interval-ms", "0")
	if code != 0 || m["ok"] != true || m["action"] != "write-keys" {
		t.Fatalf("write-keys: code=%d m=%v", code, m)
	}
	if int(m["events"].(float64)) != 8 || int(m["key"].(float64)) != 30 || m["keyName"] != "KEY_A" {
		t.Errorf("write-keys fields: %v", m)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() != 8*24 {
		t.Errorf("written size = %d, want 192", st.Size())
	}

	code, _, m, _ = runCLI(t, "write-events", "--path", path, "--kind", "mouse", "--count", "1", "--interval-ms", "0")
	if code != 0 || m["ok"] != true || m["action"] != "write-events" || int(m["events"].(float64)) != 7 {
		t.Errorf("write-events mouse: code=%d m=%v", code, m)
	}

	code, _, m, _ = runCLI(t, "write-keys", "--path", path, "--key", "NOT_A_KEY")
	if code != 2 || m["ok"] != false {
		t.Errorf("write-keys bad key: code=%d m=%v", code, m)
	}
	code, _, m, _ = runCLI(t, "write-events", "--path", path, "--kind", "gamepad")
	if code != 2 || m["ok"] != false {
		t.Errorf("write-events bad kind: code=%d m=%v", code, m)
	}
	code, _, m, _ = runCLI(t, "write-keys")
	if code != 2 || m["ok"] != false {
		t.Errorf("write-keys missing path: code=%d m=%v", code, m)
	}
	missing := filepath.Join(t.TempDir(), "missing")
	code, _, m, _ = runCLI(t, "write-keys", "--path", missing, "--interval-ms", "0")
	if code != 1 || m["ok"] != false || m["errnoName"] != "ENOENT" {
		t.Errorf("write-keys missing file: code=%d m=%v", code, m)
	}
}

func TestCLICreateValidationOnly(t *testing.T) {
	// Only validation errors are exercised here; real device creation is
	// intentionally left to container/VM tests so unit tests never touch
	// /dev/uinput or /dev/uhid.
	cases := [][]string{
		{"create-uinput", "--kind", "bogus"},
		{"create-uinput", "--name", strings.Repeat("a", 80)},
		{"create-uinput", "--vendor", "0x10000"},
		{"create-uinput", "--product", "70000"},
		{"create-uinput", "--version", "70000"},
		{"create-uinput", "--hold-ms", "-2"},
		{"create-uinput", "--discover-timeout-ms", "0"},
		{"create-uhid", "--kind", "bogus"},
		{"create-uhid", "--name", strings.Repeat("a", 128)},
		{"create-uhid", "--set-uniq", strings.Repeat("u", 64)},
		{"create-uhid", "--set-phys", strings.Repeat("p", 64)},
		{"create-uhid", "--vendor", "0x100000000"},
		{"create-uhid", "--hold-ms", "-2"},
	}
	for _, args := range cases {
		code, _, m, _ := runCLI(t, args...)
		if code != 2 {
			t.Errorf("%v: exit = %d, want 2 (m=%v)", args, code, m)
		}
		if m == nil || m["ok"] != false || m["error"] == "" {
			t.Errorf("%v: missing error JSON: %v", args, m)
		}
	}
}

func TestCLIOutputStability(t *testing.T) {
	// Diagnostics must never be written to stdout; every non-help command
	// emits exactly one JSON line (verified by runCLI) terminated by '\n'.
	var outBuf, errBuf bytes.Buffer
	Run([]string{"info"}, &outBuf, &errBuf)
	out := outBuf.String()
	if !strings.HasSuffix(out, "\n") {
		t.Errorf("stdout missing trailing newline: %q", out)
	}
	if strings.Count(out, "\n") != 1 {
		t.Errorf("stdout has %d lines, want 1: %q", strings.Count(out, "\n"), out)
	}
}
