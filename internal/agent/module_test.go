package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"uinput-dra-driver/internal/agentapi"
)

func TestHandlerIsolationModes(t *testing.T) {
	root := t.TempDir()
	cfg := DefaultConfig()
	cfg.SysfsRoot = root
	cfg.ModuleName = "uinput_dra_handler"

	// auto without module -> baseline with risk/reason
	st := detectHandlerIsolation(cfg, nil, "ttyS0")
	if st.Active != "baseline" || st.Reason == "" || st.Risk == "" {
		t.Fatalf("auto no module = %+v", st)
	}
	if st.Requested != "auto" {
		t.Fatalf("requested = %q", st.Requested)
	}
	// enabled without module -> unhealthy
	cfg.HandlerIsolation = "enabled"
	st = detectHandlerIsolation(cfg, nil, "ttyS0")
	if st.Active != "unhealthy" || !strings.Contains(st.Reason, "未加载") {
		t.Fatalf("enabled no module = %+v", st)
	}
	// disabled -> baseline
	cfg.HandlerIsolation = "disabled"
	st = detectHandlerIsolation(cfg, []string{"tty1:kmscon:fd-pid=1"}, "tty1 ttyS0")
	if st.Active != "baseline" || !strings.Contains(st.Risk, "活动 VT") {
		t.Fatalf("disabled = %+v", st)
	}
	// invalid mode -> unhealthy
	cfg.HandlerIsolation = "bogus"
	st = detectHandlerIsolation(cfg, nil, "")
	if st.Active != "unhealthy" {
		t.Fatalf("invalid mode = %+v", st)
	}
	// module present and ready -> full
	cfg.HandlerIsolation = "auto"
	pdir := filepath.Join(root, "module", cfg.ModuleName, "parameters")
	if err := os.MkdirAll(pdir, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(pdir, "version"), []byte("1.0\n"), 0o644)
	os.WriteFile(filepath.Join(pdir, "ready"), []byte("Y\n"), 0o644)
	st = detectHandlerIsolation(cfg, nil, "")
	if st.Active != "full" || !st.ModuleLoaded || st.ModuleVersion != "1.0" {
		t.Fatalf("auto module ready = %+v", st)
	}
	// loaded but not ready -> baseline in auto, unhealthy in enabled
	os.WriteFile(filepath.Join(pdir, "ready"), []byte("N\n"), 0o644)
	st = detectHandlerIsolation(cfg, nil, "")
	if st.Active != "baseline" {
		t.Fatalf("auto module not ready = %+v", st)
	}
	cfg.HandlerIsolation = "enabled"
	st = detectHandlerIsolation(cfg, nil, "")
	if st.Active != "unhealthy" {
		t.Fatalf("enabled module not ready = %+v", st)
	}
	_ = agentapi.HandlerIsolationStatus{}
}

func TestHandlerIsolationWaitsForExistingPodInputs(t *testing.T) {
	root := t.TempDir()
	cfg := DefaultConfig()
	cfg.SysfsRoot = root
	cfg.HandlerIsolation = "auto"
	cfg.ModuleName = "uinput_dra_handler"
	pdir := filepath.Join(root, "module", cfg.ModuleName, "parameters")
	if err := os.MkdirAll(pdir, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(pdir, "version"), []byte("0.1.0\n"), 0o644)
	os.WriteFile(filepath.Join(pdir, "ready"), []byte("Y\n"), 0o644)
	os.WriteFile(filepath.Join(pdir, "reason"), []byte("hook 已安装且 owner map 已绑定\n"), 0o644)

	// Runtime upgrade: module ready but old Pod input devices still exist.
	st := detectHandlerIsolationWithExisting(cfg, nil, "", 2, true)
	if st.Active != "baseline" || !st.ModuleReady || st.WaitingForExistingPodDevices != 2 || !strings.Contains(st.Reason, "已存在的非宿主") {
		t.Fatalf("auto waiting = %+v", st)
	}
	cfg.HandlerIsolation = "enabled"
	st = detectHandlerIsolationWithExisting(cfg, nil, "", 2, true)
	if st.Active != "unhealthy" || st.WaitingForExistingPodDevices != 2 {
		t.Fatalf("enabled waiting = %+v", st)
	}
	// Ownership table unavailable must not claim full.
	st = detectHandlerIsolationWithExisting(cfg, nil, "", 0, false)
	if st.Active != "unhealthy" || !strings.Contains(st.Reason, "归属表") {
		t.Fatalf("enabled no table = %+v", st)
	}
	cfg.HandlerIsolation = "auto"
	st = detectHandlerIsolationWithExisting(cfg, nil, "", 0, false)
	if st.Active != "baseline" || !strings.Contains(st.Reason, "归属表") {
		t.Fatalf("auto no table = %+v", st)
	}
	// Once old devices are gone, full becomes active.
	st = detectHandlerIsolationWithExisting(cfg, nil, "", 0, true)
	if st.Active != "full" || st.WaitingForExistingPodDevices != 0 || st.Risk != "" {
		t.Fatalf("full = %+v", st)
	}
	// Module-supplied reason/ready=N is surfaced.
	os.WriteFile(filepath.Join(pdir, "ready"), []byte("N\n"), 0o644)
	os.WriteFile(filepath.Join(pdir, "reason"), []byte("遇到未知归属（1）；无法保证 full 隔离\n"), 0o644)
	st = detectHandlerIsolationWithExisting(cfg, nil, "", 0, true)
	if st.Active != "baseline" || !strings.Contains(st.ModuleReason, "未知归属") || !strings.Contains(st.Reason, "未知归属") {
		t.Fatalf("degraded = %+v", st)
	}
}
