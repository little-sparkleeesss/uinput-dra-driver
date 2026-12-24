package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func newBareStateStore(dir, bootID string) *StateStore {
	return &StateStore{
		stateDir: dir,
		path:     filepath.Join(dir, "agent-state.json"),
		lockPath: filepath.Join(dir, "agent-state.lock"),
		bootID:   bootID,
	}
}

func TestStateStoreQuarantinesCorruptFile(t *testing.T) {
	tests := []struct {
		name    string
		content string
	}{
		{name: "invalid JSON", content: "{oops"},
		{name: "unsupported version", content: `{"bootID":"boot-1","version":2,"pods":{}}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			s := newBareStateStore(dir, "boot-1")
			if err := os.WriteFile(s.path, []byte(tc.content), 0o640); err != nil {
				t.Fatal(err)
			}
			if err := s.withLockedState(func(st *AgentState, _ bool) error {
				if len(st.Pods) != 0 {
					t.Fatalf("quarantined state not empty: %#v", st.Pods)
				}
				if st.BootID != "boot-1" || st.Version != stateVersion {
					t.Fatalf("state metadata = %q/%d", st.BootID, st.Version)
				}
				return nil
			}); err != nil {
				t.Fatalf("withLockedState: %v", err)
			}
			if _, err := os.Stat(s.path); !os.IsNotExist(err) {
				t.Fatalf("corrupt state file still exists: %v", err)
			}
			backups, err := filepath.Glob(s.path + ".corrupt-*")
			if err != nil {
				t.Fatal(err)
			}
			if len(backups) != 1 {
				t.Fatalf("backup files = %v, want 1", backups)
			}
			data, err := os.ReadFile(backups[0])
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != tc.content {
				t.Fatalf("backup content = %q, want %q", data, tc.content)
			}

			// A later mutation persists a fresh valid state file.
			if err := s.withLockedState(func(st *AgentState, _ bool) error {
				st.Pods["pod-a"] = &PodState{Claims: []string{"claim-a"}}
				return nil
			}); err != nil {
				t.Fatalf("withLockedState after quarantine: %v", err)
			}
			fresh, err := os.ReadFile(s.path)
			if err != nil {
				t.Fatal(err)
			}
			var got AgentState
			if err := json.Unmarshal(fresh, &got); err != nil {
				t.Fatalf("fresh state invalid JSON: %v", err)
			}
			if got.Version != stateVersion || got.BootID != "boot-1" || got.Pods["pod-a"] == nil {
				t.Fatalf("fresh state = %#v", got)
			}
		})
	}
}
