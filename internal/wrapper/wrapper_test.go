package wrapper

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseInvocation(t *testing.T) {
	const cwd = "/work"
	bundleJoin := func(dir string) string { return filepath.Join(dir, ConfigFileName) }

	cases := []struct {
		name    string
		args    []string
		want    Invocation
		wantErr bool
	}{
		{
			name: "containerd create",
			args: []string{
				"--root", "/run/runc", "--log", "/var/log/runc.log", "--log-format", "json",
				"--systemd-cgroup", "create",
				"--bundle", "/run/containerd/io.containerd.runtime.v2.task/k8s.io/c1",
				"--pid-file", "/run/containerd/io.containerd.runtime.v2.task/k8s.io/c1/init.pid",
				"c1",
			},
			want: Invocation{
				Subcommand: "create",
				Inject:     true,
				BundleDir:  "/run/containerd/io.containerd.runtime.v2.task/k8s.io/c1",
				ConfigPath: bundleJoin("/run/containerd/io.containerd.runtime.v2.task/k8s.io/c1"),
			},
		},
		{
			name: "containerd run with inline globals",
			args: []string{
				"--root=/run/runc", "--debug", "--rootless=false", "--log-format=text",
				"run", "--bundle=/tmp/b1", "--detach", "--no-pivot", "--no-new-keyring",
				"--preserve-fds", "3", "--console-socket", "/tmp/console.sock", "cid-1",
			},
			want: Invocation{
				Subcommand: "run",
				Inject:     true,
				BundleDir:  "/tmp/b1",
				ConfigPath: bundleJoin("/tmp/b1"),
			},
		},
		{
			name: "relative short bundle",
			args: []string{"create", "-b", "rel/dir", "--no-pivot", "cid"},
			want: Invocation{
				Subcommand: "create",
				Inject:     true,
				BundleDir:  "/work/rel/dir",
				ConfigPath: bundleJoin("/work/rel/dir"),
			},
		},
		{
			name: "short bundle with equals",
			args: []string{"create", "-b=rel2/dir", "cid"},
			want: Invocation{
				Subcommand: "create",
				Inject:     true,
				BundleDir:  "/work/rel2/dir",
				ConfigPath: bundleJoin("/work/rel2/dir"),
			},
		},
		{
			name: "single dash long names",
			args: []string{"-root", "/run/runc", "create", "-bundle", "/tmp/long", "cid"},
			want: Invocation{
				Subcommand: "create",
				Inject:     true,
				BundleDir:  "/tmp/long",
				ConfigPath: bundleJoin("/tmp/long"),
			},
		},
		{
			name: "default bundle cwd",
			args: []string{"create", "--pid-file", "/tmp/pid", "cid"},
			want: Invocation{
				Subcommand: "create",
				Inject:     true,
				BundleDir:  "/work",
				ConfigPath: bundleJoin("/work"),
			},
		},
		{
			name: "empty bundle value means cwd",
			args: []string{"create", "--bundle=", "cid"},
			want: Invocation{
				Subcommand: "create",
				Inject:     true,
				BundleDir:  "/work",
				ConfigPath: bundleJoin("/work"),
			},
		},
		{
			name: "repeated bundle last wins",
			args: []string{"create", "--bundle", "/a", "--bundle=/b", "-b", "/c", "cid"},
			want: Invocation{
				Subcommand: "create",
				Inject:     true,
				BundleDir:  "/c",
				ConfigPath: bundleJoin("/c"),
			},
		},
		{
			name: "flags after container id ignored",
			args: []string{"create", "--bundle", "/first", "cid", "--bundle", "/second"},
			want: Invocation{
				Subcommand: "create",
				Inject:     true,
				BundleDir:  "/first",
				ConfigPath: bundleJoin("/first"),
			},
		},
		{
			name: "double dash terminator after subcommand",
			args: []string{"create", "--", "--bundle", "/not-a-bundle"},
			want: Invocation{
				Subcommand: "create",
				Inject:     true,
				BundleDir:  "/work",
				ConfigPath: bundleJoin("/work"),
			},
		},
		{
			name: "global value flag value looks like subcommand",
			args: []string{"--root", "create", "state", "foo"},
			want: Invocation{Subcommand: "state"},
		},
		{
			name: "global inline value flag value looks like subcommand",
			args: []string{"--log=create", "list", "--format=json"},
			want: Invocation{Subcommand: "list"},
		},
		{
			name: "global double dash terminator",
			args: []string{"--", "create", "--bundle", "/x", "id"},
			want: Invocation{
				Subcommand: "create",
				Inject:     true,
				BundleDir:  "/x",
				ConfigPath: bundleJoin("/x"),
			},
		},
		{
			name: "unknown global bool flag still finds create",
			args: []string{"--future-flag", "create", "--bundle", "/x", "id"},
			want: Invocation{
				Subcommand: "create",
				Inject:     true,
				BundleDir:  "/x",
				ConfigPath: bundleJoin("/x"),
			},
		},
		{
			name: "unknown global inline flag still finds create",
			args: []string{"--future=1", "create", "--bundle", "/x", "id"},
			want: Invocation{
				Subcommand: "create",
				Inject:     true,
				BundleDir:  "/x",
				ConfigPath: bundleJoin("/x"),
			},
		},
		{
			name: "unknown subcommand bool flag before bundle",
			args: []string{"run", "--future-flag", "--bundle", "/x", "id"},
			want: Invocation{
				Subcommand: "run",
				Inject:     true,
				BundleDir:  "/x",
				ConfigPath: bundleJoin("/x"),
			},
		},
		{
			name: "version pass-through",
			args: []string{"--version"},
			want: Invocation{},
		},
		{
			name: "short version pass-through",
			args: []string{"-v"},
			want: Invocation{},
		},
		{
			name: "help pass-through",
			args: []string{"--help"},
			want: Invocation{},
		},
		{
			name: "empty args pass-through",
			args: nil,
			want: Invocation{},
		},
		{
			name: "list pass-through",
			args: []string{"list", "--format=json"},
			want: Invocation{Subcommand: "list"},
		},
		{
			name: "state with create as container id",
			args: []string{"state", "create"},
			want: Invocation{Subcommand: "state"},
		},
		{
			name: "start pass-through",
			args: []string{"start", "cid"},
			want: Invocation{Subcommand: "start"},
		},
		{
			name: "delete pass-through",
			args: []string{"--root", "/r", "delete", "--force", "cid"},
			want: Invocation{Subcommand: "delete"},
		},
		{
			name: "exec pass-through",
			args: []string{"exec", "cid", "--", "sh"},
			want: Invocation{Subcommand: "exec"},
		},
		{
			name: "restore is not injected per contract",
			args: []string{"restore", "--bundle", "/x", "id"},
			want: Invocation{Subcommand: "restore"},
		},
		{
			name: "spec pass-through",
			args: []string{"spec", "--bundle", "/x"},
			want: Invocation{Subcommand: "spec"},
		},
		{
			name: "create help",
			args: []string{"create", "--help"},
			want: Invocation{Subcommand: "create"},
		},
		{
			name: "run short help",
			args: []string{"run", "-h"},
			want: Invocation{Subcommand: "run"},
		},
		{
			name: "global flags then run help",
			args: []string{"--root", "/r", "run", "--bundle", "/x", "--help"},
			want: Invocation{Subcommand: "run"},
		},
		{
			name: "help after bundle",
			args: []string{"run", "--bundle", "/x", "-h", "id"},
			want: Invocation{Subcommand: "run"},
		},
		{
			name:    "bundle missing value",
			args:    []string{"create", "--bundle"},
			wantErr: true,
		},
		{
			name:    "short bundle missing value",
			args:    []string{"create", "-b"},
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseInvocation(tc.args, cwd)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseInvocation: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got  %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

func TestParseInvocationRelativeCwdCleaned(t *testing.T) {
	got, err := ParseInvocation([]string{"create", "--bundle", "sub/../b", "cid"}, "/work/./dir/")
	if err != nil {
		t.Fatalf("ParseInvocation: %v", err)
	}
	if got.BundleDir != "/work/dir/b" {
		t.Fatalf("BundleDir = %q, want /work/dir/b", got.BundleDir)
	}
	if got.ConfigPath != "/work/dir/b/config.json" {
		t.Fatalf("ConfigPath = %q", got.ConfigPath)
	}
}

func TestSplitFlag(t *testing.T) {
	cases := []struct {
		arg      string
		name     string
		value    string
		hasValue bool
		isFlag   bool
	}{
		{"--bundle", "bundle", "", false, true},
		{"-b", "b", "", false, true},
		{"--bundle=/x/y", "bundle", "/x/y", true, true},
		{"-b=/x", "b", "/x", true, true},
		{"-bundle=/x=y", "bundle", "/x=y", true, true},
		{"--b=", "b", "", true, true},
		{"-", "", "", false, false},
		{"--", "", "", false, false},
		{"-", "", "", false, false},
		{"--=x", "", "", false, false},
		{"---x", "", "", false, false},
		{"", "", "", false, false},
		{"foo", "", "", false, false},
		{"-foo", "foo", "", false, true},
	}
	for _, tc := range cases {
		name, value, hasValue, isFlag := splitFlag(tc.arg)
		if name != tc.name || value != tc.value || hasValue != tc.hasValue || isFlag != tc.isFlag {
			t.Errorf("splitFlag(%q) = (%q,%q,%v,%v), want (%q,%q,%v,%v)",
				tc.arg, name, value, hasValue, isFlag, tc.name, tc.value, tc.hasValue, tc.isFlag)
		}
	}
}

type execCapture struct {
	called bool
	argv0  string
	argv   []string
	env    []string
}

func (c *execCapture) fn(argv0 string, argv []string, env []string) error {
	c.called = true
	c.argv0 = argv0
	c.argv = append([]string(nil), argv...)
	c.env = append([]string(nil), env...)
	return nil
}

type testSetup struct {
	root      string
	bundleDir string
	cfgPath   string
	realRunc  string
	selfPath  string
}

func newTestSetup(t *testing.T) testSetup {
	t.Helper()
	root := t.TempDir()
	bundleDir := filepath.Join(root, "bundle")
	if err := os.MkdirAll(bundleDir, 0o755); err != nil {
		t.Fatalf("mkdir bundle: %v", err)
	}
	realRunc := writeTestFile(t, root, "real-runc", "placeholder-binary", 0o755)
	selfPath := writeTestFile(t, root, "uinput-dra-runc", "placeholder-wrapper", 0o755)
	cfgPath := writeTestFile(t, root, "runc.json",
		`{"realRunc":`+mustJSONString(t, realRunc)+`}`, 0o644)
	return testSetup{root: root, bundleDir: bundleDir, cfgPath: cfgPath, realRunc: realRunc, selfPath: selfPath}
}

func mustJSONString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal %q: %v", s, err)
	}
	return string(b)
}

func TestExecuteMarkerAbsentPassesThroughUnchanged(t *testing.T) {
	s := newTestSetup(t)
	content := markerConfig(`{"resources":{"devices":[]}}`, []string{"PATH=/usr/bin", "FOO=bar"}, "")
	writeTestFile(t, s.bundleDir, "config.json", content, 0o644)

	args := []string{"--root", "/run/runc", "--log", "/tmp/log", "create",
		"--bundle", s.bundleDir, "--pid-file", filepath.Join(s.root, "pid"), "cid"}
	cap := &execCapture{}
	env := []string{"PATH=/usr/bin", "FOO=bar"}
	err := Execute(args, &Options{
		ConfigPath: s.cfgPath,
		SelfPath:   s.selfPath,
		Exec:       cap.fn,
		Environ:    env,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !cap.called {
		t.Fatal("real runc was not executed")
	}
	if cap.argv0 != s.realRunc {
		t.Errorf("argv0 = %q, want %q", cap.argv0, s.realRunc)
	}
	wantArgv := append([]string{s.realRunc}, args...)
	if !reflect.DeepEqual(cap.argv, wantArgv) {
		t.Errorf("argv = %v, want %v", cap.argv, wantArgv)
	}
	if !reflect.DeepEqual(cap.env, env) {
		t.Errorf("env = %v, want %v", cap.env, env)
	}
	if got := readFileString(t, filepath.Join(s.bundleDir, "config.json")); got != content {
		t.Errorf("config.json was modified without marker")
	}
}

func TestExecuteMarkerPresentInjectsThenPassesThroughUnchanged(t *testing.T) {
	s := newTestSetup(t)
	content := markerConfig(`{"resources":{"devices":[
		{"allow":false,"access":"rwm"},
		{"allow":true,"type":"c","major":1,"minor":3,"access":"rwm"}
	]}}`, []string{"PATH=/usr/bin", "UINPUT_DRA_INPUT=1"}, "")
	cfgPath := writeTestFile(t, s.bundleDir, "config.json", content, 0o644)

	args := []string{"run", "-b", "bundle", "--detach", "cid"}
	cap := &execCapture{}
	err := Execute(args, &Options{
		ConfigPath: s.cfgPath,
		SelfPath:   s.selfPath,
		Cwd:        s.root,
		Exec:       cap.fn,
		Environ:    []string{"PATH=/usr/bin"},
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !cap.called {
		t.Fatal("real runc was not executed")
	}
	wantArgv := append([]string{s.realRunc}, args...)
	if !reflect.DeepEqual(cap.argv, wantArgv) {
		t.Errorf("argv = %v, want %v", cap.argv, wantArgv)
	}
	raws := decodeDeviceRaws(t, cfgPath)
	if len(raws) != 5 {
		t.Fatalf("devices rules = %d, want 5", len(raws))
	}
	first := readFileString(t, cfgPath)

	// Second execution is idempotent.
	cap2 := &execCapture{}
	if err := Execute(args, &Options{
		ConfigPath: s.cfgPath,
		SelfPath:   s.selfPath,
		Cwd:        s.root,
		Exec:       cap2.fn,
		Environ:    []string{"PATH=/usr/bin"},
	}); err != nil {
		t.Fatalf("second Execute: %v", err)
	}
	if !cap2.called {
		t.Fatal("second execution did not exec")
	}
	if got := readFileString(t, cfgPath); got != first {
		t.Errorf("second execution changed config.json")
	}
}

func TestExecutePassThroughSkipsConfig(t *testing.T) {
	s := newTestSetup(t)
	// Malformed config.json in the current directory must not matter for
	// commands other than create/run.
	writeTestFile(t, s.bundleDir, "config.json", `{malformed`, 0o644)
	for _, args := range [][]string{
		{"--version"},
		{"list", "--format=json"},
		{"state", "create"},
		{"restore", "--bundle", s.bundleDir, "id"},
		{"run", "--help"},
		{"create", "-h"},
	} {
		cap := &execCapture{}
		err := Execute(args, &Options{
			ConfigPath: s.cfgPath,
			SelfPath:   s.selfPath,
			Cwd:        s.bundleDir,
			Exec:       cap.fn,
			Environ:    []string{},
		})
		if err != nil {
			t.Errorf("args %v: Execute: %v", args, err)
			continue
		}
		if !cap.called {
			t.Errorf("args %v: real runc not executed", args)
		}
		if cap.argv0 != s.realRunc {
			t.Errorf("args %v: argv0 = %q", args, cap.argv0)
		}
		want := append([]string{s.realRunc}, args...)
		if !reflect.DeepEqual(cap.argv, want) {
			t.Errorf("args %v: argv = %v, want %v", args, cap.argv, want)
		}
	}
}

func TestExecuteFailClosedOnMalformedConfig(t *testing.T) {
	s := newTestSetup(t)
	content := `{"process":{"env":["UINPUT_DRA_INPUT=1"]},"linux":`
	cfgPath := writeTestFile(t, s.bundleDir, "config.json", content, 0o644)
	cap := &execCapture{}
	err := Execute([]string{"create", "--bundle", s.bundleDir, "cid"}, &Options{
		ConfigPath: s.cfgPath,
		SelfPath:   s.selfPath,
		Exec:       cap.fn,
		Environ:    []string{},
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if cap.called {
		t.Fatal("real runc must not be executed after config failure")
	}
	if got := readFileString(t, cfgPath); got != content {
		t.Fatal("config.json modified on failure")
	}
}

func TestExecuteFailClosedOnMissingConfig(t *testing.T) {
	s := newTestSetup(t)
	cap := &execCapture{}
	err := Execute([]string{"create", "--bundle", s.bundleDir, "cid"}, &Options{
		ConfigPath: s.cfgPath,
		SelfPath:   s.selfPath,
		Exec:       cap.fn,
		Environ:    []string{},
	})
	if err == nil {
		t.Fatal("expected error for missing config.json")
	}
	if cap.called {
		t.Fatal("real runc must not be executed when config.json is missing")
	}
}

func TestExecuteConfigResolutionFromEnv(t *testing.T) {
	s := newTestSetup(t)
	writeTestFile(t, s.bundleDir, "config.json",
		markerConfig("", []string{"UINPUT_DRA_INPUT=1"}, ""), 0o644)
	t.Setenv(ConfigPathEnv, s.cfgPath)
	cap := &execCapture{}
	err := Execute([]string{"create", "--bundle", s.bundleDir, "cid"}, &Options{
		SelfPath: s.selfPath,
		Exec:     cap.fn,
		Environ:  []string{},
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !cap.called {
		t.Fatal("not executed")
	}
	if got := len(decodeDeviceRaws(t, filepath.Join(s.bundleDir, "config.json"))); got != 13 {
		t.Fatalf("devices = %d, want 13", got)
	}
}

func TestExecuteMissingRealRuncDoesNotModifyOrExec(t *testing.T) {
	s := newTestSetup(t)
	content := markerConfig("", []string{"UINPUT_DRA_INPUT=1"}, "")
	cfgPath := writeTestFile(t, s.bundleDir, "config.json", content, 0o644)
	badCfg := writeTestFile(t, s.root, "bad-runc.json",
		`{"realRunc":`+mustJSONString(t, filepath.Join(s.root, "does-not-exist"))+`}`, 0o644)
	cap := &execCapture{}
	err := Execute([]string{"create", "--bundle", s.bundleDir, "cid"}, &Options{
		ConfigPath: badCfg,
		SelfPath:   s.selfPath,
		Exec:       cap.fn,
		Environ:    []string{},
	})
	if err == nil {
		t.Fatal("expected error for missing real runc")
	}
	if cap.called {
		t.Fatal("real runc must not be executed")
	}
	if got := readFileString(t, cfgPath); got != content {
		t.Fatal("config.json must not be modified when real runc resolution fails")
	}
}

func TestExecuteWrapsExecError(t *testing.T) {
	s := newTestSetup(t)
	writeTestFile(t, s.bundleDir, "config.json",
		markerConfig("", []string{"UINPUT_DRA_INPUT=1"}, ""), 0o644)
	wantErr := errors.New("exec boom")
	err := Execute([]string{"create", "--bundle", s.bundleDir, "cid"}, &Options{
		ConfigPath: s.cfgPath,
		SelfPath:   s.selfPath,
		Exec: func(string, []string, []string) error {
			return wantErr
		},
		Environ: []string{},
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("error = %v, want wrapping %v", err, wantErr)
	}
	if !strings.Contains(err.Error(), s.realRunc) {
		t.Errorf("error should mention real runc path: %v", err)
	}
}

func TestPreparePlanFields(t *testing.T) {
	s := newTestSetup(t)
	writeTestFile(t, s.bundleDir, "config.json",
		markerConfig("", []string{"UINPUT_DRA_INPUT=1"}, ""), 0o644)
	args := []string{"create", "--bundle", s.bundleDir, "--pid-file", "/tmp/p", "cid"}
	plan, err := Prepare(args, &Options{ConfigPath: s.cfgPath, SelfPath: s.selfPath})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if plan.RealRunc != s.realRunc {
		t.Errorf("RealRunc = %q, want %q", plan.RealRunc, s.realRunc)
	}
	if !reflect.DeepEqual(plan.Args, args) {
		t.Errorf("Args = %v, want %v", plan.Args, args)
	}
	if !plan.Invocation.Inject || plan.Invocation.BundleDir != s.bundleDir {
		t.Errorf("Invocation = %+v", plan.Invocation)
	}
	if !plan.InjectResult.Marker || !plan.InjectResult.Changed || !plan.InjectResult.SynthesizedDefaults {
		t.Errorf("InjectResult = %+v", plan.InjectResult)
	}
}

func TestPrepareRelativeBundleUsesCwd(t *testing.T) {
	s := newTestSetup(t)
	writeTestFile(t, s.bundleDir, "config.json",
		markerConfig("", []string{"UINPUT_DRA_INPUT=1"}, ""), 0o644)
	plan, err := Prepare([]string{"create", "-b", "bundle", "cid"}, &Options{
		ConfigPath: s.cfgPath,
		SelfPath:   s.selfPath,
		Cwd:        s.root,
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if plan.Invocation.BundleDir != s.bundleDir {
		t.Errorf("BundleDir = %q, want %q", plan.Invocation.BundleDir, s.bundleDir)
	}
	if !plan.InjectResult.Changed {
		t.Errorf("expected injection")
	}
}
