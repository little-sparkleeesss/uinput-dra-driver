package plugin

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

const (
	// StateFileName is the plugin's persistent state file name in StateDir.
	StateFileName = "plugin-state.json"
	// StateLockFileName is the flock file used to serialize state updates.
	StateLockFileName = "plugin-state.lock"
	// StateVersion is the schema version of plugin-state.json.
	StateVersion = 1
	// DefaultBootIDPath is the kernel boot ID file used to detect node reboots.
	DefaultBootIDPath = "/proc/sys/kernel/random/boot_id"
)

// State is persisted in plugin-state.json.
type State struct {
	BootID  string                 `json:"bootID"`
	Version int                    `json:"version"`
	Claims  map[string]*ClaimState `json:"claims"`
	Pods    map[string]*PodState   `json:"pods"`
}

// ClaimState records one prepared ResourceClaim and the local Pod UIDs for
// which it is registered with the agent.
type ClaimState struct {
	Namespace string   `json:"namespace"`
	Name      string   `json:"name"`
	Pods      []string `json:"pods"`
	CreatedAt string   `json:"createdAt"`
}

// PodState records all claims currently registered for one Pod UID.
type PodState struct {
	Claims []string `json:"claims"`
}

func newState(bootID string) *State {
	st := &State{
		BootID:  bootID,
		Version: StateVersion,
		Claims:  map[string]*ClaimState{},
		Pods:    map[string]*PodState{},
	}
	return st
}

func (s *State) normalize() {
	if s.Claims == nil {
		s.Claims = map[string]*ClaimState{}
	}
	for uid, claim := range s.Claims {
		if claim == nil {
			delete(s.Claims, uid)
			continue
		}
		claim.Pods = sortedUniqueStrings(claim.Pods)
	}
	s.rebuildPods()
}

// rebuildPods recomputes the Pods index from the authoritative Claims map.
func (s *State) rebuildPods() {
	podClaims := make(map[string][]string)
	for claimUID, claim := range s.Claims {
		if claim == nil {
			continue
		}
		for _, podUID := range claim.Pods {
			if podUID == "" {
				continue
			}
			podClaims[podUID] = append(podClaims[podUID], claimUID)
		}
	}
	pods := make(map[string]*PodState, len(podClaims))
	for podUID, claims := range podClaims {
		pods[podUID] = &PodState{Claims: sortedUniqueStrings(claims)}
	}
	s.Pods = pods
}

func (s *State) setClaim(claimUID string, claim *ClaimState) {
	claim.Pods = sortedUniqueStrings(claim.Pods)
	s.Claims[claimUID] = claim
	s.rebuildPods()
}

func (s *State) deleteClaim(claimUID string) {
	delete(s.Claims, claimUID)
	s.rebuildPods()
}

func sortedUniqueStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, v := range in {
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

func stateFilePath(stateDir string) string {
	return filepath.Join(stateDir, StateFileName)
}

func readBootID(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("读取 boot ID %s 失败：%w", path, err)
	}
	id := strings.TrimSpace(string(data))
	if id == "" {
		return "", fmt.Errorf("boot ID 文件 %s 为空", path)
	}
	return id, nil
}

// readStateFile loads plugin-state.json. A missing file is reported as
// exists=false without error.
func readStateFile(path string) (*State, bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("读取状态文件 %s 失败：%w", path, err)
	}
	var st State
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, false, fmt.Errorf("解码状态文件 %s 失败：%w", path, err)
	}
	if st.Version != StateVersion {
		return nil, false, fmt.Errorf("状态文件 %s 的版本 %d 不受支持（期望 %d）", path, st.Version, StateVersion)
	}
	st.normalize()
	return &st, true, nil
}

func writeStateFile(path string, st *State) error {
	st.Version = StateVersion
	st.normalize()
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("编码状态失败：%w", err)
	}
	data = append(data, '\n')
	if err := writeFileAtomic(path, data, 0o600); err != nil {
		return fmt.Errorf("写入状态文件 %s 失败：%w", path, err)
	}
	return nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	if err := syncDir(dir); err != nil {
		return err
	}
	return nil
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

type stateLock struct {
	file *os.File
}

func acquireStateLock(stateDir string) (*stateLock, error) {
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建状态目录 %s 失败：%w", stateDir, err)
	}
	path := filepath.Join(stateDir, StateLockFileName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("打开状态锁 %s 失败：%w", path, err)
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if err == nil {
			break
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		_ = f.Close()
		return nil, fmt.Errorf("锁定状态 %s 失败：%w", path, err)
	}
	return &stateLock{file: f}, nil
}

func (l *stateLock) release() error {
	if l == nil || l.file == nil {
		return nil
	}
	unlockErr := syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	closeErr := l.file.Close()
	l.file = nil
	if unlockErr != nil {
		unlockErr = fmt.Errorf("解锁状态失败：%w", unlockErr)
	}
	if closeErr != nil {
		closeErr = fmt.Errorf("关闭状态锁失败：%w", closeErr)
	}
	return errors.Join(unlockErr, closeErr)
}

func (p *Plugin) lockState() (*stateLock, error) {
	return acquireStateLock(p.cfg.StateDir)
}

// loadStateLocked loads state while the state lock is held. It validates that
// the state belongs to the current node boot and returns an empty state when
// the file does not exist.
func (p *Plugin) loadStateLocked() (*State, bool, error) {
	path := stateFilePath(p.cfg.StateDir)
	st, exists, err := readStateFile(path)
	if err != nil {
		return nil, false, err
	}
	if !exists {
		return newState(p.bootID), false, nil
	}
	if st.BootID != p.bootID {
		return nil, false, fmt.Errorf("状态文件 %s 的 boot ID %q 与当前 boot ID %q 不一致", path, st.BootID, p.bootID)
	}
	return st, true, nil
}

func (p *Plugin) writeStateLocked(st *State) error {
	st.BootID = p.bootID
	return writeStateFile(stateFilePath(p.cfg.StateDir), st)
}

func nowRFC3339() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}
