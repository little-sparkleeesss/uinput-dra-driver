package testapp

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// EventNode describes one /sys/class/input/eventN device.
type EventNode struct {
	EventName string // "event0"
	Index     int    // numeric N, -1 if unknown
	DevPath   string // sysfs path of the class directory entry
	DeviceDir string // resolved sysfs device directory (inputN)
	InputName string // "inputN" (basename of DeviceDir) when determinable
	Name      string // device name from sysfs name file / uevent
	Uniq      string
	Phys      string
	Major     int // -1 if unknown
	Minor     int // -1 if unknown
}

// EventIdentity is the snapshot identity used to distinguish newly created
// event nodes from pre-existing ones with the same device name.
type EventIdentity struct {
	Name      string
	Uniq      string
	Phys      string
	InputName string
	DeviceDir string
	Major     int
	Minor     int
}

func (n EventNode) identity() EventIdentity {
	return EventIdentity{
		Name:      n.Name,
		Uniq:      n.Uniq,
		Phys:      n.Phys,
		InputName: n.InputName,
		DeviceDir: n.DeviceDir,
		Major:     n.Major,
		Minor:     n.Minor,
	}
}

// EventSnapshot maps eventN to the identity observed before a device was
// created.
type EventSnapshot map[string]EventIdentity

// Discovery errors.
var (
	ErrSysfsUnavailable = errors.New("sysfs input class 不可读")
	ErrDiscoveryTimeout = errors.New("等待 evdev 节点超时")
)

func readTrimmedFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(data), " \t\r\n\x00"), nil
}

func parseEventName(name string) (int, bool) {
	if !strings.HasPrefix(name, "event") {
		return -1, false
	}
	rest := name[len("event"):]
	if rest == "" {
		return -1, false
	}
	for _, c := range rest {
		if c < '0' || c > '9' {
			return -1, false
		}
	}
	idx, err := strconv.Atoi(rest)
	if err != nil || idx < 0 {
		return -1, false
	}
	return idx, true
}

// parseUeventFile extracts NAME/MAJOR/MINOR/UNIQ/PHYS from a sysfs uevent
// file used as a fallback when dedicated sysfs attribute files are missing.
func parseUeventFile(path string) map[string]string {
	out := map[string]string{}
	data, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimRight(line, "\r")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
			v = v[1 : len(v)-1]
		}
		out[k] = v
	}
	return out
}

// resolveDeviceDir resolves <eventDir>/device (following sysfs symlinks when
// possible, falling back to raw readlink data when the target is not
// accessible). It returns the resolved device directory path (best effort)
// and the inputN basename when it can be determined.
func resolveDeviceDir(eventDir string) (deviceDir, inputName string) {
	deviceLink := filepath.Join(eventDir, "device")
	if resolved, err := filepath.EvalSymlinks(deviceLink); err == nil {
		base := filepath.Base(resolved)
		if base != "" && base != "." && base != "/" && base != "device" {
			return resolved, base
		}
		// Plain directory layout (e.g. tests): maybe eventDir itself is a
		// symlink into .../inputN/eventN.
		if evResolved, err2 := filepath.EvalSymlinks(eventDir); err2 == nil {
			if parent := filepath.Base(filepath.Dir(evResolved)); strings.HasPrefix(parent, "input") && parent != "input" {
				return resolved, parent
			}
		}
		return resolved, ""
	}
	// EvalSymlinks failed (target missing/unreadable). Use raw symlink text.
	if target, err := os.Readlink(deviceLink); err == nil {
		raw := filepath.Clean(filepath.Join(eventDir, target))
		if base := filepath.Base(raw); base != "" && base != "." && base != "/" && base != "device" {
			return raw, base
		}
	}
	if target, err := os.Readlink(eventDir); err == nil {
		rawEvent := filepath.Clean(filepath.Join(filepath.Dir(eventDir), target))
		if parent := filepath.Base(filepath.Dir(rawEvent)); strings.HasPrefix(parent, "input") && parent != "input" {
			return "", parent
		}
	}
	return "", ""
}

func parseDevString(s string) (int, int, bool) {
	majStr, minStr, ok := strings.Cut(strings.TrimSpace(s), ":")
	if !ok {
		return -1, -1, false
	}
	maj, err1 := strconv.Atoi(majStr)
	min, err2 := strconv.Atoi(minStr)
	if err1 != nil || err2 != nil || maj < 0 || min < 0 {
		return -1, -1, false
	}
	return maj, min, true
}

