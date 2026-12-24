// Package wrapper implements the uinput-dra-runc wrapper around the real runc.
//
// The wrapper passes every invocation through to the real runc unchanged. For
// "create" and "run" subcommands, if the OCI bundle's config.json carries the
// CDI-injected marker environment variable UINPUT_DRA_INPUT=1, the wrapper
// appends the device cgroup allow rules required for a Pod to use
// /dev/uinput, /dev/uhid and dynamically allocated /dev/input/eventN (major
// 13) devices, then atomically rewrites config.json before exec'ing runc.
//
// Any read/parse/write failure on a bundle that needs injection is
// fail-closed: the wrapper exits non-zero without invoking the real runc.
package wrapper

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	// MarkerEnv is the environment variable injected by the CDI device spec.
	MarkerEnv = "UINPUT_DRA_INPUT"
	// MarkerValue is the value that activates device cgroup injection.
	MarkerValue = "1"
	// MarkerEntry is the exact process.env entry that activates injection.
	MarkerEntry = MarkerEnv + "=" + MarkerValue

	// DefaultConfigPath is the host configuration file naming the real runc.
	DefaultConfigPath = "/etc/uinput-dra/runc.json"
	// ConfigPathEnv overrides DefaultConfigPath (used by tests and unusual
	// installations).
	ConfigPathEnv = "UINPUT_DRA_RUNC_CONFIG"

	// ConfigFileName is the OCI bundle configuration file name.
	ConfigFileName = "config.json"
)

// DefaultRealRuncCandidates is the fallback search order used when the
// configuration file does not exist. A PATH lookup for "runc" is attempted
// after these paths, always excluding the wrapper binary itself.
var DefaultRealRuncCandidates = []string{
	"/var/lib/rancher/k3s/data/current/bin/runc",
	"/usr/bin/runc",
	"/usr/local/bin/runc",
}

// Options controls Prepare/Execute. The zero value is suitable for production
// use in cmd/uinput-dra-runc.
type Options struct {
	// ConfigPath overrides ConfigPath() when non-empty.
	ConfigPath string
	// SelfPath is the wrapper's own path, used to avoid resolving to itself.
	// Empty means os.Executable().
	SelfPath string
	// Cwd is the working directory used to resolve a relative or omitted
	// --bundle. Empty means os.Getwd().
	Cwd string
	// LookPath overrides exec.LookPath for the PATH fallback (tests).
	LookPath func(string) (string, error)
	// Exec overrides syscall.Exec (tests).
	Exec func(argv0 string, argv []string, envv []string) error
	// Environ overrides os.Environ() (tests).
	Environ []string
}

// Invocation is the parsed view of a runc command line.
type Invocation struct {
	// Subcommand is the runc subcommand found in args ("" if none).
	Subcommand string
	// Inject is true only for create/run invocations that are not help.
	Inject bool
	// BundleDir is the absolute bundle directory for create/run.
	BundleDir string
	// ConfigPath is BundleDir/config.json for create/run.
	ConfigPath string
}

// Plan is the result of Prepare: the real runc binary and the untouched
// argument list to forward to it.
type Plan struct {
	RealRunc     string
	Args         []string
	Invocation   Invocation
	InjectResult InjectResult
}

// ConfigPath returns the active real-runc configuration path.
func ConfigPath() string {
	if p := os.Getenv(ConfigPathEnv); p != "" {
		return p
	}
	return DefaultConfigPath
}

// globalValueFlags lists runc global options that consume a following value
// argument. See runc main.go app.Flags.
var globalValueFlags = map[string]bool{
	"log":        true,
	"log-format": true,
	"root":       true,
	"rootless":   true,
	"criu":       true,
}

// globalBoolFlags lists known boolean global options. Unknown options before
// the subcommand are treated as boolean so that `--future-flag create` still
// resolves "create" as the subcommand.
var globalBoolFlags = map[string]bool{
	"debug":          true,
	"systemd-cgroup": true,
	"help":           true,
	"h":              true,
	"version":        true,
	"v":              true,
}

// subValueFlags lists create/run options that consume a following value
// argument (so the value is not mistaken for a positional argument). See runc
// create.go and run.go.
var subValueFlags = map[string]bool{
	"bundle":         true,
	"b":              true,
	"console-socket": true,
	"pidfd-socket":   true,
	"pid-file":       true,
	"preserve-fds":   true,
}

// splitFlag parses an argv token as a CLI flag. Both "-name" and "--name" are
// accepted because runc uses urfave/cli v1, which is backed by Go's flag
// package (it accepts one or two leading dashes). "name=value" is split too.
func splitFlag(arg string) (name, value string, hasValue, isFlag bool) {
	if len(arg) < 2 || arg[0] != '-' || arg == "-" || arg == "--" {
		return "", "", false, false
	}
	s := arg[1:]
	if strings.HasPrefix(s, "-") {
		s = s[1:]
	}
	if s == "" || strings.HasPrefix(s, "-") || strings.HasPrefix(s, "=") {
		return "", "", false, false
	}
	if i := strings.IndexByte(s, '='); i >= 0 {
		return s[:i], s[i+1:], true, true
	}
	return s, "", false, true
}

// findSubcommand locates the runc subcommand while skipping global flags.
func findSubcommand(args []string) (int, string, bool) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			if i+1 < len(args) {
				return i + 1, args[i+1], true
			}
			return -1, "", false
		}
		name, _, hasValue, isFlag := splitFlag(arg)
		if !isFlag {
			return i, arg, true
		}
		if globalValueFlags[name] && !hasValue {
			// Consume the option's value token, if present.
			i++
			continue
		}
		_ = globalBoolFlags[name]
		// Unknown flags are treated as boolean: do not consume the next
		// token, so `--unknown create ...` still finds "create".
	}
	return -1, "", false
}

