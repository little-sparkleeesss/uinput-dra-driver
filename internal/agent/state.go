package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/cilium/ebpf"
	"golang.org/x/sys/unix"
	"k8s.io/klog/v2"

	"uinput-dra-driver/internal/agentapi"
)

const stateVersion = 1

// PodState is the persisted set of claims registered for one pod UID.
type PodState struct {
	Claims []string `json:"claims"`
}

// AgentState is persisted to agent-state.json in the shared state dir.
type AgentState struct {
	BootID  string               `json:"bootID"`
	Version int                  `json:"version"`
	Pods    map[string]*PodState `json:"pods"`
}

// StateStore owns the (podUID, claimUID) registration reference counts and
// mirrors the set of registered pod UIDs into the BPF pods map.
type StateStore struct {
	stateDir string
	path     string
	lockPath string
	bootID   string

	mu   sync.Mutex
	pods *ebpf.Map
}

// OpenStateStore loads (or initializes) the persistent state. If pods is not
// nil, the BPF pods map is reconciled to match the loaded state.
func OpenStateStore(stateDir, bootID string, pods *ebpf.Map) (*StateStore, error) {
	if err := os.MkdirAll(stateDir, 0o750); err != nil {
		return nil, err
	}
	s := &StateStore{
		stateDir: stateDir,
		path:     filepath.Join(stateDir, "agent-state.json"),
		lockPath: filepath.Join(stateDir, "agent-state.lock"),
		bootID:   bootID,
		pods:     pods,
	}
	if err := s.withLockedState(func(st *AgentState, _ bool) error { return nil }); err != nil {
		return nil, err
	}
	if err := s.ReconcileMap(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *StateStore) withLockedState(fn func(st *AgentState, dirty bool) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	lf, err := os.OpenFile(s.lockPath, os.O_CREATE|os.O_RDWR, 0o640)
	if err != nil {
		return err
	}
	defer lf.Close()
	if err := unix.Flock(int(lf.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	defer unix.Flock(int(lf.Fd()), unix.LOCK_UN)

	st, err := s.loadFile()
	if err != nil {
		return err
	}
	dirty := false
	if st.BootID != s.bootID {
		st = &AgentState{BootID: s.bootID, Version: stateVersion, Pods: map[string]*PodState{}}
		dirty = true
	}
	if st.Pods == nil {
		st.Pods = map[string]*PodState{}
	}
	orig, _ := json.Marshal(st)
	if err := fn(st, dirty); err != nil {
		return err
	}
	now, _ := json.Marshal(st)
	if dirty || string(orig) != string(now) {
		if err := s.saveFile(st); err != nil {
			return err
		}
	}
	return nil
}

func (s *StateStore) loadFile() (*AgentState, error) {
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return &AgentState{BootID: s.bootID, Version: stateVersion, Pods: map[string]*PodState{}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取状态失败：%w", err)
	}
	var st AgentState
	if err := json.Unmarshal(b, &st); err != nil {
		return s.quarantineCorruptFile(fmt.Errorf("解析状态文件 %s 失败：%w", s.path, err))
	}
	if st.Version != stateVersion {
		return s.quarantineCorruptFile(fmt.Errorf("状态文件 %s 的版本 %d 不受支持（期望 %d）", s.path, st.Version, stateVersion))
	}
	if st.Pods == nil {
		st.Pods = map[string]*PodState{}
	}
	return &st, nil
}

// quarantineCorruptFile moves an unreadable or unsupported state file aside
// and starts from an empty state. The plugin's reconcile loop re-registers the
// missing (pod, claim) pairs, so the BPF pods map is rebuilt without operator
// intervention while the original file is kept for diagnosis.
func (s *StateStore) quarantineCorruptFile(cause error) (*AgentState, error) {
	backup := fmt.Sprintf("%s.corrupt-%s", s.path, time.Now().UTC().Format("20060102T150405.000000000Z"))
	if err := os.Rename(s.path, backup); err != nil {
		return nil, fmt.Errorf("%w；隔离损坏状态文件到 %s 失败：%v", cause, backup, err)
	}
	klog.ErrorS(cause, "agent 状态文件损坏；已隔离并重建为空状态", "path", s.path, "backup", backup)
	return &AgentState{BootID: s.bootID, Version: stateVersion, Pods: map[string]*PodState{}}, nil
}

func (s *StateStore) saveFile(st *AgentState) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp, err := os.CreateTemp(s.stateDir, ".agent-state-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { tmp.Close(); os.Remove(tmpName) }
	if err := tmp.Chmod(0o640); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

func (s *StateStore) setPodMap(podBin [16]byte, present bool) error {
	if s.pods == nil {
		if present {
			return errors.New("BPF pods map 未加载")
		}
		return nil
	}
	key := podUIDKey(podBin)
	if present {
		v := podReg{Present: 1}
		if err := s.pods.Update(&key, &v, ebpf.UpdateAny); err != nil {
			return fmt.Errorf("更新 BPF pods map 失败：%w", err)
		}
		return nil
	}
	if err := s.pods.Delete(&key); err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
		return fmt.Errorf("从 BPF pods map 删除失败：%w", err)
	}
	return nil
}

func sortedClaims(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for c := range m {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// Register adds (podUID, claimUID). Idempotent. The BPF map is updated
// synchronously before returning success.
func (s *StateStore) Register(podUID, claimUID string) (*agentapi.RegisterResponse, error) {
	podBin, canon, err := ParsePodUID(podUID)
	if err != nil {
		return nil, fmt.Errorf("无效的 podUID %q：%w", podUID, err)
	}
	if claimUID == "" || len(claimUID) > 128 {
		return nil, fmt.Errorf("无效的 claimUID %q", claimUID)
	}
	resp := &agentapi.RegisterResponse{PodUID: canon, ClaimUID: claimUID}
	err = s.withLockedState(func(st *AgentState, dirty bool) error {
		ps := st.Pods[canon]
		if ps == nil {
			ps = &PodState{}
			st.Pods[canon] = ps
		}
		set := make(map[string]bool, len(ps.Claims)+1)
		for _, c := range ps.Claims {
			set[c] = true
		}
		_, existed := set[claimUID]
		set[claimUID] = true
		ps.Claims = sortedClaims(set)
		if !existed {
			if err := s.setPodMap(podBin, true); err != nil {
				// Roll back in-memory mutation; caller gets error, state file
				// is not written because fn returns error.
				if len(set) == 1 {
					delete(st.Pods, canon)
				} else {
					delete(set, claimUID)
					ps.Claims = sortedClaims(set)
				}
				return err
			}
		} else {
			// Ensure the map entry exists (e.g. after state restore or manual tamper).
			if err := s.setPodMap(podBin, true); err != nil {
				return err
			}
		}
		resp.Claims = append([]string(nil), ps.Claims...)
		resp.Registered = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	return resp, nil
}

// Unregister removes (podUID, claimUID). Idempotent.
func (s *StateStore) Unregister(podUID, claimUID string) (*agentapi.UnregisterResponse, error) {
	podBin, canon, err := ParsePodUID(podUID)
	if err != nil {
		return nil, fmt.Errorf("无效的 podUID %q：%w", podUID, err)
	}
	resp := &agentapi.UnregisterResponse{PodUID: canon, ClaimUID: claimUID}
	err = s.withLockedState(func(st *AgentState, dirty bool) error {
		ps := st.Pods[canon]
		if ps == nil {
			resp.Registered = false
			return nil
		}
		set := make(map[string]bool, len(ps.Claims))
		for _, c := range ps.Claims {
			if c != claimUID {
				set[c] = true
			}
		}
		if len(set) == 0 {
			delete(st.Pods, canon)
			if err := s.setPodMap(podBin, false); err != nil {
				st.Pods[canon] = ps
				return err
			}
			resp.Registered = false
			resp.Claims = nil
			return nil
		}
		ps.Claims = sortedClaims(set)
		resp.Registered = true
		resp.Claims = append([]string(nil), ps.Claims...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return resp, nil
}

// RegisteredPods returns podUID -> claims.
func (s *StateStore) RegisteredPods() map[string][]string {
	out := map[string][]string{}
	_ = s.withLockedState(func(st *AgentState, _ bool) error {
		for pod, ps := range st.Pods {
			if len(ps.Claims) == 0 {
				continue
			}
			out[pod] = append([]string(nil), ps.Claims...)
		}
		return nil
	})
	return out
}

// ReconcileMap makes the BPF pods map contain exactly the pods from the
// persisted state and nothing else.
func (s *StateStore) ReconcileMap() error {
	if s.pods == nil {
		return nil
	}
	var want map[string]bool
	if err := s.withLockedState(func(st *AgentState, _ bool) error {
		want = make(map[string]bool, len(st.Pods))
		for pod := range st.Pods {
			want[pod] = true
		}
		return nil
	}); err != nil {
		return err
	}

	// Delete stale entries from BPF map.
	var key podUIDKey
	iter := s.pods.Iterate()
	var toDelete []podUIDKey
	for iter.Next(&key, new(podReg)) {
		pod := FormatPodUID([16]byte(key))
		if !want[pod] {
			toDelete = append(toDelete, key)
		}
	}
	if err := iter.Err(); err != nil {
		return fmt.Errorf("遍历 BPF pods map 失败：%w", err)
	}
	for _, k := range toDelete {
		if err := s.pods.Delete(&k); err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
			return fmt.Errorf("删除过期 pod %s 失败：%w", FormatPodUID([16]byte(k)), err)
		}
	}
	// Ensure all wanted entries exist.
	for pod := range want {
		bin, _, err := ParsePodUID(pod)
		if err != nil {
			continue
		}
		if err := s.setPodMap(bin, true); err != nil {
			return err
		}
	}
	return nil
}
