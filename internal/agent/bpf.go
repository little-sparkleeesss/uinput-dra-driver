package agent

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/btf"
	"github.com/cilium/ebpf/link"
	"k8s.io/klog/v2"

	"uinput-dra-driver/internal/agent/assets"
	"uinput-dra-driver/internal/agentapi"
)

// AttachedLink is one active BPF link owned (and pinned) by this agent.
type AttachedLink struct {
	Name      string
	Link      link.Link
	PinPath   string
	Gen       string
	ProgramID uint32
	LinkID    uint32
}

// BPFManager owns pinned maps, programs and links and their handoff.
type BPFManager struct {
	cfg Config

	spec  *ebpf.CollectionSpec
	maps  map[string]*ebpf.Map
	coll  *ebpf.Collection
	progs map[string]*ebpf.Program
	links map[string]*AttachedLink

	mapsDir  string
	linksDir string
	gen      string

	mu sync.RWMutex

	initialized bool
	sweepDone   bool
	sweepCount  int
}

// NewBPFManager creates a manager. No kernel objects are created until Start.
func NewBPFManager(cfg Config) *BPFManager {
	return &BPFManager{cfg: cfg, maps: map[string]*ebpf.Map{}, progs: map[string]*ebpf.Program{}, links: map[string]*AttachedLink{}}
}

func (b *BPFManager) mapPin(name string) string  { return filepath.Join(b.mapsDir, name) }
func (b *BPFManager) linkDir(name string) string { return filepath.Join(b.linksDir, name) }
func (b *BPFManager) linkPin(name, gen string) string {
	return filepath.Join(b.linksDir, name, gen)
}

// Map returns a map handle (nil if not loaded).
func (b *BPFManager) Map(name string) *ebpf.Map {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.maps[name]
}

// StartResult carries information gathered while starting/handing off links.
type StartResult struct {
	OldPinsRemoved int
	SweepInserted  int
	SweepSkipped   bool
}

