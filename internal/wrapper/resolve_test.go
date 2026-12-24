package wrapper

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func validLookPath(t *testing.T, path string) func(string) (string, error) {
	t.Helper()
	return func(name string) (string, error) {
		if name != "runc" {
			t.Errorf("lookPath called with %q, want runc", name)
		}
		return path, nil
	}
}

func TestResolveFromConfig(t *testing.T) {
	root := t.TempDir()
	realRunc := writeTestFile(t, root, "runc", "binary", 0o755)
	self := writeTestFile(t, root, "uinput-dra-runc", "wrapper", 0o755)
	cfg := writeTestFile(t, root, "runc.json",
		`{"realRunc":`+mustJSONString(t, realRunc)+`,"unknownField":123}`, 0o644)

	called := false
	got, err := resolveRealRunc(resolveOptions{
		configPath: cfg,
		selfPath:   self,
		candidates: []string{filepath.Join(root, "should-not-be-used")},
		lookPath: func(string) (string, error) {
			called = true
			return filepath.Join(root, "should-not-be-used"), nil
		},
	})
	if err != nil {
		t.Fatalf("resolveRealRunc: %v", err)
	}
	if got != realRunc {
		t.Fatalf("got %q, want %q", got, realRunc)
	}
	if called {
		t.Fatal("fallback lookPath must not be called when config is valid")
	}
}

