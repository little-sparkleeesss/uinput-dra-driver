package plugin

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestWriteReadStateJSON(t *testing.T) {
	dir := t.TempDir()
	st := newState("boot-x")
	st.setClaim("claim-1", &ClaimState{
		Namespace: "ns",
		Name:      "name",
		Pods:      []string{"pod-b", "pod-a", "pod-a", ""},
		CreatedAt: "2026-01-01T00:00:00Z",
	})
	path := filepath.Join(dir, StateFileName)
	if err := writeStateFile(path, st); err != nil {
		t.Fatalf("writeStateFile: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("state file mode = %04o, want 0600", perm)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".tmp-") {
			t.Errorf("temp file left behind: %s", entry.Name())
		}
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("unmarshal state JSON: %v", err)
	}
	if raw["bootID"] != "boot-x" {
		t.Errorf("bootID = %v", raw["bootID"])
	}
	if raw["version"] != float64(StateVersion) {
		t.Errorf("version = %v", raw["version"])
	}
	claims := raw["claims"].(map[string]any)
	claim := claims["claim-1"].(map[string]any)
	if claim["namespace"] != "ns" || claim["name"] != "name" || claim["createdAt"] != "2026-01-01T00:00:00Z" {
		t.Errorf("claim JSON = %#v", claim)
	}
	pods := claim["pods"].([]any)
	if len(pods) != 2 || pods[0] != "pod-a" || pods[1] != "pod-b" {
		t.Errorf("claim pods JSON = %#v", pods)
	}
	rawPods := raw["pods"].(map[string]any)
	if len(rawPods) != 2 {
		t.Errorf("pods map = %#v", rawPods)
	}
	for _, podUID := range []string{"pod-a", "pod-b"} {
		pod := rawPods[podUID].(map[string]any)
		pc := pod["claims"].([]any)
		if len(pc) != 1 || pc[0] != "claim-1" {
			t.Errorf("pod %s claims JSON = %#v", podUID, pc)
		}
	}

	loaded, exists, err := readStateFile(path)
	if err != nil || !exists {
		t.Fatalf("readStateFile: exists=%v err=%v", exists, err)
	}
	if loaded.BootID != "boot-x" || loaded.Version != StateVersion {
		t.Errorf("loaded boot/version = %q/%d", loaded.BootID, loaded.Version)
	}
	rec := loaded.Claims["claim-1"]
	if rec == nil || !reflect.DeepEqual(rec.Pods, []string{"pod-a", "pod-b"}) {
		t.Errorf("loaded claim = %#v", rec)
	}
	if loaded.Pods["pod-a"] == nil || !reflect.DeepEqual(loaded.Pods["pod-a"].Claims, []string{"claim-1"}) {
		t.Errorf("loaded pod map = %#v", loaded.Pods)
	}
}

func TestStateNormalizeAndRebuildPods(t *testing.T) {
	st := &State{
		BootID:  "b",
		Version: 1,
		Claims: map[string]*ClaimState{
			"c1":  {Pods: []string{"p2", "p1", "p1"}},
			"c2":  {Pods: []string{"p1"}},
			"nil": nil,
		},
		Pods: map[string]*PodState{
			"bogus": {Claims: []string{"x"}},
		},
	}
	st.normalize()
	if _, ok := st.Claims["nil"]; ok {
		t.Errorf("nil claim not removed")
	}
	if got := st.Claims["c1"].Pods; !reflect.DeepEqual(got, []string{"p1", "p2"}) {
		t.Errorf("c1 pods = %v", got)
	}
	if len(st.Pods) != 2 {
		t.Fatalf("pods = %#v", st.Pods)
	}
	if got := st.Pods["p1"].Claims; !reflect.DeepEqual(got, []string{"c1", "c2"}) {
		t.Errorf("p1 claims = %v", got)
	}
	if got := st.Pods["p2"].Claims; !reflect.DeepEqual(got, []string{"c1"}) {
		t.Errorf("p2 claims = %v", got)
	}
	st.deleteClaim("c1")
	if _, ok := st.Pods["p2"]; ok {
		t.Errorf("p2 still present after deleting c1")
	}
	if got := st.Pods["p1"].Claims; !reflect.DeepEqual(got, []string{"c2"}) {
		t.Errorf("p1 claims after deleting c1 = %v", got)
	}
	st.deleteClaim("c2")
	if len(st.Pods) != 0 {
		t.Errorf("pods not empty after deleting all claims: %#v", st.Pods)
	}
}

func TestReadStateFileMissingAndErrors(t *testing.T) {
	dir := t.TempDir()
	st, exists, err := readStateFile(filepath.Join(dir, StateFileName))
	if err != nil || exists || st != nil {
		t.Fatalf("missing state: st=%v exists=%v err=%v", st, exists, err)
	}

	corrupt := filepath.Join(dir, "corrupt.json")
	if err := os.WriteFile(corrupt, []byte("{oops"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readStateFile(corrupt); err == nil || !strings.Contains(err.Error(), "解码状态文件") {
		t.Fatalf("corrupt error = %v", err)
	}

	wrongVersion := filepath.Join(dir, "version.json")
	if err := os.WriteFile(wrongVersion, []byte(`{"bootID":"b","version":2,"claims":{},"pods":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readStateFile(wrongVersion); err == nil || !strings.Contains(err.Error(), "不受支持") {
		t.Fatalf("version error = %v", err)
	}
}

func TestReadBootID(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "boot_id")
	if err := os.WriteFile(path, []byte("  boot-abc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	id, err := readBootID(path)
	if err != nil || id != "boot-abc" {
		t.Fatalf("readBootID = %q, %v", id, err)
	}
	empty := filepath.Join(dir, "为空")
	if err := os.WriteFile(empty, []byte(" \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readBootID(empty); err == nil || !strings.Contains(err.Error(), "为空") {
		t.Fatalf("empty boot ID error = %v", err)
	}
	if _, err := readBootID(filepath.Join(dir, "missing")); err == nil {
		t.Fatalf("missing boot ID did not error")
	}
}

func TestStateLockExclusive(t *testing.T) {
	dir := t.TempDir()
	first, err := acquireStateLock(dir)
	if err != nil {
		t.Fatalf("acquire first: %v", err)
	}
	type result struct {
		lock *stateLock
		err  error
	}
	acquired := make(chan result, 1)
	go func() {
		lk, err := acquireStateLock(dir)
		acquired <- result{lock: lk, err: err}
	}()
	select {
	case res := <-acquired:
		if res.lock != nil {
			_ = res.lock.release()
		}
		t.Fatalf("second lock acquired while first held: err=%v", res.err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := first.release(); err != nil {
		t.Fatalf("release first: %v", err)
	}
	select {
	case res := <-acquired:
		if res.err != nil {
			t.Fatalf("second acquire failed: %v", res.err)
		}
		if err := res.lock.release(); err != nil {
			t.Fatalf("release second: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("second lock was not acquired after release")
	}
}