// Start loads/reuses maps, loads programs, attaches new links, ensures the
// initial sweep happened and then atomically hands over from old pins.
func (b *BPFManager) Start() (*StartResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.initialized {
		return nil, errors.New("BPF 管理器已初始化")
	}

	spec, err := ebpf.LoadCollectionSpecFromReader(bytes.NewReader(assets.BPFObject))
	if err != nil {
		return nil, fmt.Errorf("解析内嵌 BPF 对象失败：%w", err)
	}
	b.spec = spec

	b.mapsDir = filepath.Join(b.cfg.BPFPinDir, "maps")
	b.linksDir = filepath.Join(b.cfg.BPFPinDir, "links")
	if err := os.MkdirAll(b.mapsDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建 bpffs maps 目录失败：%w", err)
	}
	if err := os.MkdirAll(b.linksDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建 bpffs links 目录失败：%w", err)
	}

	// Load kernel BTF explicitly so agent containers do not depend on a
	// specific /sys mount location for CO-RE. CO-RE relocations against
	// types defined in loadable modules (for example struct evdev) need the
	// corresponding split module BTF as an additional relocation target.
	kspec, err := btf.LoadSpec(b.cfg.BTFPath)
	if err != nil {
		return nil, fmt.Errorf("加载内核 BTF %s 失败：%w", b.cfg.BTFPath, err)
	}
	moduleSpecs := loadModuleBTFSpecs(b.cfg.BTFPath, kspec)

	// Create or reuse pinned maps.
	sizes := map[string]uint32{
		"pods":             b.cfg.PodMapSize,
		"hid_creator":      b.cfg.HidMapSize,
		"input_owner":      b.cfg.InputMapSize,
		"minor_owner":      b.cfg.MinorMapSize,
		"minor_last_owner": b.cfg.MinorMapSize,
	}
	replacements := make(map[string]*ebpf.Map, len(spec.Maps))
	newMaps := make([]*ebpf.Map, 0, len(spec.Maps))
	for name, ms := range spec.Maps {
		path := b.mapPin(name)
		if _, statErr := os.Stat(path); statErr == nil {
			m, err := ebpf.LoadPinnedMap(path, nil)
			if err != nil {
				closeMaps(newMaps)
				return nil, fmt.Errorf("加载 pinned map %s 失败：%w", path, err)
			}
			if m.Type() != ms.Type || m.KeySize() != ms.KeySize || m.ValueSize() != ms.ValueSize {
				m.Close()
				closeMaps(newMaps)
				return nil, fmt.Errorf("pinned map %s 不兼容：现有 type=%s key=%d val=%d，期望 type=%s key=%d val=%d（删除 %s 可重新初始化）",
					path, m.Type(), m.KeySize(), m.ValueSize(), ms.Type, ms.KeySize, ms.ValueSize, b.cfg.BPFPinDir)
			}
			replacements[name] = m
			b.maps[name] = m
			continue
		}
		if sz, ok := sizes[name]; ok && sz > 0 {
			ms.MaxEntries = sz
		}
		m, err := ebpf.NewMap(ms)
		if err != nil {
			closeMaps(newMaps)
			return nil, fmt.Errorf("创建 map %s 失败：%w", name, err)
		}
		if err := m.Pin(path); err != nil {
			m.Close()
			closeMaps(newMaps)
			return nil, fmt.Errorf("pin map %s 失败：%w", path, err)
		}
		newMaps = append(newMaps, m)
		replacements[name] = m
		b.maps[name] = m
	}

	// Verify/initialize layout version before attaching anything.
	layoutIdx := uint32(StateLayoutVersion)
	var layoutVer uint64
	if err := b.maps["state"].Lookup(&layoutIdx, &layoutVer); err == nil && layoutVer != 0 && layoutVer != LayoutVersionValue {
		closeMaps(newMaps)
		return nil, fmt.Errorf("BPF 状态布局版本 %d 与 %d 不兼容；请删除 %s", layoutVer, LayoutVersionValue, b.cfg.BPFPinDir)
	}
	one := uint64(1)
	if err := b.maps["state"].Update(&layoutIdx, &one, ebpf.UpdateAny); err != nil {
		closeMaps(newMaps)
		return nil, fmt.Errorf("写入布局版本失败：%w", err)
	}

	// Load programs against the pinned maps.
	coll, err := ebpf.NewCollectionWithOptions(spec, ebpf.CollectionOptions{
		MapReplacements: replacements,
		Programs: ebpf.ProgramOptions{
			KernelTypes:            kspec,
			ExtraRelocationTargets: moduleSpecs,
		},
	})
	if err != nil {
		closeMaps(newMaps)
		return nil, fmt.Errorf("加载 BPF collection 失败：%w", err)
	}
	b.coll = coll
	for _, name := range programNames {
		if p := coll.Programs[name]; p != nil {
			b.progs[name] = p
		} else {
			coll.Close()
			b.coll = nil
			closeMaps(newMaps)
			return nil, fmt.Errorf("BPF 对象缺少程序 %s", name)
		}
	}
	if p := coll.Programs[lsmProgramName]; p != nil {
		b.progs[lsmProgramName] = p
	} else {
		coll.Close()
		b.coll = nil
		closeMaps(newMaps)
		return nil, fmt.Errorf("BPF 对象缺少 LSM 程序 %s", lsmProgramName)
	}

	// Collect existing pins (from previous agent instances) before attaching.
	oldPins, err := b.listExistingPins()
	if err != nil {
		coll.Close()
		b.coll = nil
		closeMaps(newMaps)
		return nil, err
	}
	hadOldLSM := len(oldPins[lsmProgramName]) > 0

	// Attach tracking programs first.
	newAttached := map[string]*AttachedLink{}
	cleanupNew := func() {
		for _, al := range newAttached {
			_ = al.Link.Close()
			_ = os.Remove(al.PinPath)
		}
		// Delete directories we may have left empty.
		for name := range newAttached {
			_ = os.Remove(b.linkDir(name))
		}
	}
	b.gen = fmt.Sprintf("%d-%d", time.Now().UnixNano(), os.Getpid())

	attach := func(name string, lsm bool) error {
		prog := b.progs[name]
		var (
			l   link.Link
			err error
		)
		if lsm {
			l, err = link.AttachLSM(link.LSMOptions{Program: prog})
		} else {
			l, err = link.AttachTracing(link.TracingOptions{Program: prog})
		}
		if err != nil {
			return fmt.Errorf("附加 %s 失败：%w", name, err)
		}
		if err := os.MkdirAll(b.linkDir(name), 0o755); err != nil {
			l.Close()
			return fmt.Errorf("创建 link 目录 %s 失败：%w", name, err)
		}
		pinPath := b.linkPin(name, b.gen)
		if err := l.Pin(pinPath); err != nil {
			l.Close()
			return fmt.Errorf("将 link %s pin 到 %s 失败：%w", name, pinPath, err)
		}
		var progID uint32
		if pi, perr := prog.Info(); perr == nil && pi != nil {
			if id, ok := pi.ID(); ok {
				progID = uint32(id)
			}
		}
		al := &AttachedLink{Name: name, Link: l, PinPath: pinPath, Gen: b.gen, ProgramID: progID}
		if info, ok := l.(interface{ Info() (*link.Info, error) }); ok {
			if li, ierr := info.Info(); ierr == nil && li != nil {
				al.LinkID = uint32(li.ID)
			}
		}
		newAttached[name] = al
		return nil
	}

	for _, name := range programNames {
		if err := attach(name, false); err != nil {
			cleanupNew()
			coll.Close()
			b.coll = nil
			closeMaps(newMaps)
			return nil, err
		}
	}

	// Ensure the ownership table for pre-existing devices is populated before
	// the LSM can deny host opens (fresh boot: LSM not attached yet; upgrade:
	// old LSM is active and sweep state is already done).
	sweepInserted, sweepSkipped, err := b.ensureSweepLocked()
	if err != nil {
		cleanupNew()
		coll.Close()
		b.coll = nil
		closeMaps(newMaps)
		return nil, fmt.Errorf("初始 sweep 失败：%w", err)
	}

	// Attach the new LSM program. If an old one is still pinned, both enforce
	// the same policy from the same maps until the old pins are removed.
	if err := attach(lsmProgramName, true); err != nil {
		cleanupNew()
		coll.Close()
		b.coll = nil
		closeMaps(newMaps)
		return nil, err
	}

	b.links = newAttached

	// Hand over: remove all older pins only after every new link is attached
	// and pinned.
	removed := 0
	for name, pins := range oldPins {
		for _, p := range pins {
			if name == lsmProgramName && !hadOldLSM {
				// no old LSM, nothing special
			}
			if p == b.linkPin(name, b.gen) {
				continue
			}
			if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
				klog.ErrorS(err, "删除旧的 BPF link pin 失败", "pin", p)
				continue
			}
			removed++
			klog.InfoS("已删除上一个 BPF link pin", "program", name, "pin", p)
		}
	}
	// Clean empty dirs of programs that no longer exist in this build.
	if entries, err := os.ReadDir(b.linksDir); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			if _, ok := b.links[e.Name()]; !ok {
				_ = os.Remove(filepath.Join(b.linksDir, e.Name()))
			}
		}
	}

	b.initialized = true
	b.sweepDone = true
	b.sweepCount = sweepInserted
	klog.InfoS("BPF 程序已附加并完成交接", "generation", b.gen, "oldPinsRemoved", removed, "sweepInserted", sweepInserted, "sweepSkipped", sweepSkipped, "hadOldLSM", hadOldLSM)
	return &StartResult{OldPinsRemoved: removed, SweepInserted: sweepInserted, SweepSkipped: sweepSkipped}, nil
}