func TestResolveConfigErrorsDoNotFallBack(t *testing.T) {
	root := t.TempDir()
	realRunc := writeTestFile(t, root, "fallback-runc", "binary", 0o755)
	self := writeTestFile(t, root, "wrapper", "wrapper", 0o755)
	dirAsRunc := filepath.Join(root, "a-dir")
	if err := os.Mkdir(dirAsRunc, 0o755); err != nil {
		t.Fatal(err)
	}
	nonExec := writeTestFile(t, root, "nonexec", "binary", 0o644)
	selfLink := filepath.Join(root, "self-link")
	if err := os.Symlink(self, selfLink); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		content string
	}{
		{"malformed json", `{"realRunc":`},
		{"missing realRunc key", `{}`},
		{"empty realRunc", `{"realRunc":""}`},
		{"null config", `null`},
		{"array config", `[]`},
		{"trailing garbage", `{"realRunc":"/bin/runc"} extra`},
		{"relative path", `{"realRunc":"bin/runc"}`},
		{"dot relative path", `{"realRunc":"./runc"}`},
		{"nonexistent", `{"realRunc":"/nonexistent/uinput-dra-test-runc"}`},
		{"directory", `{"realRunc":` + mustJSONString(t, dirAsRunc) + `}`},
		{"non-executable", `{"realRunc":` + mustJSONString(t, nonExec) + `}`},
		{"self", `{"realRunc":` + mustJSONString(t, self) + `}`},
		{"self symlink", `{"realRunc":` + mustJSONString(t, selfLink) + `}`},
		{"wrong type realRunc", `{"realRunc":123}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfg := writeTestFile(t, dir, "runc.json", tc.content, 0o644)
			_, err := resolveRealRunc(resolveOptions{
				configPath: cfg,
				selfPath:   self,
				candidates: []string{realRunc},
				lookPath:   validLookPath(t, realRunc),
			})
			if err == nil {
				t.Fatal("expected error")
			}
		})
	}

	// Config path being a directory is also fatal rather than falling back.
	_, err := resolveRealRunc(resolveOptions{
		configPath: root,
		selfPath:   self,
		candidates: []string{realRunc},
		lookPath:   validLookPath(t, realRunc),
	})
	if err == nil {
		t.Fatal("expected error when config path is a directory")
	}
}

func TestResolveFallbackCandidatesInOrder(t *testing.T) {
	root := t.TempDir()
	missing := filepath.Join(root, "missing")
	dir := filepath.Join(root, "dir")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	nonExec := writeTestFile(t, root, "nonexec", "x", 0o644)
	first := writeTestFile(t, root, "first", "x", 0o755)
	second := writeTestFile(t, root, "second", "x", 0o755)
	self := writeTestFile(t, root, "self", "x", 0o755)
	selfLink := filepath.Join(root, "selflink")
	if err := os.Symlink(self, selfLink); err != nil {
		t.Fatal(err)
	}

	cfg := filepath.Join(root, "no-such-config.json")
	called := false
	lookPath := func(string) (string, error) {
		called = true
		return second, nil
	}
	candidates := []string{missing, dir, nonExec, self, selfLink, first, second}
	got, err := resolveRealRunc(resolveOptions{
		configPath: cfg,
		selfPath:   self,
		candidates: candidates,
		lookPath:   lookPath,
	})
	if err != nil {
		t.Fatalf("resolveRealRunc: %v", err)
	}
	if got != first {
		t.Fatalf("got %q, want %q", got, first)
	}
	if called {
		t.Fatal("lookPath should not be called when a candidate matched")
	}

	// Without the first valid candidate, the second is chosen.
	got, err = resolveRealRunc(resolveOptions{
		configPath: cfg,
		selfPath:   self,
		candidates: []string{missing, dir, nonExec, self, selfLink, second},
		lookPath:   lookPath,
	})
	if err != nil {
		t.Fatalf("resolveRealRunc: %v", err)
	}
	if got != second {
		t.Fatalf("got %q, want %q", got, second)
	}
}

func TestResolveFallbackPathLookup(t *testing.T) {
	root := t.TempDir()
	self := writeTestFile(t, root, "self", "x", 0o755)
	pathRunc := writeTestFile(t, root, "path-runc", "x", 0o755)
	nonExec := writeTestFile(t, root, "nonexec", "x", 0o644)
	cfg := filepath.Join(root, "no-config.json")

	got, err := resolveRealRunc(resolveOptions{
		configPath: cfg,
		selfPath:   self,
		candidates: []string{filepath.Join(root, "missing")},
		lookPath:   validLookPath(t, pathRunc),
	})
	if err != nil {
		t.Fatalf("resolveRealRunc: %v", err)
	}
	if got != pathRunc {
		t.Fatalf("got %q, want %q", got, pathRunc)
	}

	// PATH runc pointing to the wrapper itself is rejected.
	_, err = resolveRealRunc(resolveOptions{
		configPath: cfg,
		selfPath:   self,
		lookPath:   validLookPath(t, self),
	})
	if err == nil {
		t.Fatal("expected error when PATH runc is the wrapper itself")
	}
	if !strings.Contains(err.Error(), "包装器自身") {
		t.Errorf("error = %v, want mention of wrapper itself", err)
	}

	// PATH runc is not executable.
	_, err = resolveRealRunc(resolveOptions{
		configPath: cfg,
		selfPath:   self,
		lookPath:   validLookPath(t, nonExec),
	})
	if err == nil {
		t.Fatal("expected error for non-executable PATH runc")
	}

	// PATH runc missing.
	_, err = resolveRealRunc(resolveOptions{
		configPath: cfg,
		selfPath:   self,
		lookPath: func(string) (string, error) {
			return "", exec.ErrNotFound
		},
	})
	if err == nil {
		t.Fatal("expected error when no runc can be found")
	}
	if !strings.Contains(err.Error(), "找不到可用的真实 runc") {
		t.Errorf("error = %v", err)
	}
	if !strings.Contains(err.Error(), "PATH 中的 runc（未找到）") {
		t.Errorf("error should mention PATH runc not found: %v", err)
	}

	// PATH lookup returns some other error.
	_, err = resolveRealRunc(resolveOptions{
		configPath: cfg,
		selfPath:   self,
		lookPath: func(string) (string, error) {
			return "", errors.New("permission denied")
		},
	})
	if err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("error = %v, want permission denied detail", err)
	}
}

func TestResolveEmptyConfigPathFallsBack(t *testing.T) {
	root := t.TempDir()
	realRunc := writeTestFile(t, root, "runc", "x", 0o755)
	t.Setenv(ConfigPathEnv, filepath.Join(root, "does-not-exist.json"))
	// ResolveRealRunc with explicit candidates is not exposed; use
	// resolveRealRunc with no candidates and a fake PATH.
	got, err := resolveRealRunc(resolveOptions{
		configPath: ConfigPath(),
		selfPath:   writeTestFile(t, root, "self", "x", 0o755),
		lookPath:   validLookPath(t, realRunc),
	})
	if err != nil {
		t.Fatalf("resolveRealRunc: %v", err)
	}
	if got != realRunc {
		t.Fatalf("got %q, want %q", got, realRunc)
	}
}

func TestConfigPathEnvOverride(t *testing.T) {
	t.Setenv(ConfigPathEnv, "/tmp/custom/uinput-runc.json")
	if got := ConfigPath(); got != "/tmp/custom/uinput-runc.json" {
		t.Errorf("ConfigPath() = %q", got)
	}
	t.Setenv(ConfigPathEnv, "")
	if got := ConfigPath(); got != DefaultConfigPath {
		t.Errorf("ConfigPath() = %q, want %q", got, DefaultConfigPath)
	}
}

func TestDefaultRealRuncCandidates(t *testing.T) {
	want := []string{
		"/var/lib/rancher/k3s/data/current/bin/runc",
		"/usr/bin/runc",
		"/usr/local/bin/runc",
	}
	if !reflect.DeepEqual(DefaultRealRuncCandidates, want) {
		t.Fatalf("DefaultRealRuncCandidates = %v, want %v", DefaultRealRuncCandidates, want)
	}
}

func TestResolveConfigSymlinkToValidRunc(t *testing.T) {
	root := t.TempDir()
	realRunc := writeTestFile(t, root, "real-runc", "x", 0o755)
	link := filepath.Join(root, "runc-link")
	if err := os.Symlink(realRunc, link); err != nil {
		t.Fatal(err)
	}
	cfg := writeTestFile(t, root, "runc.json",
		`{"realRunc":`+mustJSONString(t, link)+`}`, 0o644)
	self := writeTestFile(t, root, "self", "x", 0o755)
	got, err := resolveRealRunc(resolveOptions{configPath: cfg, selfPath: self})
	if err != nil {
		t.Fatalf("resolveRealRunc: %v", err)
	}
	if got != link {
		t.Fatalf("got %q, want %q", got, link)
	}
}
