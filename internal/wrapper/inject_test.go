package wrapper

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeTestFile(t *testing.T, dir, name, content string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatalf("chmod %s: %v", p, err)
	}
	return p
}

func readFileString(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func decodeDeviceRaws(t *testing.T, path string) []json.RawMessage {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var top struct {
		Linux struct {
			Resources struct {
				Devices []json.RawMessage `json:"devices"`
			} `json:"resources"`
		} `json:"linux"`
	}
	if err := json.Unmarshal(data, &top); err != nil {
		t.Fatalf("unmarshal %s: %v\n%s", path, err, data)
	}
	return top.Linux.Resources.Devices
}

func deviceRuleStrings(t *testing.T, raws []json.RawMessage) []string {
	t.Helper()
	out := make([]string, len(raws))
	for i, raw := range raws {
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatalf("rule %d is invalid JSON: %v", i, err)
		}
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("rule %d re-marshal: %v", i, err)
		}
		out[i] = string(b)
	}
	return out
}

func markerConfig(extraLinux string, env []string, extraTop string) string {
	envJSON, _ := json.Marshal(env)
	linux := ""
	if extraLinux != "" {
		linux = `,"linux":` + extraLinux
	}
	topExtra := ""
	if extraTop != "" {
		topExtra = "," + extraTop
	}
	return `{"ociVersion":"1.2.0","process":{"args":["sh"],"env":` + string(envJSON) + `}` + linux + topExtra + `}`
}

func TestMarkerAbsentLeavesFileUntouched(t *testing.T) {
	dir := t.TempDir()
	// Deliberately non-canonical formatting and unknown fields; must remain
	// byte-for-byte identical when the marker is absent.
	content := `{
  "ociVersion": "1.2.0",
  "process": {
    "args": ["sh"],
    "env": ["PATH=/usr/bin", "UINPUT_DRA_INPUT=0", "FOO=bar"]
  },
  "linux": { "resources": { "devices": [] } },
  "x-unknown": 1.230000000000000000000000000001
}
`
	path := writeTestFile(t, dir, "config.json", content, 0o644)
	res, err := ProcessConfigFile(path)
	if err != nil {
		t.Fatalf("ProcessConfigFile: %v", err)
	}
	if res.Marker || res.Changed {
		t.Fatalf("unexpected result: %+v", res)
	}
	if got := readFileString(t, path); got != content {
		t.Fatalf("file was modified:\ngot:  %q\nwant: %q", got, content)
	}
}

func TestMarkerExactMatch(t *testing.T) {
	nonMarkers := [][]string{
		{"UINPUT_DRA_INPUT=0"},
		{"UINPUT_DRA_INPUT=10"},
		{"UINPUT_DRA_INPUT=1 "},
		{" UINPUT_DRA_INPUT=1"},
		{"UINPUT_DRA_INPUT=1=2"},
		{"XUINPUT_DRA_INPUT=1"},
		{"uinput_dra_input=1"},
		{"UINPUT_DRA_INPUT"},
		{},
	}
	for _, env := range nonMarkers {
		dir := t.TempDir()
		content := markerConfig("", env, "")
		path := writeTestFile(t, dir, "config.json", content, 0o644)
		res, err := ProcessConfigFile(path)
		if err != nil {
			t.Fatalf("env %v: %v", env, err)
		}
		if res.Marker || res.Changed {
			t.Fatalf("env %v: unexpected result %+v", env, res)
		}
		if got := readFileString(t, path); got != content {
			t.Fatalf("env %v: file modified", env)
		}
	}

	for _, env := range [][]string{
		{"UINPUT_DRA_INPUT=1"},
		{"PATH=/bin", "UINPUT_DRA_INPUT=1", "OTHER=1"},
	} {
		dir := t.TempDir()
		content := markerConfig("", env, "")
		path := writeTestFile(t, dir, "config.json", content, 0o644)
		res, err := ProcessConfigFile(path)
		if err != nil {
			t.Fatalf("env %v: %v", env, err)
		}
		if !res.Marker || !res.Changed || !res.SynthesizedDefaults {
			t.Fatalf("env %v: unexpected result %+v", env, res)
		}
	}
}