func readEventNode(root, eventName string, idx int) EventNode {
	eventDir := filepath.Join(root, "class", "input", eventName)
	n := EventNode{
		EventName: eventName,
		Index:     idx,
		DevPath:   eventDir,
		Major:     -1,
		Minor:     -1,
	}
	uevent := parseUeventFile(filepath.Join(eventDir, "uevent"))

	// Name: device/name, then uevent NAME=.
	if s, err := readTrimmedFile(filepath.Join(eventDir, "device", "name")); err == nil {
		n.Name = s
	} else if v, ok := uevent["NAME"]; ok {
		n.Name = v
	}

	// Uniq / phys: device/uniq, device/phys, then uevent fallback.
	if s, err := readTrimmedFile(filepath.Join(eventDir, "device", "uniq")); err == nil {
		n.Uniq = s
	} else if v, ok := uevent["UNIQ"]; ok {
		n.Uniq = v
	}
	if s, err := readTrimmedFile(filepath.Join(eventDir, "device", "phys")); err == nil {
		n.Phys = s
	} else if v, ok := uevent["PHYS"]; ok {
		n.Phys = v
	}

	// dev file: major:minor, fallback to uevent MAJOR/MINOR.
	if s, err := readTrimmedFile(filepath.Join(eventDir, "dev")); err == nil {
		if maj, min, ok := parseDevString(s); ok {
			n.Major, n.Minor = maj, min
		}
	}
	if (n.Major < 0 || n.Minor < 0) && uevent["MAJOR"] != "" && uevent["MINOR"] != "" {
		maj, err1 := strconv.Atoi(uevent["MAJOR"])
		min, err2 := strconv.Atoi(uevent["MINOR"])
		if err1 == nil && err2 == nil {
			n.Major, n.Minor = maj, min
		}
	}

	n.DeviceDir, n.InputName = resolveDeviceDir(eventDir)
	return n
}

// ListEventNodes enumerates /sys/class/input/event* under root (default
// /sys). Non-event entries (inputN, mouseN, jsN, mice) are ignored.
func ListEventNodes(root string) ([]EventNode, error) {
	if root == "" {
		root = "/sys"
	}
	classDir := filepath.Join(root, "class", "input")
	entries, err := os.ReadDir(classDir)
	if err != nil {
		return nil, err
	}
	nodes := make([]EventNode, 0, len(entries))
	for _, e := range entries {
		idx, ok := parseEventName(e.Name())
		if !ok {
			continue
		}
		nodes = append(nodes, readEventNode(root, e.Name(), idx))
	}
	sort.SliceStable(nodes, func(i, j int) bool {
		if nodes[i].Index != nodes[j].Index {
			return nodes[i].Index < nodes[j].Index
		}
		return nodes[i].EventName < nodes[j].EventName
	})
	return nodes, nil
}

// GetEventSnapshot records the current event nodes so that a subsequently
// created device can be identified even when name/vendor/product collide with
// pre-existing devices.
func GetEventSnapshot(root string) (EventSnapshot, error) {
	nodes, err := ListEventNodes(root)
	if err != nil {
		return nil, err
	}
	snap := make(EventSnapshot, len(nodes))
	for _, n := range nodes {
		snap[n.EventName] = n.identity()
	}
	return snap, nil
}

// isNewEvent reports whether n differs from the snapshot entry for the same
// event name (or did not exist in the snapshot).
func isNewEvent(n EventNode, before EventSnapshot) bool {
	if before == nil {
		return true
	}
	id, ok := before[n.EventName]
	if !ok {
		return true
	}
	return id != n.identity()
}

// hidNameSuffixes are suffixes the kernel's hid-input may append to an input
// device name when a HID device exposes multiple application collections
// (HID_QUIRK_INPUT_PER_APP). Our descriptors have a single collection, but
// matching tolerates the suffix for robustness.
var hidNameSuffixes = []string{
	"Keyboard", "Keypad", "Mouse", "Touchscreen", "Touchpad", "Gamepad",
	"Joystick", "Pointer", "Stylus", "Pen", "System Control",
	"Consumer Control",
}

// NameMatches reports whether actual (sysfs device/name) identifies want.
// It accepts an exact match or want + " " + known HID suffix.
func NameMatches(actual, want string) bool {
	if actual == want {
		return true
	}
	if !strings.HasPrefix(actual, want) {
		return false
	}
	suffix := actual[len(want):]
	if !strings.HasPrefix(suffix, " ") {
		return false
	}
	suffix = strings.TrimPrefix(suffix, " ")
	for _, s := range hidNameSuffixes {
		if suffix == s {
			return true
		}
	}
	return false
}

func scoreCandidate(n EventNode, wantName, wantUniq, wantPhys string) int {
	score := 0
	if wantName != "" {
		if n.Name == wantName {
			score += 8
		} else if NameMatches(n.Name, wantName) {
			score += 2
		}
	}
	if wantUniq != "" && n.Uniq == wantUniq {
		score += 4
	}
	if wantPhys != "" && n.Phys == wantPhys {
		score += 2
	}
	return score
}