// ParseInvocation extracts the subcommand and, for create/run, the bundle
// directory. args excludes argv[0]. cwd is the process working directory; if
// empty, os.Getwd() is used.
//
// create/run invocations whose arguments contain -h/--help are treated as
// pass-through because runc prints usage without reading config.json.
func ParseInvocation(args []string, cwd string) (Invocation, error) {
	if cwd == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return Invocation{}, fmt.Errorf("获取当前工作目录失败：%w", err)
		}
	}
	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		return Invocation{}, fmt.Errorf("解析工作目录 %q 失败：%w", cwd, err)
	}
	absCwd = filepath.Clean(absCwd)

	idx, sub, ok := findSubcommand(args)
	if !ok {
		return Invocation{}, nil
	}
	inv := Invocation{Subcommand: sub}
	if sub != "create" && sub != "run" {
		return inv, nil
	}

	subArgs := args[idx+1:]
	bundleSet := false
	bundleVal := ""
	for i := 0; i < len(subArgs); i++ {
		arg := subArgs[i]
		if arg == "--" {
			break
		}
		name, val, hasValue, isFlag := splitFlag(arg)
		if !isFlag {
			// First positional argument is the container ID; runc's flag
			// parser (Go flag) stops here.
			break
		}
		if name == "help" || name == "h" {
			// runc prints subcommand help without loading config.json.
			return inv, nil
		}
		if name == "bundle" || name == "b" {
			if hasValue {
				bundleVal = val
			} else {
				if i+1 >= len(subArgs) {
					return Invocation{}, fmt.Errorf("runc %s：--bundle 需要一个参数值", sub)
				}
				bundleVal = subArgs[i+1]
				i++
			}
			bundleSet = true
			continue
		}
		if subValueFlags[name] && !hasValue {
			// Skip this flag's value token.
			if i+1 < len(subArgs) {
				i++
			}
			continue
		}
		// Boolean flag or --flag=value; nothing to consume.
	}

	bundleDir := absCwd
	if bundleSet && bundleVal != "" {
		if filepath.IsAbs(bundleVal) {
			bundleDir = filepath.Clean(bundleVal)
		} else {
			bundleDir = filepath.Clean(filepath.Join(absCwd, bundleVal))
		}
	}
	inv.Inject = true
	inv.BundleDir = bundleDir
	inv.ConfigPath = filepath.Join(bundleDir, ConfigFileName)
	return inv, nil
}

// Prepare resolves the real runc and, for marked create/run invocations,
// injects device cgroup rules into the bundle config.json. It does not exec.
func Prepare(args []string, opts *Options) (*Plan, error) {
	var o Options
	if opts != nil {
		o = *opts
	}

	cfgPath := o.ConfigPath
	if cfgPath == "" {
		cfgPath = ConfigPath()
	}
	selfPath := o.SelfPath
	if selfPath == "" {
		if p, err := os.Executable(); err == nil {
			selfPath = p
		}
	} else if abs, err := filepath.Abs(selfPath); err == nil {
		selfPath = abs
	}

	realRunc, err := resolveRealRunc(resolveOptions{
		configPath: cfgPath,
		selfPath:   selfPath,
		candidates: DefaultRealRuncCandidates,
		lookPath:   o.LookPath,
	})
	if err != nil {
		return nil, err
	}

	inv, err := ParseInvocation(args, o.Cwd)
	if err != nil {
		return nil, err
	}

	plan := &Plan{
		RealRunc:   realRunc,
		Args:       append([]string(nil), args...),
		Invocation: inv,
	}
	if !inv.Inject {
		return plan, nil
	}

	res, err := ProcessConfigFile(inv.ConfigPath)
	if err != nil {
		return nil, fmt.Errorf("uinput-dra 故障关闭：%w", err)
	}
	plan.InjectResult = res
	return plan, nil
}

// Execute prepares the invocation and replaces the current process with the
// real runc via syscall.Exec (or Options.Exec in tests). It only returns on
// error.
func Execute(args []string, opts *Options) error {
	var o Options
	if opts != nil {
		o = *opts
	}
	plan, err := Prepare(args, &o)
	if err != nil {
		return err
	}

	argv := make([]string, 0, len(plan.Args)+1)
	argv = append(argv, plan.RealRunc)
	argv = append(argv, plan.Args...)

	env := o.Environ
	if env == nil {
		env = os.Environ()
	}
	execFn := o.Exec
	if execFn == nil {
		execFn = func(argv0 string, argv []string, envv []string) error {
			return syscall.Exec(argv0, argv, envv)
		}
	}
	if err := execFn(plan.RealRunc, argv, env); err != nil {
		return fmt.Errorf("执行真实 runc %s 失败：%w", plan.RealRunc, err)
	}
	return nil
}

// ResolveRealRunc resolves the real runc path using the default candidate
// list. configPath empty selects ConfigPath(); selfPath empty selects
// os.Executable().
func ResolveRealRunc(configPath, selfPath string) (string, error) {
	if configPath == "" {
		configPath = ConfigPath()
	}
	if selfPath == "" {
		if p, err := os.Executable(); err == nil {
			selfPath = p
		}
	}
	return resolveRealRunc(resolveOptions{
		configPath: configPath,
		selfPath:   selfPath,
		candidates: DefaultRealRuncCandidates,
		lookPath:   exec.LookPath,
	})
}

// resolveOptions is the testable form of real runc resolution.
type resolveOptions struct {
	configPath string
	selfPath   string
	candidates []string
	lookPath   func(string) (string, error)
}