func closeMaps(ms []*ebpf.Map) {
	for _, m := range ms {
		if m != nil {
			m.Close()
		}
	}
}

// loadModuleBTFSpecs loads split BTF for every loaded kernel module next to
// vmlinux BTF. CO-RE relocations targeting module-defined types (for example
// struct evdev) are poisoned when only vmlinux BTF is supplied as a target.
func loadModuleBTFSpecs(btfPath string, base *btf.Spec) []*btf.Spec {
	dir := filepath.Dir(btfPath)
	baseName := filepath.Base(btfPath)
	entries, err := os.ReadDir(dir)
	if err != nil {
		klog.V(2).InfoS("读取内核模块 BTF 目录失败，仅使用 vmlinux BTF", "dir", dir, "err", err)
		return nil
	}
	specs := make([]*btf.Spec, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || e.Name() == baseName {
			continue
		}
		path := filepath.Join(dir, e.Name())
		spec, err := btf.LoadSplitSpec(path, base)
		if err != nil {
			klog.V(1).InfoS("加载内核模块 BTF 失败，跳过", "module", e.Name(), "err", err)
			continue
		}
		specs = append(specs, spec)
	}
	klog.V(1).InfoS("已加载内核模块 BTF 用于 CO-RE", "dir", dir, "modules", len(specs))
	return specs
}