func TestMissingEnvOrProcessNoMarker(t *testing.T) {
	cases := []string{
		`{"ociVersion":"1.2.0"}`,
		`{"process":null}`,
		`{"process":{}}`,
		`{"process":{"env":null}}`,
	}
	for _, content := range cases {
		dir := t.TempDir()
		path := writeTestFile(t, dir, "config.json", content, 0o644)
		res, err := ProcessConfigFile(path)
		if err != nil {
			t.Fatalf("%s: %v", content, err)
		}
		if res.Marker || res.Changed {
			t.Fatalf("%s: unexpected result %+v", content, res)
		}
		if got := readFileString(t, path); got != content {
			t.Fatalf("%s: modified to %s", content, got)
		}
	}
}

func TestInjectAppendsRulesAndPreservesEverythingElse(t *testing.T) {
	dir := t.TempDir()
	content := `{
  "ociVersion": "1.2.0",
  "process": {
    "args": ["sh", "-c", "echo <hi> && exit 0"],
    "env": ["PATH=/usr/bin", "UINPUT_DRA_INPUT=1", "A=<b>&c"],
    "cwd": "/work",
    "unknownProcess": {"keep": [1, 2, 3], "big": 9007199254740993},
    "rlimits": [{"type": "RLIMIT_NOFILE", "hard": 18446744073709551615, "soft": 1024}]
  },
  "root": {"path": "rootfs", "readonly": true},
  "linux": {
    "unknownLinux": {"x": "y<z>"},
    "resources": {
      "memory": {"limit": 18446744073709551615, "swap": 9007199254740993},
      "cpu": {"shares": 1024, "period": 100000},
      "unknownResource": {"precise": 0.1000000000000000055511151231257827021181583404541015625, "big": 123456789012345678901234567890},
      "devices": [
        {"allow": false, "access": "rwm"},
        {"allow": true, "type": "c", "major": 1, "minor": 3, "access": "rwm"},
        {"allow": true, "type": "c", "major": 10, "minor": 200, "access": "rwm", "x-comment": "tun", "x-extra": {"n": 7}}
      ]
    }
  },
  "mounts": [{"destination": "/proc", "type": "proc", "source": "proc"}],
  "x-top-level": {"keep": true, "value": 0.30000000000000000000000000000000000000000001}
}
`
	path := writeTestFile(t, dir, "config.json", content, 0o640)
	res, err := ProcessConfigFile(path)
	if err != nil {
		t.Fatalf("ProcessConfigFile: %v", err)
	}
	if !res.Marker || !res.Changed || res.AddedRules != 3 || res.SynthesizedDefaults {
		t.Fatalf("unexpected result: %+v", res)
	}

	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if st.Mode().Perm() != 0o640 {
		t.Fatalf("mode = %o, want 640", st.Mode().Perm())
	}

	out := readFileString(t, path)
	// Exact numeric values and HTML-sensitive strings must survive unchanged.
	for _, want := range []string{
		"18446744073709551615",
		"9007199254740993",
		"0.1000000000000000055511151231257827021181583404541015625",
		"123456789012345678901234567890",
		"0.30000000000000000000000000000000000000000001",
		"echo <hi> && exit 0",
		"A=<b>&c",
		"y<z>",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lost exact value %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, `\u003c`) || strings.Contains(out, `\u0026`) {
		t.Errorf("output was HTML-escaped:\n%s", out)
	}

	// Verify full semantic preservation of unrelated fields.
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &top); err != nil {
		t.Fatalf("unmarshal output: %v", err)
	}
	if string(top["ociVersion"]) != `"1.2.0"` {
		t.Errorf("ociVersion changed: %s", top["ociVersion"])
	}
	var proc struct {
		Args           []string `json:"args"`
		Env            []string `json:"env"`
		Cwd            string   `json:"cwd"`
		UnknownProcess struct {
			Keep []int `json:"keep"`
			Big  int64 `json:"big"`
		} `json:"unknownProcess"`
		Rlimits []struct {
			Type string `json:"type"`
			Hard uint64 `json:"hard"`
			Soft uint64 `json:"soft"`
		} `json:"rlimits"`
	}
	if err := json.Unmarshal(top["process"], &proc); err != nil {
		t.Fatalf("process: %v", err)
	}
	if !reflect.DeepEqual(proc.Args, []string{"sh", "-c", "echo <hi> && exit 0"}) {
		t.Errorf("args changed: %v", proc.Args)
	}
	if !reflect.DeepEqual(proc.Env, []string{"PATH=/usr/bin", "UINPUT_DRA_INPUT=1", "A=<b>&c"}) {
		t.Errorf("env changed: %v", proc.Env)
	}
	if proc.Cwd != "/work" || proc.UnknownProcess.Big != 9007199254740993 {
		t.Errorf("process fields changed: %+v", proc)
	}
	if len(proc.Rlimits) != 1 || proc.Rlimits[0].Hard != 18446744073709551615 {
		t.Errorf("rlimits changed: %+v", proc.Rlimits)
	}
	var root struct {
		Path     string `json:"path"`
		Readonly bool   `json:"readonly"`
	}
	if err := json.Unmarshal(top["root"], &root); err != nil || root.Path != "rootfs" || !root.Readonly {
		t.Errorf("root changed: %+v err=%v", root, err)
	}
	var mounts []map[string]any
	if err := json.Unmarshal(top["mounts"], &mounts); err != nil || len(mounts) != 1 {
		t.Errorf("mounts changed: %v err=%v", mounts, err)
	}
	var xTop struct {
		Keep  bool        `json:"keep"`
		Value json.Number `json:"value"`
	}
	if err := json.Unmarshal(top["x-top-level"], &xTop); err != nil || !xTop.Keep || xTop.Value.String() != "0.30000000000000000000000000000000000000000001" {
		t.Errorf("x-top-level changed: %+v err=%v", xTop, err)
	}

	var linux struct {
		UnknownLinux struct {
			X string `json:"x"`
		} `json:"unknownLinux"`
		Resources struct {
			Memory struct {
				Limit uint64 `json:"limit"`
				Swap  int64  `json:"swap"`
			} `json:"memory"`
			CPU struct {
				Shares int64 `json:"shares"`
				Period int64 `json:"period"`
			} `json:"cpu"`
			UnknownResource struct {
				Precise json.RawMessage `json:"precise"`
				Big     json.RawMessage `json:"big"`
			} `json:"unknownResource"`
			Devices []json.RawMessage `json:"devices"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(top["linux"], &linux); err != nil {
		t.Fatalf("linux: %v", err)
	}
	if linux.UnknownLinux.X != "y<z>" {
		t.Errorf("unknownLinux changed: %+v", linux.UnknownLinux)
	}
	if linux.Resources.Memory.Limit != 18446744073709551615 || linux.Resources.Memory.Swap != 9007199254740993 {
		t.Errorf("memory changed: %+v", linux.Resources.Memory)
	}
	if linux.Resources.CPU.Shares != 1024 || linux.Resources.CPU.Period != 100000 {
		t.Errorf("cpu changed: %+v", linux.Resources.CPU)
	}
	if string(linux.Resources.UnknownResource.Precise) != `0.1000000000000000055511151231257827021181583404541015625` {
		t.Errorf("precise changed: %s", linux.Resources.UnknownResource.Precise)
	}
	if string(linux.Resources.UnknownResource.Big) != `123456789012345678901234567890` {
		t.Errorf("big changed: %s", linux.Resources.UnknownResource.Big)
	}

	// Existing device rules must be preserved in order with unknown fields,
	// followed by our three rules.
	wantDeviceRules := []string{
		`{"access":"rwm","allow":false}`,
		`{"access":"rwm","allow":true,"major":1,"minor":3,"type":"c"}`,
		`{"access":"rwm","allow":true,"major":10,"minor":200,"type":"c","x-comment":"tun","x-extra":{"n":7}}`,
		`{"access":"rwm","allow":true,"major":13,"type":"c"}`,
		`{"access":"rwm","allow":true,"major":10,"minor":223,"type":"c"}`,
		`{"access":"rwm","allow":true,"major":10,"minor":239,"type":"c"}`,
	}
	gotRules := deviceRuleStrings(t, linux.Resources.Devices)
	if !reflect.DeepEqual(gotRules, wantDeviceRules) {
		t.Fatalf("device rules mismatch:\ngot:  %v\nwant: %v", gotRules, wantDeviceRules)
	}

	// Appended entries should be the exact compact raw rule literals.
	raws := decodeDeviceRaws(t, path)
	tail := raws[len(raws)-3:]
	wantRaw := []string{
		`{"allow":true,"type":"c","major":13,"access":"rwm"}`,
		`{"allow":true,"type":"c","major":10,"minor":223,"access":"rwm"}`,
		`{"allow":true,"type":"c","major":10,"minor":239,"access":"rwm"}`,
	}
	for i := range wantRaw {
		if strings.TrimSpace(string(tail[i])) != wantRaw[i] {
			t.Errorf("raw appended rule %d = %s, want %s", i, tail[i], wantRaw[i])
		}
	}
}

func TestIdempotentSecondRun(t *testing.T) {
	dir := t.TempDir()
	path := writeTestFile(t, dir, "config.json", markerConfig("", []string{"UINPUT_DRA_INPUT=1"}, ""), 0o644)
	res1, err := ProcessConfigFile(path)
	if err != nil || !res1.Changed {
		t.Fatalf("first: res=%+v err=%v", res1, err)
	}
	first := readFileString(t, path)
	res2, err := ProcessConfigFile(path)
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if !res2.Marker || res2.Changed || res2.AddedRules != 0 || res2.SynthesizedDefaults {
		t.Fatalf("second run should be a no-op: %+v", res2)
	}
	if second := readFileString(t, path); second != first {
		t.Fatalf("second run changed file")
	}
}

func TestDedupPartialAndIdempotent(t *testing.T) {
	dir := t.TempDir()
	linux := `{"resources":{"devices":[
		{"allow":false,"access":"rwm"},
		{"allow":true,"type":"c","major":13,"access":"rwm"},
		{"allow":true,"type":"c","major":10,"minor":223,"access":"mwr"}
	]}}`
	path := writeTestFile(t, dir, "config.json", markerConfig(linux, []string{"UINPUT_DRA_INPUT=1"}, ""), 0o644)
	res, err := ProcessConfigFile(path)
	if err != nil {
		t.Fatalf("ProcessConfigFile: %v", err)
	}
	if !res.Marker || !res.Changed || res.AddedRules != 1 || res.SynthesizedDefaults {
		t.Fatalf("unexpected result: %+v", res)
	}
	raws := decodeDeviceRaws(t, path)
	if len(raws) != 4 {
		t.Fatalf("got %d device rules, want 4: %v", len(raws), deviceRuleStrings(t, raws))
	}
	if got := strings.TrimSpace(string(raws[3])); got != `{"allow":true,"type":"c","major":10,"minor":239,"access":"rwm"}` {
		t.Fatalf("appended rule = %s", got)
	}
	// Re-run must be a no-op.
	before := readFileString(t, path)
	res2, err := ProcessConfigFile(path)
	if err != nil || res2.Changed || !res2.Marker {
		t.Fatalf("second run: res=%+v err=%v", res2, err)
	}
	if readFileString(t, path) != before {
		t.Fatalf("second run rewrote file")
	}
}

func TestDedupNullMinorAndNonEquivalentRules(t *testing.T) {
	dir := t.TempDir()
	// Only the null-minor 13:*/rwm allow rule is equivalent. Everything else
	// must not suppress our injected rules.
	linux := `{"resources":{"devices":[
		{"allow":false,"access":"rwm"},
		{"allow":true,"type":"c","major":13,"minor":null,"access":"rwm"},
		{"allow":true,"type":"c","major":13,"minor":0,"access":"rwm"},
		{"allow":false,"type":"c","major":13,"access":"rwm"},
		{"allow":true,"type":"b","major":10,"minor":223,"access":"rwm"},
		{"allow":true,"type":"c","major":10,"minor":223,"access":"rw"},
		{"allow":true,"type":"c","major":10,"minor":239,"access":"rm"},
		{"allow":true,"type":"c","major":10,"minor":239,"access":"wm"},
		{"allow":true,"type":"c","major":10,"minor":223,"minor2":1,"access":"rwm","extra":true},
		{"allow":true,"type":"c","major":10,"minor":null,"access":"rwm"},
		{"allow":true,"major":13,"access":"rwm"},
		{"allow":true,"type":"c","major":10,"minor":238,"access":"rwm"},
		{"allow":true,"type":"c","major":13,"minor":64,"access":"rwm"}
	]}}`
	path := writeTestFile(t, dir, "config.json", markerConfig(linux, []string{"UINPUT_DRA_INPUT=1"}, ""), 0o644)
	res, err := ProcessConfigFile(path)
	if err != nil {
		t.Fatalf("ProcessConfigFile: %v", err)
	}
	if res.AddedRules != 1 {
		// 13:* is satisfied by the minor:null entry and 10:223 is satisfied
		// by the entry carrying extra unknown fields; only 10:239 is missing.
		t.Fatalf("AddedRules = %d, want 1 (only 10:239 missing)", res.AddedRules)
	}
	raws := decodeDeviceRaws(t, path)
	if len(raws) != 14 {
		t.Fatalf("got %d rules, want 14", len(raws))
	}
	if got := strings.TrimSpace(string(raws[len(raws)-1])); got != `{"allow":true,"type":"c","major":10,"minor":239,"access":"rwm"}` {
		t.Errorf("last rule = %s, want 10:239 rwm", got)
	}
}

func TestDedupAllowAllNotConsideredEquivalent(t *testing.T) {
	// Per contract dedup criteria, only explicit type "c" rules with matching
	// major/minor count; a wildcard allow does not suppress injection.
	dir := t.TempDir()
	linux := `{"resources":{"devices":[{"allow":true,"access":"rwm"},{"allow":true,"type":"a","access":"rwm"}]}}`
	path := writeTestFile(t, dir, "config.json", markerConfig(linux, []string{"UINPUT_DRA_INPUT=1"}, ""), 0o644)
	res, err := ProcessConfigFile(path)
	if err != nil {
		t.Fatalf("ProcessConfigFile: %v", err)
	}
	if res.AddedRules != 3 {
		t.Fatalf("AddedRules = %d, want 3", res.AddedRules)
	}
}

func TestMissingLinuxResourcesSynthesizesDefaults(t *testing.T) {
	dir := t.TempDir()
	content := `{"ociVersion":"1.2.0","process":{"args":["sh"],"env":["UINPUT_DRA_INPUT=1"]},"root":{"path":"rootfs"},"x-other":{"a":1}}`
	path := writeTestFile(t, dir, "config.json", content, 0o644)
	res, err := ProcessConfigFile(path)
	if err != nil {
		t.Fatalf("ProcessConfigFile: %v", err)
	}
	if !res.Marker || !res.Changed || !res.SynthesizedDefaults || res.AddedRules != 0 {
		t.Fatalf("unexpected result: %+v", res)
	}

	want := []string{
		`{"access":"rwm","allow":false}`,
		`{"access":"rwm","allow":true,"major":1,"minor":3,"type":"c"}`,
		`{"access":"rwm","allow":true,"major":1,"minor":8,"type":"c"}`,
		`{"access":"rwm","allow":true,"major":1,"minor":7,"type":"c"}`,
		`{"access":"rwm","allow":true,"major":5,"minor":0,"type":"c"}`,
		`{"access":"rwm","allow":true,"major":1,"minor":5,"type":"c"}`,
		`{"access":"rwm","allow":true,"major":1,"minor":9,"type":"c"}`,
		`{"access":"rwm","allow":true,"major":5,"minor":1,"type":"c"}`,
		`{"access":"rwm","allow":true,"major":136,"type":"c"}`,
		`{"access":"rwm","allow":true,"major":5,"minor":2,"type":"c"}`,
		`{"access":"rwm","allow":true,"major":13,"type":"c"}`,
		`{"access":"rwm","allow":true,"major":10,"minor":223,"type":"c"}`,
		`{"access":"rwm","allow":true,"major":10,"minor":239,"type":"c"}`,
	}
	got := deviceRuleStrings(t, decodeDeviceRaws(t, path))
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("synthesized devices mismatch:\ngot:  %v\nwant: %v", got, want)
	}
	// Unrelated top-level fields preserved.
	data := readFileString(t, path)
	if !strings.Contains(data, `"root":{"path":"rootfs"}`) || !strings.Contains(data, `"x-other":{"a":1}`) {
		t.Fatalf("unrelated fields lost: %s", data)
	}
	// Re-run must be a no-op (all rules are now present; devices exists so
	// no synthesis occurs).
	res2, err := ProcessConfigFile(path)
	if err != nil || res2.Changed || res2.SynthesizedDefaults || !res2.Marker {
		t.Fatalf("rerun: res=%+v err=%v", res2, err)
	}
}

func TestNullLinuxResourcesDevices(t *testing.T) {
	cases := []struct {
		name  string
		linux string
		check func(t *testing.T, path string)
	}{
		{
			name:  "linux null",
			linux: `null`,
			check: func(t *testing.T, path string) {
				if got := len(decodeDeviceRaws(t, path)); got != 13 {
					t.Fatalf("rules = %d, want 13", got)
				}
			},
		},
		{
			name:  "resources null",
			linux: `{"resources":null}`,
			check: func(t *testing.T, path string) {
				if got := len(decodeDeviceRaws(t, path)); got != 13 {
					t.Fatalf("rules = %d, want 13", got)
				}
			},
		},
		{
			name:  "devices null preserves resources fields",
			linux: `{"resources":{"devices":null,"memory":{"limit":123},"pids":{"limit":42},"x-y":true}}`,
			check: func(t *testing.T, path string) {
				if got := len(decodeDeviceRaws(t, path)); got != 13 {
					t.Fatalf("rules = %d, want 13", got)
				}
				data := readFileString(t, path)
				for _, want := range []string{`"memory":{"limit":123}`, `"pids":{"limit":42}`, `"x-y":true`} {
					if !strings.Contains(data, want) {
						t.Errorf("lost %s in %s", want, data)
					}
				}
			},
		},
		{
			name:  "devices empty array appends only our rules",
			linux: `{"resources":{"devices":[]}}`,
			check: func(t *testing.T, path string) {
				raws := decodeDeviceRaws(t, path)
				if len(raws) != 3 {
					t.Fatalf("rules = %d, want 3", len(raws))
				}
				got := deviceRuleStrings(t, raws)
				want := []string{
					`{"access":"rwm","allow":true,"major":13,"type":"c"}`,
					`{"access":"rwm","allow":true,"major":10,"minor":223,"type":"c"}`,
					`{"access":"rwm","allow":true,"major":10,"minor":239,"type":"c"}`,
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("rules = %v, want %v", got, want)
				}
			},
		},
		{
			name:  "linux empty object",
			linux: `{}`,
			check: func(t *testing.T, path string) {
				if got := len(decodeDeviceRaws(t, path)); got != 13 {
					t.Fatalf("rules = %d, want 13", got)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			content := markerConfig(tc.linux, []string{"UINPUT_DRA_INPUT=1"}, "")
			path := writeTestFile(t, dir, "config.json", content, 0o644)
			res, err := ProcessConfigFile(path)
			if err != nil {
				t.Fatalf("ProcessConfigFile: %v", err)
			}
			if !res.Changed || !res.Marker {
				t.Fatalf("unexpected result: %+v", res)
			}
			tc.check(t, path)
		})
	}
}

func TestMalformedConfigsFailClosed(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"invalid json", `{"process":`},
		{"empty file", ``},
		{"top-level array", `[]`},
		{"top-level null", `null`},
		{"top-level string", `"x"`},
		{"top-level number", `5`},
		{"trailing garbage", `{"process":{"env":["UINPUT_DRA_INPUT=1"]}} trailing`},
		{"process not object", `{"process":"bad","linux":{}}`},
		{"process array", `{"process":[]}`},
		{"env not array", `{"process":{"env":"UINPUT_DRA_INPUT=1"}}`},
		{"env object", `{"process":{"env":{}}}`},
		{"env non-string element", `{"process":{"env":["UINPUT_DRA_INPUT=1",5]}}`},
		{"linux not object", markerConfig(`"bad"`, []string{"UINPUT_DRA_INPUT=1"}, "")},
		{"linux array", markerConfig(`[]`, []string{"UINPUT_DRA_INPUT=1"}, "")},
		{"linux number", markerConfig(`5`, []string{"UINPUT_DRA_INPUT=1"}, "")},
		{"resources not object", markerConfig(`{"resources":"bad"}`, []string{"UINPUT_DRA_INPUT=1"}, "")},
		{"resources array", markerConfig(`{"resources":[]}`, []string{"UINPUT_DRA_INPUT=1"}, "")},
		{"devices not array", markerConfig(`{"resources":{"devices":{}}}`, []string{"UINPUT_DRA_INPUT=1"}, "")},
		{"devices string", markerConfig(`{"resources":{"devices":"bad"}}`, []string{"UINPUT_DRA_INPUT=1"}, "")},
		{"devices number", markerConfig(`{"resources":{"devices":5}}`, []string{"UINPUT_DRA_INPUT=1"}, "")},
		{"device entry null", markerConfig(`{"resources":{"devices":[null]}}`, []string{"UINPUT_DRA_INPUT=1"}, "")},
		{"device entry array", markerConfig(`{"resources":{"devices":[[]]}}`, []string{"UINPUT_DRA_INPUT=1"}, "")},
		{"device entry string", markerConfig(`{"resources":{"devices":["x"]}}`, []string{"UINPUT_DRA_INPUT=1"}, "")},
		{"device allow wrong type", markerConfig(`{"resources":{"devices":[{"allow":"yes","access":"rwm"}]}}`, []string{"UINPUT_DRA_INPUT=1"}, "")},
		{"device major float", markerConfig(`{"resources":{"devices":[{"allow":true,"type":"c","major":13.5,"access":"rwm"}]}}`, []string{"UINPUT_DRA_INPUT=1"}, "")},
		{"device minor string", markerConfig(`{"resources":{"devices":[{"allow":true,"type":"c","major":13,"minor":"3","access":"rwm"}]}}`, []string{"UINPUT_DRA_INPUT=1"}, "")},
		{"device access number", markerConfig(`{"resources":{"devices":[{"allow":true,"type":"c","major":13,"access":1}]}}`, []string{"UINPUT_DRA_INPUT=1"}, "")},
		// Malformed JSON cannot be checked for the marker; fail-closed even
		// without the marker.
		{"malformed no marker", `{"ociVersion":`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := writeTestFile(t, dir, "config.json", tc.content, 0o644)
			res, err := ProcessConfigFile(path)
			if err == nil {
				t.Fatalf("expected error, got result %+v", res)
			}
			if got := readFileString(t, path); got != tc.content {
				t.Fatalf("file changed on error:\ngot:  %q\nwant: %q", got, tc.content)
			}
			entries, derr := os.ReadDir(dir)
			if derr != nil {
				t.Fatalf("readdir: %v", derr)
			}
			if len(entries) != 1 || entries[0].Name() != "config.json" {
				t.Fatalf("unexpected files left: %v", entries)
			}
		})
	}
}

func TestMissingConfigFileFails(t *testing.T) {
	dir := t.TempDir()
	_, err := ProcessConfigFile(filepath.Join(dir, "config.json"))
	if err == nil {
		t.Fatal("expected error for missing config.json")
	}
}

func TestConfigPathIsDirectoryFails(t *testing.T) {
	dir := t.TempDir()
	if _, err := ProcessConfigFile(dir); err == nil {
		t.Fatal("expected error when config path is a directory")
	}
}

func TestWriteFailurePreservesOriginalAndLeavesNoTemp(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permission test is not effective as root")
	}
	dir := t.TempDir()
	content := markerConfig("", []string{"UINPUT_DRA_INPUT=1"}, "")
	path := writeTestFile(t, dir, "config.json", content, 0o644)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatalf("chmod dir: %v", err)
	}
	defer func() { _ = os.Chmod(dir, 0o755) }()

	_, err := ProcessConfigFile(path)
	if err == nil {
		t.Fatal("expected write failure in read-only directory")
	}
	if got := readFileString(t, path); got != content {
		t.Fatalf("original file changed on write failure")
	}
	entries, derr := os.ReadDir(dir)
	if derr != nil {
		t.Fatalf("readdir: %v", derr)
	}
	if len(entries) != 1 || entries[0].Name() != "config.json" {
		t.Fatalf("temp file left behind: %v", entries)
	}
}

func TestSynthesizedDefaultsMatchContainerdList(t *testing.T) {
	raws := synthesizedDeviceRules()
	if len(raws) != 1+9+3 {
		t.Fatalf("synthesized count = %d, want 13", len(raws))
	}
	if strings.TrimSpace(string(raws[0])) != baseDenyAllRule {
		t.Fatalf("first rule = %s, want deny-all", raws[0])
	}
	// Verify 136:* has no minor field and the list has no 4:0 tty0 (matching
	// containerd v2.3.8 WithDefaultUnixDevices).
	joined := strings.Join(deviceRuleStrings(t, raws), "\n")
	if strings.Contains(joined, `"major":4`) {
		t.Errorf("unexpected tty0 rule in synthesized defaults")
	}
	if !strings.Contains(joined, `{"access":"rwm","allow":true,"major":136,"type":"c"}`) {
		t.Errorf("missing 136:* rule in %s", joined)
	}
}

func TestExistingRuleAccessOrderInsensitive(t *testing.T) {
	r := deviceRule{Allow: true, Type: "c", Major: int64Ptr(13), Access: "wmr"}
	if !ruleSatisfied(r, injectedRules[0].rule) {
		t.Fatal("expected access wmr to cover rwm")
	}
	r.Access = "rw"
	if ruleSatisfied(r, injectedRules[0].rule) {
		t.Fatal("access rw must not cover rwm")
	}
	r.Access = "rwma"
	if !ruleSatisfied(r, injectedRules[0].rule) {
		t.Fatal("extra access chars should still cover rwm")
	}
}

func TestConfigFileModeAndNoTempOnSuccess(t *testing.T) {
	for _, mode := range []os.FileMode{0o600, 0o640, 0o644, 0o664} {
		dir := t.TempDir()
		path := writeTestFile(t, dir, "config.json", markerConfig("", []string{"UINPUT_DRA_INPUT=1"}, ""), mode)
		if _, err := ProcessConfigFile(path); err != nil {
			t.Fatalf("mode %o: %v", mode, err)
		}
		st, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		if st.Mode().Perm() != mode {
			t.Errorf("mode %o preserved as %o", mode, st.Mode().Perm())
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("readdir: %v", err)
		}
		if len(entries) != 1 || entries[0].Name() != "config.json" {
			t.Errorf("mode %o left files: %v", mode, entries)
		}
	}
}

func TestExistingDeviceRuleUnknownFieldsPreservedBytes(t *testing.T) {
	dir := t.TempDir()
	rawEntry := `{"allow":true,"type":"c","major":3,"minor":9,"access":"rwm","x-unknown":"<keep>&\"this\"","x-num":123456789012345678901}`
	linux := `{"resources":{"devices":[` + rawEntry + `]}}`
	path := writeTestFile(t, dir, "config.json", markerConfig(linux, []string{"UINPUT_DRA_INPUT=1"}, ""), 0o644)
	if _, err := ProcessConfigFile(path); err != nil {
		t.Fatalf("ProcessConfigFile: %v", err)
	}
	raws := decodeDeviceRaws(t, path)
	if len(raws) != 4 {
		t.Fatalf("rules = %d, want 4", len(raws))
	}
	got := strings.TrimSpace(string(raws[0]))
	want := `{"allow":true,"type":"c","major":3,"minor":9,"access":"rwm","x-unknown":"<keep>&\"this\"","x-num":123456789012345678901}`
	if got != want {
		t.Fatalf("existing rule changed:\ngot:  %s\nwant: %s", got, want)
	}
}