func pickCandidate(cands []EventNode, wantName, wantUniq, wantPhys string) (EventNode, bool) {
	if len(cands) == 0 {
		return EventNode{}, false
	}
	sort.SliceStable(cands, func(i, j int) bool {
		si := scoreCandidate(cands[i], wantName, wantUniq, wantPhys)
		sj := scoreCandidate(cands[j], wantName, wantUniq, wantPhys)
		if si != sj {
			return si > sj
		}
		return cands[i].Index < cands[j].Index
	})
	return cands[0], true
}

func matchEventNode(nodes []EventNode, opts DiscoverOptions) (EventNode, bool) {
	if opts.InputName != "" {
		for _, n := range nodes {
			if n.InputName == opts.InputName {
				return n, true
			}
		}
	}
	cands := make([]EventNode, 0, len(nodes))
	for _, n := range nodes {
		if opts.Before != nil && !isNewEvent(n, *opts.Before) {
			continue
		}
		if opts.Name != "" && !NameMatches(n.Name, opts.Name) {
			continue
		}
		cands = append(cands, n)
	}
	return pickCandidate(cands, opts.Name, opts.Uniq, opts.Phys)
}

func anyNodeMetadataReadable(nodes []EventNode) bool {
	for _, n := range nodes {
		// Device name (from device/name or uevent) or the dev attribute must
		// be readable; raw symlink targets alone are not enough to identify a
		// newly created UHID device reliably.
		if n.Name != "" || n.Major >= 0 {
			return true
		}
	}
	return false
}

// DiscoverOptions controls DiscoverEventNode.
type DiscoverOptions struct {
	SysfsRoot    string         // default /sys
	InputName    string         // exact "inputN" from UI_GET_SYSNAME (uinput)
	Name         string         // device name (exact or HID-suffixed)
	Uniq         string         // preferred uniq metadata
	Phys         string         // preferred phys metadata
	Before       *EventSnapshot // snapshot taken before creation; nil disables new-only filtering
	Timeout      time.Duration  // default 5s
	PollInterval time.Duration  // default 50ms
	ZeroGrace    time.Duration  // default 300ms for an empty event list
}

// DiscoverEventNode polls /sys/class/input until the device created by the
// caller appears as an evdev node.
func DiscoverEventNode(opts DiscoverOptions) (EventNode, error) {
	root := opts.SysfsRoot
	if root == "" {
		root = "/sys"
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	poll := opts.PollInterval
	if poll <= 0 {
		poll = 50 * time.Millisecond
	}
	zeroGrace := opts.ZeroGrace
	if zeroGrace <= 0 {
		zeroGrace = 300 * time.Millisecond
	}
	deadline := time.Now().Add(timeout)
	var zeroSince time.Time
	for {
		nodes, err := ListEventNodes(root)
		if err != nil {
			return EventNode{}, fmt.Errorf("%w: %v", ErrSysfsUnavailable, err)
		}
		if len(nodes) == 0 {
			if zeroSince.IsZero() {
				zeroSince = time.Now()
			}
			if time.Since(zeroSince) >= zeroGrace {
				return EventNode{}, fmt.Errorf("%w：%s/class/input 下没有 event 节点", ErrSysfsUnavailable, root)
			}
		} else if !anyNodeMetadataReadable(nodes) {
			// Event entries exist but none of their metadata files are
			// readable (e.g. /sys partially masked). Treat as unavailable.
			if zeroSince.IsZero() {
				zeroSince = time.Now()
			}
			if time.Since(zeroSince) >= zeroGrace {
				return EventNode{}, fmt.Errorf("%w：无法读取 %s/class/input 下的 event 元数据", ErrSysfsUnavailable, root)
			}
		} else {
			zeroSince = time.Time{}
			if n, ok := matchEventNode(nodes, opts); ok {
				return n, nil
			}
		}
		now := time.Now()
		if !now.Before(deadline) {
			return EventNode{}, fmt.Errorf("%w: name %q", ErrDiscoveryTimeout, opts.Name)
		}
		sleep := poll
		if rem := deadline.Sub(now); sleep > rem {
			sleep = rem
		}
		if sleep <= 0 {
			sleep = time.Millisecond
		}
		time.Sleep(sleep)
	}
}

// EventNodePath returns the /dev/input path for an event node.
func EventNodePath(devInputDir, eventName string) string {
	if devInputDir == "" {
		devInputDir = "/dev/input"
	}
	return filepath.Join(devInputDir, eventName)
}

// ParseDevFile parses a "major:minor" string as found in /sys/class/input/
// eventN/dev.
func ParseDevFile(s string) (major, minor int, ok bool) {
	return parseDevString(s)
}