// listExistingPins returns program name -> existing pin paths under linksDir.
func (b *BPFManager) listExistingPins() (map[string][]string, error) {
	out := map[string][]string{}
	entries, err := os.ReadDir(b.linksDir)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, fmt.Errorf("列出 link pin 失败：%w", err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(b.linksDir, e.Name())
		files, err := os.ReadDir(dir)
		if err != nil {
			return nil, fmt.Errorf("列出 %s 中的 link pin 失败：%w", dir, err)
		}
		for _, f := range files {
			if f.IsDir() {
				continue
			}
			out[e.Name()] = append(out[e.Name()], filepath.Join(dir, f.Name()))
		}
		sort.Strings(out[e.Name()])
	}
	return out, nil
}

// ensureSweepLocked performs the one-time initial Host sweep (protected by
// b.mu). New writes use BPF_NOEXIST so concurrent kprobe records win.
func (b *BPFManager) ensureSweepLocked() (inserted int, skipped bool, err error) {
	doneIdx := uint32(StateSweepDone)
	var done uint64
	if err := b.maps["state"].Lookup(&doneIdx, &done); err != nil {
		return 0, false, fmt.Errorf("查询 sweep 状态失败：%w", err)
	}
	if done == 1 {
		return 0, true, nil
	}

	now := uint64(time.Now().UnixNano())
	insertHost := func(minor uint32, nodeType uint32) error {
		if minor < EvdevLegacyMin || minor > DynamicMinorMax {
			return nil
		}
		isEvdevZone := (minor >= EvdevLegacyMin && minor <= EvdevLegacyMax) ||
			(minor >= DynamicMinorMin && minor <= DynamicMinorMax)
		isDynamicLegacy := nodeType == NodeLegacy && minor >= DynamicMinorMin && minor <= DynamicMinorMax
		if !isEvdevZone && !isDynamicLegacy {
			return nil
		}
		rec := minorOwner{Kind: OwnerHost, NodeType: nodeType, CreatedNS: now}
		err := b.maps["minor_owner"].Update(&minor, &rec, ebpf.UpdateNoExist)
		if err == nil {
			inserted++
			return nil
		}
		if errors.Is(err, ebpf.ErrKeyExist) {
			return nil
		}
		return err
	}

	inputClass := filepath.Join(b.cfg.SysfsRoot, "class/input")
	entries, err := os.ReadDir(inputClass)
	if err != nil {
		return 0, false, fmt.Errorf("读取 %s 失败：%w", inputClass, err)
	}
	for _, e := range entries {
		name := e.Name()
		var nodeType uint32
		switch {
		case strings.HasPrefix(name, "event"):
			nodeType = NodeEvdev
		case strings.HasPrefix(name, "mouse"), strings.HasPrefix(name, "js"), name == "mice":
			nodeType = NodeLegacy
		default:
			continue
		}
		devB, err := os.ReadFile(filepath.Join(inputClass, name, "dev"))
		if err != nil {
			klog.V(2).InfoS("sweep：跳过不可读的设备节点", "entry", name, "err", err)
			continue
		}
		major, minor, ok := parseMajorMinor(strings.TrimSpace(string(devB)))
		if !ok || major != InputMajor {
			continue
		}
		if err := insertHost(minor, nodeType); err != nil {
			return inserted, false, fmt.Errorf("sweep minor %d 失败：%w", minor, err)
		}
	}

	one := uint64(1)
	if err := b.maps["state"].Update(&doneIdx, &one, ebpf.UpdateAny); err != nil {
		return inserted, false, fmt.Errorf("标记 sweep 完成失败：%w", err)
	}
	return inserted, false, nil
}

func parseMajorMinor(s string) (uint32, uint32, bool) {
	majS, minS, ok := strings.Cut(s, ":")
	if !ok {
		return 0, 0, false
	}
	maj, err1 := strconv.ParseUint(strings.TrimSpace(majS), 10, 32)
	min, err2 := strconv.ParseUint(strings.TrimSpace(minS), 10, 32)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return uint32(maj), uint32(min), true
}

