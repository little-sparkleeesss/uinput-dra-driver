// Package agentapi defines the local control-plane contract between the DRA
// node plugin and the eBPF ownership agent. Both processes run on the same
// node and communicate over a unix domain socket in the shared state
// directory (JSON over HTTP/1.1).
package agentapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"
)

const (
	// DefaultStateDir is the shared hostPath directory for agent/plugin state.
	DefaultStateDir = "/var/lib/uinput-dra"
	// DefaultSocketPath is the agent control socket.
	DefaultSocketPath = DefaultStateDir + "/agent.sock"

	// HTTP API paths.
	PathStatus     = "/v1/status"
	PathRegister   = "/v1/pods/register"
	PathUnregister = "/v1/pods/unregister"
	PathOwners     = "/v1/owners"
)

// Owner kinds returned by the kernel.
const (
	OwnerUnknown = "unknown"
	OwnerHost    = "host"
	OwnerPod     = "pod"
)

// Node types recorded for dynamic (major 13) character devices.
const (
	NodeTypeEvdev  = "evdev"
	NodeTypeLegacy = "legacy"
)

// LinkStatus describes one pinned BPF link managed by the agent.
type LinkStatus struct {
	Name      string `json:"name"`
	Attached  bool   `json:"attached"`
	Pinned    bool   `json:"pinned"`
	PinPath   string `json:"pinPath,omitempty"`
	ProgramID uint32 `json:"programID,omitempty"`
	LinkID    uint32 `json:"linkID,omitempty"`
	Error     string `json:"error,omitempty"`
}

// HandlerIsolationStatus reports baseline/full mode and optional module state.
type HandlerIsolationStatus struct {
	Requested                    string   `json:"requested"` // auto|enabled|disabled
	Active                       string   `json:"active"`    // baseline|full|unhealthy
	ModuleLoaded                 bool     `json:"moduleLoaded"`
	ModuleReady                  bool     `json:"moduleReady,omitempty"`
	ModuleVersion                string   `json:"moduleVersion,omitempty"`
	ModuleReason                 string   `json:"moduleReason,omitempty"`
	ModuleStats                  string   `json:"moduleStats,omitempty"`
	WaitingForExistingPodDevices int      `json:"waitingForExistingPodDevices,omitempty"`
	Reason                       string   `json:"reason,omitempty"`
	ActiveVTSessions             []string `json:"activeVTSessions,omitempty"`
	Risk                         string   `json:"risk,omitempty"`
}

// KernelStatus describes verified kernel prerequisites.
type KernelStatus struct {
	BPFLSM     bool   `json:"bpfLsm"`
	LSMList    string `json:"lsmList,omitempty"`
	BTF        bool   `json:"btf"`
	CgroupV2   bool   `json:"cgroupV2"`
	KallsymsOK bool   `json:"kallsymsOK"`
	KASLR      bool   `json:"kaslr"`
	Lockdown   string `json:"lockdown,omitempty"`
	Release    string `json:"kernelRelease,omitempty"`
	Error      string `json:"error,omitempty"`
}

// HostStatus describes host device/group baseline checks.
type HostStatus struct {
	InputGID       uint32 `json:"inputGID,omitempty"`
	InputGroupName string `json:"inputGroupName,omitempty"`
	DevUinput      bool   `json:"devUinput"`
	DevUhid        bool   `json:"devUhid"`
	DevInput       bool   `json:"devInput"`
	RunUdev        bool   `json:"runUdev"`
	UinputMajor    uint32 `json:"uinputMajor,omitempty"`
	UinputMinor    uint32 `json:"uinputMinor,omitempty"`
	UhidMajor      uint32 `json:"uhidMajor,omitempty"`
	UhidMinor      uint32 `json:"uhidMinor,omitempty"`
	Error          string `json:"error,omitempty"`
}

// MapStats summarises a BPF map's current usage.
type MapStats struct {
	Entries int    `json:"entries"`
	Max     uint32 `json:"max,omitempty"`
	Error   string `json:"error,omitempty"`
}

// Status is returned by GET /v1/status.
type Status struct {
	Ready            bool                   `json:"ready"`
	Version          string                 `json:"version"`
	BootID           string                 `json:"bootID,omitempty"`
	Mode             string                 `json:"mode"` // baseline|full
	Reasons          []string               `json:"reasons,omitempty"`
	HandlerIsolation HandlerIsolationStatus `json:"handlerIsolation"`
	Kernel           KernelStatus           `json:"kernel"`
	Host             HostStatus             `json:"host"`
	Links            []LinkStatus           `json:"links,omitempty"`
	Maps             map[string]MapStats    `json:"maps,omitempty"`
	Stats            map[string]uint64      `json:"stats,omitempty"`
	RegisteredPods   map[string][]string    `json:"registeredPods,omitempty"`
	InitialSweepDone bool                   `json:"initialSweepDone"`
	SweepHostDevices int                    `json:"sweepHostDevices,omitempty"`
	GeneratedAt      time.Time              `json:"generatedAt"`
}

