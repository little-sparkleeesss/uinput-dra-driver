package agent

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"uinput-dra-driver/internal/agentapi"
)

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, agentapi.ErrorResponse{Error: err.Error()})
}

func decodeJSON(r *http.Request, out any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	return dec.Decode(out)
}

func (a *Agent) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, errors.New("需要 GET 请求"))
		return
	}
	writeJSON(w, http.StatusOK, a.snapshotStatus())
}

func (a *Agent) handleRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, errors.New("需要 POST 请求"))
		return
	}
	var req agentapi.RegisterRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	a.mu.RLock()
	ready := a.ready
	reasons := append([]string(nil), a.reasons...)
	st := a.st
	a.mu.RUnlock()
	if !ready {
		writeError(w, http.StatusServiceUnavailable, &ErrNotReady{Reasons: reasons})
		return
	}
	if st == nil {
		writeError(w, http.StatusServiceUnavailable, errors.New("状态存储不可用"))
		return
	}
	resp, err := st.Register(req.PodUID, req.ClaimUID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *Agent) handleUnregister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, errors.New("需要 POST 请求"))
		return
	}
	var req agentapi.UnregisterRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	a.mu.RLock()
	st := a.st
	a.mu.RUnlock()
	if st == nil {
		writeError(w, http.StatusServiceUnavailable, errors.New("状态存储不可用"))
		return
	}
	resp, err := st.Unregister(req.PodUID, req.ClaimUID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *Agent) handleOwners(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, errors.New("需要 GET 请求"))
		return
	}
	a.mu.RLock()
	bpf := a.bpf
	a.mu.RUnlock()
	if bpf == nil || !bpf.initialized {
		writeError(w, http.StatusServiceUnavailable, errors.New("BPF 未初始化"))
		return
	}
	owners, err := bpf.Owners()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, agentapi.OwnersResponse{Owners: owners, Stats: bpf.ReadStats()})
}

// StatusSnapshot is a convenience for in-process tests.
func (a *Agent) StatusSnapshot() agentapi.Status { return a.snapshotStatus() }

func (a *Agent) reasonsString() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return strings.Join(a.reasons, "; ")
}