// CheckHealth verifies that all pinned objects still exist and are alive.
func (b *BPFManager) CheckHealth() []string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	var problems []string
	if !b.initialized {
		return []string{"BPF 管理器未初始化"}
	}
	for _, name := range mapNames {
		if _, ok := b.maps[name]; !ok {
			problems = append(problems, fmt.Sprintf("map %s 缺失", name))
			continue
		}
		if _, err := os.Stat(b.mapPin(name)); err != nil {
			problems = append(problems, fmt.Sprintf("map pin %s 缺失：%v", b.mapPin(name), err))
		}
	}
	for _, name := range append(append([]string{}, programNames...), lsmProgramName) {
		al, ok := b.links[name]
		if !ok {
			problems = append(problems, fmt.Sprintf("link %s 未附加", name))
			continue
		}
		if _, err := os.Stat(al.PinPath); err != nil {
			problems = append(problems, fmt.Sprintf("link pin %s 缺失（是否被外部卸载？）：%v", al.PinPath, err))
		}
	}
	return problems
}

// LSMReady reports whether the LSM link is attached and pinned.
func (b *BPFManager) LSMReady() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	al, ok := b.links[lsmProgramName]
	if !ok {
		return false
	}
	_, err := os.Stat(al.PinPath)
	return err == nil
}

// LinkStatuses returns API representations of the links.
func (b *BPFManager) LinkStatuses() []agentapi.LinkStatus {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if !b.initialized && len(b.links) == 0 {
		return nil
	}
	names := append(append([]string{}, programNames...), lsmProgramName)
	sort.Strings(names)
	out := make([]agentapi.LinkStatus, 0, len(names))
	for _, name := range names {
		al := b.links[name]
		ls := agentapi.LinkStatus{Name: name}
		if al == nil {
			ls.Error = "未附加"
			out = append(out, ls)
			continue
		}
		ls.Attached = true
		ls.PinPath = al.PinPath
		ls.ProgramID = al.ProgramID
		ls.LinkID = al.LinkID
		if _, err := os.Stat(al.PinPath); err == nil {
			ls.Pinned = true
		} else {
			ls.Error = err.Error()
		}
		out = append(out, ls)
	}
	return out
}

// ReadStats reads the stats array map.
func (b *BPFManager) ReadStats() map[string]uint64 {
	b.mu.RLock()
	m := b.maps["stats"]
	b.mu.RUnlock()
	out := map[string]uint64{}
	if m == nil {
		return out
	}
	for i := 0; i < statCount; i++ {
		k := uint32(i)
		var v uint64
		if err := m.Lookup(&k, &v); err == nil {
			out[statNames[i]] = v
		}
	}
	return out
}

// CountNonHostInputDevices counts live entries in the input_owner map whose
// owner is not Host (Pod, unregistered kubepods container, or unknown). Used
// for the full-mode readiness rule during runtime upgrades: full mode waits
// for pre-existing non-host input devices to unregister before becoming ready.
func (b *BPFManager) CountNonHostInputDevices() (int, error) {
	b.mu.RLock()
	m := b.maps["input_owner"]
	initialized := b.initialized
	b.mu.RUnlock()
	if !initialized || m == nil {
		return 0, errors.New("input_owner map 未加载")
	}
	var key uint64
	var val genOwner
	n := 0
	iter := m.Iterate()
	for iter.Next(&key, &val) {
		if val.Kind != OwnerHost {
			n++
		}
	}
	return n, iter.Err()
}

// Owners returns all ownership records currently in the minor table.
func (b *BPFManager) Owners() ([]agentapi.OwnerRecord, error) {
	b.mu.RLock()
	m := b.maps["minor_owner"]
	b.mu.RUnlock()
	if m == nil {
		return nil, errors.New("minor_owner map 未加载")
	}
	var out []agentapi.OwnerRecord
	var key uint32
	var val minorOwner
	iter := m.Iterate()
	for iter.Next(&key, &val) {
		rec := agentapi.OwnerRecord{
			Minor:           key,
			NodeType:        nodeTypeName(val.NodeType),
			Kind:            kindName(val.Kind),
			CreatorCgroupID: val.CgroupID,
			InputDevPtr:     val.InputDev,
			DevPtr:          val.DevPtr,
			Gen:             val.Gen,
			CreatedNS:       val.CreatedNS,
		}
		if val.Kind == OwnerPod {
			rec.PodUID = FormatPodUID(val.PodUID)
		}
		out = append(out, rec)
	}
	if err := iter.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Minor < out[j].Minor })
	return out, nil
}