// RegisterRequest asks the agent to register one (Pod UID, claim UID) pair.
type RegisterRequest struct {
	PodUID   string `json:"podUID"`
	ClaimUID string `json:"claimUID"`
}

// RegisterResponse is returned by POST /v1/pods/register.
type RegisterResponse struct {
	PodUID     string   `json:"podUID"`
	ClaimUID   string   `json:"claimUID"`
	Registered bool     `json:"registered"`
	Claims     []string `json:"claims,omitempty"` // all claims currently registered for this pod
}

// UnregisterRequest removes one (Pod UID, claim UID) pair.
type UnregisterRequest struct {
	PodUID   string `json:"podUID"`
	ClaimUID string `json:"claimUID"`
}

// UnregisterResponse is returned by POST /v1/pods/unregister.
type UnregisterResponse struct {
	PodUID     string   `json:"podUID"`
	ClaimUID   string   `json:"claimUID"`
	Registered bool     `json:"registered"` // true if the pod is still registered for other claims
	Claims     []string `json:"claims,omitempty"`
}

// OwnerRecord is one kernel ownership table entry.
type OwnerRecord struct {
	Minor           uint32 `json:"minor"`
	NodeType        string `json:"nodeType"`
	Kind            string `json:"kind"`
	PodUID          string `json:"podUID,omitempty"`
	CreatorCgroupID uint64 `json:"creatorCgroupID,omitempty"`
	InputDevPtr     uint64 `json:"inputDevPtr,omitempty"`
	DevPtr          uint64 `json:"devPtr,omitempty"`
	Gen             uint64 `json:"gen,omitempty"`
	CreatedNS       uint64 `json:"createdNS,omitempty"`
}

// OwnersResponse is returned by GET /v1/owners.
type OwnersResponse struct {
	Owners []OwnerRecord     `json:"owners"`
	Stats  map[string]uint64 `json:"stats,omitempty"`
}

// ErrorResponse is the JSON body for non-2xx responses.
type ErrorResponse struct {
	Error string `json:"error"`
}

// Client talks to the agent over its unix socket.
type Client struct {
	http *http.Client
	base string
}

// NewClient creates a client for the agent socket at socketPath.
func NewClient(socketPath string) *Client {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			d := net.Dialer{Timeout: 2 * time.Second}
			return d.DialContext(ctx, "unix", socketPath)
		},
		DisableKeepAlives: false,
		MaxIdleConns:      4,
		IdleConnTimeout:   30 * time.Second,
	}
	return &Client{http: &http.Client{Transport: transport}, base: "http://unix"}
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("agent 请求 %s %s 失败：%w", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("读取 agent 响应 %s %s 失败：%w", method, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var e ErrorResponse
		if json.Unmarshal(data, &e) == nil && e.Error != "" {
			return fmt.Errorf("agent %s %s 返回 HTTP %d：%s", method, path, resp.StatusCode, e.Error)
		}
		return fmt.Errorf("agent %s %s 返回 HTTP %d：%s", method, path, resp.StatusCode, string(data))
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("解码 agent %s %s 响应失败：%w", method, path, err)
		}
	}
	return nil
}

// Status fetches the agent's current readiness/status.
func (c *Client) Status(ctx context.Context) (*Status, error) {
	var st Status
	if err := c.do(ctx, http.MethodGet, PathStatus, nil, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// Register registers a (podUID, claimUID) pair. Idempotent.
func (c *Client) Register(ctx context.Context, podUID, claimUID string) (*RegisterResponse, error) {
	var resp RegisterResponse
	err := c.do(ctx, http.MethodPost, PathRegister, RegisterRequest{PodUID: podUID, ClaimUID: claimUID}, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// Unregister removes a (podUID, claimUID) pair. Idempotent.
func (c *Client) Unregister(ctx context.Context, podUID, claimUID string) (*UnregisterResponse, error) {
	var resp UnregisterResponse
	err := c.do(ctx, http.MethodPost, PathUnregister, UnregisterRequest{PodUID: podUID, ClaimUID: claimUID}, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// Owners fetches the kernel ownership table for diagnostics.
func (c *Client) Owners(ctx context.Context) (*OwnersResponse, error) {
	var resp OwnersResponse
	if err := c.do(ctx, http.MethodGet, PathOwners, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// SocketURL formats a path for logs.
func SocketURL(path string) string { return (&url.URL{Scheme: "unix", Path: path}).String() }
