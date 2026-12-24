package cdi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestBuildSpecJSONFields(t *testing.T) {
	data, err := Marshal(1127)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got := root["cdiVersion"]; got != "1.1.0" {
		t.Errorf("cdiVersion = %v, want 1.1.0", got)
	}
	if got := root["kind"]; got != "uinput-dra/input" {
		t.Errorf("kind = %v, want uinput-dra/input", got)
	}
	if edits, ok := root["containerEdits"]; ok {
		m, isMap := edits.(map[string]any)
		if !isMap || len(m) != 0 {
			t.Errorf("unexpected top-level containerEdits: %v", edits)
		}
	}
	devices, ok := root["devices"].([]any)
	if !ok || len(devices) != 1 {
		t.Fatalf("devices = %#v, want one device", root["devices"])
	}
	dev := devices[0].(map[string]any)
	if got := dev["name"]; got != "input" {
		t.Errorf("device name = %v, want input", got)
	}
	edits := dev["containerEdits"].(map[string]any)
	env, ok := edits["env"].([]any)
	if !ok || len(env) != 1 || env[0] != "UINPUT_DRA_INPUT=1" {
		t.Errorf("env = %#v, want [UINPUT_DRA_INPUT=1]", edits["env"])
	}
	gids, ok := edits["additionalGids"].([]any)
	if !ok || len(gids) != 1 || gids[0].(float64) != 1127 {
		t.Errorf("additionalGids = %#v, want [1127]", edits["additionalGids"])
	}

	nodes, ok := edits["deviceNodes"].([]any)
	if !ok || len(nodes) != 2 {
		t.Fatalf("deviceNodes = %#v, want 2", edits["deviceNodes"])
	}
	// Check device nodes by path, including raw JSON numeric fileMode == 432.
	byPath := map[string]map[string]any{}
	for _, n := range nodes {
		m := n.(map[string]any)
		byPath[m["path"].(string)] = m
	}
	for _, want := range []struct {
		path       string
		major      float64
		minor      float64
		fileMode   float64
		permission string
	}{
		{"/dev/uinput", 10, 223, 432, "rwm"},
		{"/dev/uhid", 10, 239, 432, "rwm"},
	} {
		m, ok := byPath[want.path]
		if !ok {
			t.Fatalf("missing device node %s", want.path)
		}
		if m["type"] != "c" {
			t.Errorf("%s type = %v, want c", want.path, m["type"])
		}
		if m["major"] != want.major || m["minor"] != want.minor {
			t.Errorf("%s major/minor = %v:%v, want %v:%v", want.path, m["major"], m["minor"], want.major, want.minor)
		}
		if m["fileMode"] != want.fileMode {
			t.Errorf("%s fileMode = %v, want %v (0660 decimal)", want.path, m["fileMode"], want.fileMode)
		}
		if m["permissions"] != want.permission {
			t.Errorf("%s permissions = %v, want %s", want.path, m["permissions"], want.permission)
		}
		if m["uid"] != float64(0) {
			t.Errorf("%s uid = %v, want 0", want.path, m["uid"])
		}
		if m["gid"] != float64(1127) {
			t.Errorf("%s gid = %v, want 1127", want.path, m["gid"])
		}
		if _, exists := m["hostPath"]; exists {
			t.Errorf("%s unexpectedly has hostPath %v", want.path, m["hostPath"])
		}
	}

	mounts, ok := edits["mounts"].([]any)
	if !ok || len(mounts) != 2 {
		t.Fatalf("mounts = %#v, want 2", edits["mounts"])
	}
	mountByHost := map[string]map[string]any{}
	for _, m := range mounts {
		mm := m.(map[string]any)
		mountByHost[mm["hostPath"].(string)] = mm
	}
	checkMount := func(host, container string, opts ...string) {
		t.Helper()
		m, ok := mountByHost[host]
		if !ok {
			t.Fatalf("missing mount hostPath %s", host)
		}
		if m["containerPath"] != container {
			t.Errorf("%s containerPath = %v, want %s", host, m["containerPath"], container)
		}
		got, ok := m["options"].([]any)
		if !ok || len(got) != len(opts) {
			t.Fatalf("%s options = %#v, want %v", host, m["options"], opts)
		}
		for i := range opts {
			if got[i] != opts[i] {
				t.Errorf("%s options[%d] = %v, want %s", host, i, got[i], opts[i])
			}
		}
	}
	checkMount("/dev/input", "/dev/input", "rbind", "rw")
	checkMount("/run/udev", "/run/udev", "rbind", "ro")
}

func TestWriteEnsureRemove(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cdi")
	path := SpecPath(dir)
	if path != filepath.Join(dir, "uinput-dra-input.json") {
		t.Fatalf("SpecPath = %q", path)
	}
	changed, err := Ensure(dir, 995)
	if err != nil || !changed {
		t.Fatalf("first Ensure: changed=%v err=%v", changed, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read spec: %v", err)
	}
	if want, _ := Marshal(995); string(data) != string(want) {
		t.Fatalf("spec content mismatch:\n%s\nwant:\n%s", data, want)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o644 {
		t.Errorf("spec mode = %04o, want 0644", perm)
	}

	changed, err = Ensure(dir, 995)
	if err != nil || changed {
		t.Fatalf("second Ensure: changed=%v err=%v, want unchanged", changed, err)
	}

	changed, err = Ensure(dir, 1000)
	if err != nil || !changed {
		t.Fatalf("Ensure new gid: changed=%v err=%v, want changed", changed, err)
	}
	var parsed struct {
		Devices []struct {
			ContainerEdits struct {
				AdditionalGIDs []uint32 `json:"additionalGids"`
			} `json:"containerEdits"`
		} `json:"devices"`
	}
	data, _ = os.ReadFile(path)
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("unmarshal written spec: %v", err)
	}
	if len(parsed.Devices) != 1 || len(parsed.Devices[0].ContainerEdits.AdditionalGIDs) != 1 || parsed.Devices[0].ContainerEdits.AdditionalGIDs[0] != 1000 {
		t.Fatalf("unexpected written spec gid: %+v", parsed)
	}

	if err := Remove(dir); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("spec still exists after Remove: %v", err)
	}
	if err := Remove(dir); err != nil {
		t.Fatalf("second Remove: %v", err)
	}
	if err := Remove(filepath.Join(dir, "does-not-exist")); err != nil {
		t.Fatalf("Remove missing dir: %v", err)
	}
}

func TestCheckWritable(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cdi")
	if err := CheckWritable(dir); err != nil {
		t.Fatalf("CheckWritable: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("write check left entries: %v", entries)
	}

	notDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckWritable(notDir); err == nil {
		t.Fatalf("CheckWritable on regular file succeeded")
	}
}