// LookupMinor returns the live ownership record for a minor, or nil if absent.
func (b *BPFManager) LookupMinor(minor uint32) (*minorOwner, error) {
	return b.lookupMinorFrom("minor_owner", minor)
}

// LookupMinorLast returns the last recorded owner of a removed minor, or nil
// if absent. It is used by the uevent relay after the live record is deleted.
func (b *BPFManager) LookupMinorLast(minor uint32) (*minorOwner, error) {
	return b.lookupMinorFrom("minor_last_owner", minor)
}

func (b *BPFManager) lookupMinorFrom(mapName string, minor uint32) (*minorOwner, error) {
	b.mu.RLock()
	m := b.maps[mapName]
	b.mu.RUnlock()
	if m == nil {
		return nil, fmt.Errorf("%s map 未加载", mapName)
	}
	var val minorOwner
	if err := m.Lookup(&minor, &val); err != nil {
		if errors.Is(err, ebpf.ErrKeyNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return &val, nil
}

// MapCounts returns current entry counts per map.
func (b *BPFManager) MapCounts() map[string]agentapi.MapStats {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := map[string]agentapi.MapStats{}
	countIter := func(m *ebpf.Map, newKey func() any) int {
		if m == nil {
			return 0
		}
		iter := m.Iterate()
		n := 0
		for {
			k := newKey()
			var dummy [64]byte
			if !iter.Next(k, &dummy) {
				break
			}
			n++
		}
		return n
	}
	_ = countIter
	for _, name := range mapNames {
		m := b.maps[name]
		if m == nil {
			out[name] = agentapi.MapStats{Error: "未加载"}
			continue
		}
		ms := agentapi.MapStats{Max: m.MaxEntries()}
		iter := m.Iterate()
		count := 0
		for {
			switch name {
			case "pods":
				var k podUIDKey
				var v podReg
				if !iter.Next(&k, &v) {
					goto done
				}
			case "hid_creator", "input_owner":
				var k uint64
				var v genOwner
				if !iter.Next(&k, &v) {
					goto done
				}
			case "minor_owner", "minor_last_owner":
				var k uint32
				var v minorOwner
				if !iter.Next(&k, &v) {
					goto done
				}
			default:
				var k uint32
				var v uint64
				if !iter.Next(&k, &v) {
					goto done
				}
			}
			count++
		}
	done:
		if err := iter.Err(); err != nil {
			ms.Error = err.Error()
		}
		ms.Entries = count
		out[name] = ms
	}
	return out
}

// CleanupAllPins removes all pinned maps and links under BPFPinDir. This is an
// explicit administrative operation (agent uninstall), never called on normal
// restart because pinned state must survive agent restarts.
func (b *BPFManager) CleanupAllPins() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, al := range b.links {
		if al != nil && al.Link != nil {
			_ = al.Link.Close()
		}
	}
	b.links = map[string]*AttachedLink{}
	if b.coll != nil {
		b.coll.Close()
		b.coll = nil
	}
	for _, m := range b.maps {
		_ = m.Close()
	}
	b.maps = map[string]*ebpf.Map{}
	b.initialized = false
	return os.RemoveAll(b.cfg.BPFPinDir)
}

// Close releases file descriptors owned by this process. Pinned maps and
// links deliberately remain alive in bpffs for the next agent instance.
func (b *BPFManager) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, al := range b.links {
		if al != nil && al.Link != nil {
			_ = al.Link.Close()
		}
	}
	b.links = map[string]*AttachedLink{}
	if b.coll != nil {
		b.coll.Close()
		b.coll = nil
	}
	for _, m := range b.maps {
		if m != nil {
			m.Close()
		}
	}
	b.maps = map[string]*ebpf.Map{}
	b.initialized = false
}
