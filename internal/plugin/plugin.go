// Package plugin implements the Kubernetes DRA node plugin for the uinput DRA
// driver: ResourceSlice publishing, ResourceClaim Prepare/Unprepare, host
// prerequisite checks, CDI management, persistent state and reconciliation.
package plugin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/klog/v2"

	"uinput-dra-driver/internal/agentapi"
	"uinput-dra-driver/internal/cdi"
)

const (
	// DefaultDriverName is the DRA driver name.
	DefaultDriverName = cdi.DriverName
	// DefaultDeviceName is the composed device name published in ResourceSlices.
	DefaultDeviceName = cdi.DeviceName
	// DefaultCapacityName is the unqualified capacity name for concurrent sessions.
	DefaultCapacityName = "sessions"
	// DefaultCapacity is the default number of concurrent claims per node.
	DefaultCapacity = int64(64)
	// DefaultCDIDir is the standard CDI spec directory.
	DefaultCDIDir = "/var/run/cdi"
	// DefaultPluginDir is the kubelet plugin data directory for the driver.
	DefaultPluginDir = "/var/lib/kubelet/plugins/uinput-dra"
	// DefaultRegistrarDir is the kubelet plugin registrar directory.
	DefaultRegistrarDir = "/var/lib/kubelet/plugins_registry"
	// DefaultPublishInterval is how often ResourceSlice readiness is re-evaluated.
	DefaultPublishInterval = 2 * time.Second
	// DefaultReconcileInterval is how often stale state is reconciled.
	DefaultReconcileInterval = 3 * time.Second
	// DefaultAgentTimeout bounds requests to the agent control socket.
	DefaultAgentTimeout = 5 * time.Second
)

// AgentClient is the local agent control-plane interface used by the plugin.
type AgentClient interface {
	Status(ctx context.Context) (*agentapi.Status, error)
	Register(ctx context.Context, podUID, claimUID string) (*agentapi.RegisterResponse, error)
	Unregister(ctx context.Context, podUID, claimUID string) (*agentapi.UnregisterResponse, error)
}

var _ AgentClient = (*agentapi.Client)(nil)

// Config configures the DRA node plugin. Zero values for paths and names are
// replaced with contract defaults where meaningful.
type Config struct {
	DriverName             string
	NodeName               string
	NodeUID                string
	StateDir               string
	CDIDir                 string
	Host                   HostConfig
	PoolName               string
	DeviceName             string
	CapacityName           string
	Capacity               int64
	CapacityDefaultRequest bool
	KubeClient             KubeClient
	Agent                  AgentClient
	AgentSocket            string
	BootIDPath             string
	ReconcileInterval      time.Duration
	PublishInterval        time.Duration
	AgentTimeout           time.Duration
	KubeletConnected       func() bool
}

// Plugin implements kubeletplugin.DRAPlugin and manages the node-level input
// device capability.
type Plugin struct {
	cfg    Config
	bootID string
	host   *HostChecker

	// opMu serializes Prepare, Unprepare and reconciliation state mutations.
	opMu sync.Mutex

	fatalMu  sync.Mutex
	fatalErr error

	publishMu     sync.Mutex
	publisher     Publisher
	publishedOnce bool
	lastReady     bool

	connectedMu      sync.RWMutex
	kubeletConnected func() bool

	startMu sync.Mutex
	started bool
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

// New creates and initializes the plugin, loading or clearing persistent state
// according to the node boot ID.
func New(cfg Config) (*Plugin, error) {
	if cfg.DriverName == "" {
		cfg.DriverName = DefaultDriverName
	}
	if cfg.NodeName == "" {
		return nil, errors.New("node 名不能为空")
	}
	if cfg.StateDir == "" {
		cfg.StateDir = agentapi.DefaultStateDir
	}
	if cfg.CDIDir == "" {
		cfg.CDIDir = DefaultCDIDir
	}
	if cfg.BootIDPath == "" {
		cfg.BootIDPath = DefaultBootIDPath
	}
	if cfg.PoolName == "" {
		cfg.PoolName = cfg.NodeName
	}
	if cfg.DeviceName == "" {
		cfg.DeviceName = DefaultDeviceName
	}
	if cfg.CapacityName == "" {
		cfg.CapacityName = DefaultCapacityName
	}
	if cfg.Capacity == 0 {
		cfg.Capacity = DefaultCapacity
	}
	if cfg.Capacity < 0 {
		return nil, fmt.Errorf("capacity 必须为正数，实际为 %d", cfg.Capacity)
	}
	if strings.Contains(cfg.CapacityName, "/") {
		return nil, fmt.Errorf("capacity 名称 %q 必须不带驱动域名前缀", cfg.CapacityName)
	}
	if strings.Contains(cfg.DeviceName, "/") {
		return nil, fmt.Errorf("device 名称 %q 必须是不含斜杠的 DNS 标签", cfg.DeviceName)
	}
	if cfg.AgentTimeout <= 0 {
		cfg.AgentTimeout = DefaultAgentTimeout
	}
	if cfg.Agent == nil && cfg.AgentSocket != "" {
		cfg.Agent = agentapi.NewClient(cfg.AgentSocket)
	}
	if cfg.KubeClient == nil {
		return nil, errors.New("必须配置 Kubernetes client")
	}

	bootID, err := readBootID(cfg.BootIDPath)
	if err != nil {
		return nil, err
	}
	p := &Plugin{
		cfg:              cfg,
		bootID:           bootID,
		host:             NewHostChecker(cfg.Host),
		kubeletConnected: cfg.KubeletConnected,
	}
	if err := p.initState(); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *Plugin) initState() (retErr error) {
	if err := os.MkdirAll(p.cfg.StateDir, 0o755); err != nil {
		return fmt.Errorf("创建状态目录 %s 失败：%w", p.cfg.StateDir, err)
	}
	lk, err := p.lockState()
	if err != nil {
		return err
	}
	defer func() {
		if rerr := lk.release(); rerr != nil {
			retErr = errors.Join(retErr, rerr)
		}
	}()

	path := stateFilePath(p.cfg.StateDir)
	st, exists, err := readStateFile(path)
	if err != nil {
		return err
	}
	switch {
	case !exists:
		st = newState(p.bootID)
		if err := p.writeStateLocked(st); err != nil {
			return err
		}
	case st.BootID != p.bootID:
		p.log(context.Background()).Info("节点 boot ID 已变化；清空插件状态与 CDI spec",
			"oldBootID", st.BootID, "newBootID", p.bootID)
		if err := cdi.Remove(p.cfg.CDIDir); err != nil {
			return fmt.Errorf("节点重启后清理 CDI spec 失败：%w", err)
		}
		st = newState(p.bootID)
		if err := p.writeStateLocked(st); err != nil {
			return err
		}
	default:
		st.normalize()
	}

	if len(st.Claims) == 0 {
		if err := cdi.Remove(p.cfg.CDIDir); err != nil {
			p.log(context.Background()).Error(err, "移除无 claim 的过期 CDI spec 失败", "cdiDir", p.cfg.CDIDir)
		}
		return nil
	}

	res := p.host.Check()
	if !res.OK {
		p.log(context.Background()).Info("为已有 claim 确保 CDI spec 时宿主前提不满足", "reasons", res.Reasons)
		return nil
	}
	if _, err := cdi.Ensure(p.cfg.CDIDir, res.InputGID); err != nil {
		p.log(context.Background()).Error(err, "为已有 claim 确保 CDI spec 失败", "cdiDir", p.cfg.CDIDir)
	}
	return nil
}

func (p *Plugin) log(ctx context.Context) klog.Logger {
	if ctx == nil {
		ctx = context.Background()
	}
	return klog.LoggerWithValues(klog.FromContext(ctx), "node", p.cfg.NodeName, "driver", p.cfg.DriverName)
}

func (p *Plugin) logForClaim(ctx context.Context, claim *resourceapi.ResourceClaim) klog.Logger {
	logger := p.log(ctx)
	if claim != nil {
		logger = klog.LoggerWithValues(logger,
			"claimNamespace", claim.Namespace,
			"claimName", claim.Name,
			"claimUID", claim.UID,
		)
	}
	return logger
}

func (p *Plugin) recordFatal(err error) bool {
	p.fatalMu.Lock()
	defer p.fatalMu.Unlock()
	if p.fatalErr == nil {
		p.fatalErr = err
		return true
	}
	return false
}

func (p *Plugin) getFatalErr() error {
	p.fatalMu.Lock()
	defer p.fatalMu.Unlock()
	return p.fatalErr
}

// WatchHealthStatus reports that device health reporting is not supported.
func (p *Plugin) WatchHealthStatus(_ context.Context, _ chan<- kubeletplugin.DeviceHealthReport) error {
	return kubeletplugin.ErrHealthNotSupported
}

func (p *Plugin) withAgentTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := p.cfg.AgentTimeout
	if timeout <= 0 {
		timeout = DefaultAgentTimeout
	}
	return context.WithTimeout(ctx, timeout)
}

func (p *Plugin) agentStatus(ctx context.Context) (*agentapi.Status, error) {
	if p.cfg.Agent == nil {
		return nil, errors.New("未配置 agent client")
	}
	actx, cancel := p.withAgentTimeout(ctx)
	defer cancel()
	st, err := p.cfg.Agent.Status(actx)
	if err != nil {
		return nil, fmt.Errorf("查询 agent /v1/status 失败：%w", err)
	}
	if st == nil {
		return nil, errors.New("agent /v1/status 返回空响应")
	}
	return st, nil
}

func (p *Plugin) agentRegister(ctx context.Context, podUID, claimUID string) error {
	if p.cfg.Agent == nil {
		return errors.New("未配置 agent client")
	}
	actx, cancel := p.withAgentTimeout(ctx)
	defer cancel()
	if _, err := p.cfg.Agent.Register(actx, podUID, claimUID); err != nil {
		return fmt.Errorf("向 agent 登记 pod %s claim %s 失败：%w", podUID, claimUID, err)
	}
	return nil
}

func (p *Plugin) agentUnregister(ctx context.Context, podUID, claimUID string) error {
	if p.cfg.Agent == nil {
		return errors.New("未配置 agent client")
	}
	actx, cancel := p.withAgentTimeout(ctx)
	defer cancel()
	if _, err := p.cfg.Agent.Unregister(actx, podUID, claimUID); err != nil {
		return fmt.Errorf("向 agent 注销 pod %s claim %s 失败：%w", podUID, claimUID, err)
	}
	return nil
}

func (p *Plugin) unregisterPodsForClaim(ctx context.Context, claimUID string, pods []string) error {
	var errs []error
	for _, podUID := range sortedUniqueStrings(pods) {
		if err := p.agentUnregister(ctx, podUID, claimUID); err != nil {
			errs = append(errs, fmt.Errorf("pod %s claim %s：%w", podUID, claimUID, err))
		}
	}
	return errors.Join(errs...)
}

// checkReady verifies the plugin is not permanently failed, host prerequisites
// hold and the agent reports ready=true for the same boot ID.
func (p *Plugin) checkReady(ctx context.Context) (uint32, error) {
	if ferr := p.getFatalErr(); ferr != nil {
		return 0, fmt.Errorf("插件状态异常：%w", ferr)
	}
	hostRes := p.host.Check()
	if !hostRes.OK {
		return 0, fmt.Errorf("宿主前提不满足：%s", hostRes.Reason())
	}
	status, err := p.agentStatus(ctx)
	if err != nil {
		return 0, err
	}
	if status.BootID != "" && status.BootID != p.bootID {
		return 0, fmt.Errorf("agent boot ID %q 与节点 boot ID %q 不一致", status.BootID, p.bootID)
	}
	if !status.Ready {
		reasons := status.Reasons
		if len(reasons) == 0 {
			reasons = []string{"agent 报告 ready=false 但未给出原因"}
		}
		return 0, fmt.Errorf("agent 未就绪：%s", strings.Join(reasons, "; "))
	}
	return hostRes.InputGID, nil
}

// PrepareResourceClaims implements kubeletplugin.DRAPlugin.
func (p *Plugin) PrepareResourceClaims(ctx context.Context, claims []*resourceapi.ResourceClaim) (map[types.UID]kubeletplugin.PrepareResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	p.opMu.Lock()
	defer p.opMu.Unlock()

	result := make(map[types.UID]kubeletplugin.PrepareResult, len(claims))
	for _, claim := range claims {
		if claim == nil {
			result[""] = kubeletplugin.PrepareResult{Err: errors.New("Prepare 请求中包含 nil ResourceClaim")}
			continue
		}
		res := p.prepareClaim(ctx, claim)
		result[claim.UID] = res
		if res.Err != nil {
			p.reportPrepareFailure(ctx, claim, res.Err)
		}
	}
	return result, nil
}

func (p *Plugin) prepareClaim(ctx context.Context, claim *resourceapi.ResourceClaim) kubeletplugin.PrepareResult {
	logger := p.logForClaim(ctx, claim)

	inputGID, err := p.checkReady(ctx)
	if err != nil {
		return kubeletplugin.PrepareResult{Err: err}
	}
	if claim.Status.Allocation == nil {
		return kubeletplugin.PrepareResult{Err: fmt.Errorf("claim %s/%s（uid %s）尚未分配", claim.Namespace, claim.Name, claim.UID)}
	}
	results := p.driverResults(claim)
	if len(results) == 0 {
		if err := p.cleanupStaleClaimForNoResults(ctx, claim); err != nil {
			return kubeletplugin.PrepareResult{Err: err}
		}
		logger.V(2).Info("ResourceClaim 没有分配给本驱动的结果；无需 Prepare")
		return kubeletplugin.PrepareResult{Devices: []kubeletplugin.Device{}}
	}

	sel, err := p.selectLocalPods(ctx, claim)
	if err != nil {
		return kubeletplugin.PrepareResult{Err: err}
	}
	if sel.PodGroup {
		return kubeletplugin.PrepareResult{Err: fmt.Errorf("claim %s/%s（uid %s）预留给了不支持的 podgroup 引用；不支持 podgroup", claim.Namespace, claim.Name, claim.UID)}
	}
	if len(sel.Pods) == 0 {
		return kubeletplugin.PrepareResult{Err: noLocalPodsError(claim, p.cfg.NodeName, sel)}
	}

	devices, err := p.buildDevices(results)
	if err != nil {
		return kubeletplugin.PrepareResult{Err: err}
	}
	if err := p.prepareStateAndRegister(ctx, claim, sel.Pods, inputGID); err != nil {
		return kubeletplugin.PrepareResult{Err: err}
	}
	logger.V(2).Info("已完成 ResourceClaim 的 Prepare", "pods", sel.Pods, "deviceResults", len(devices))
	return kubeletplugin.PrepareResult{Devices: devices}
}

func (p *Plugin) driverResults(claim *resourceapi.ResourceClaim) []resourceapi.DeviceRequestAllocationResult {
	if claim == nil || claim.Status.Allocation == nil {
		return nil
	}
	var results []resourceapi.DeviceRequestAllocationResult
	for _, r := range claim.Status.Allocation.Devices.Results {
		if r.Driver == p.cfg.DriverName {
			results = append(results, r)
		}
	}
	return results
}

func (p *Plugin) buildDevices(results []resourceapi.DeviceRequestAllocationResult) ([]kubeletplugin.Device, error) {
	devices := make([]kubeletplugin.Device, 0, len(results))
	for _, r := range results {
		if r.Request == "" {
			return nil, fmt.Errorf("驱动 %s 的分配结果无效：request 名为空", p.cfg.DriverName)
		}
		if r.Pool == "" {
			return nil, fmt.Errorf("驱动 %s request %q 的分配结果无效：pool 名为空", p.cfg.DriverName, r.Request)
		}
		if r.Device == "" {
			return nil, fmt.Errorf("驱动 %s request %q pool %q 的分配结果无效：device 名为空", p.cfg.DriverName, r.Request, r.Pool)
		}
		devices = append(devices, kubeletplugin.Device{
			Requests:     []string{r.Request},
			PoolName:     r.Pool,
			DeviceName:   r.Device,
			CDIDeviceIDs: []string{cdi.DeviceID},
		})
	}
	return devices, nil
}

type podSelection struct {
	Pods        []string
	PodGroup    bool
	PodRefCount int
	Notes       []string
}

func (s podSelection) noteString() string {
	if len(s.Notes) == 0 {
		return ""
	}
	return strings.Join(s.Notes, "; ")
}

func (p *Plugin) selectLocalPods(ctx context.Context, claim *resourceapi.ResourceClaim) (podSelection, error) {
	var sel podSelection
	for _, ref := range claim.Status.ReservedFor {
		if ref.APIGroup == "scheduling.k8s.io" {
			sel.PodGroup = true
			return sel, nil
		}
	}
	for _, ref := range claim.Status.ReservedFor {
		if ref.APIGroup != "" || ref.Resource != "pods" {
			continue
		}
		sel.PodRefCount++
		if ref.UID == "" {
			sel.Notes = append(sel.Notes, fmt.Sprintf("pod %s/%s 的引用 UID 为空", claim.Namespace, ref.Name))
			continue
		}
		pod, err := p.cfg.KubeClient.GetPod(ctx, claim.Namespace, ref.Name)
		if err != nil {
			if apierrors.IsNotFound(err) {
				sel.Notes = append(sel.Notes, fmt.Sprintf("找不到 pod %s/%s", claim.Namespace, ref.Name))
				continue
			}
			return sel, fmt.Errorf("获取 pod %s/%s（被 claim %s/%s uid %s 引用）失败：%w", claim.Namespace, ref.Name, claim.Namespace, claim.Name, claim.UID, err)
		}
		if pod == nil {
			sel.Notes = append(sel.Notes, fmt.Sprintf("查询 pod %s/%s 返回了空对象", claim.Namespace, ref.Name))
			continue
		}
		if pod.UID != ref.UID {
			sel.Notes = append(sel.Notes, fmt.Sprintf("pod %s/%s 的 UID %s 与 reservedFor UID %s 不一致", claim.Namespace, ref.Name, pod.UID, ref.UID))
			continue
		}
		if pod.Spec.NodeName != p.cfg.NodeName {
			sel.Notes = append(sel.Notes, fmt.Sprintf("pod %s/%s 位于节点 %q，而非 %q", claim.Namespace, ref.Name, pod.Spec.NodeName, p.cfg.NodeName))
			continue
		}
		if pod.DeletionTimestamp != nil {
			sel.Notes = append(sel.Notes, fmt.Sprintf("pod %s/%s 正在终止（已设置 deletionTimestamp）", claim.Namespace, ref.Name))
			continue
		}
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			sel.Notes = append(sel.Notes, fmt.Sprintf("pod %s/%s 已结束（%s）", claim.Namespace, ref.Name, pod.Status.Phase))
			continue
		}
		sel.Pods = append(sel.Pods, string(pod.UID))
	}
	sel.Pods = sortedUniqueStrings(sel.Pods)
	return sel, nil
}

func noLocalPodsError(claim *resourceapi.ResourceClaim, nodeName string, sel podSelection) error {
	if sel.PodRefCount == 0 {
		return fmt.Errorf("claim %s/%s（uid %s）在节点 %s 上没有 pod 预留（reservedFor 不含 pod 引用）", claim.Namespace, claim.Name, claim.UID, nodeName)
	}
	msg := fmt.Sprintf("claim %s/%s（uid %s）在节点 %s 上没有匹配的已预留 pod", claim.Namespace, claim.Name, claim.UID, nodeName)
	if note := sel.noteString(); note != "" {
		msg += " (" + note + ")"
	}
	return errors.New(msg)
}

func (p *Plugin) cleanupStaleClaimForNoResults(ctx context.Context, claim *resourceapi.ResourceClaim) (retErr error) {
	lk, err := p.lockState()
	if err != nil {
		return err
	}
	defer func() {
		if rerr := lk.release(); rerr != nil {
			retErr = errors.Join(retErr, rerr)
		}
	}()
	st, _, err := p.loadStateLocked()
	if err != nil {
		return err
	}
	claimUID := string(claim.UID)
	rec, ok := st.Claims[claimUID]
	if !ok {
		if len(st.Claims) == 0 {
			if err := cdi.Remove(p.cfg.CDIDir); err != nil {
				return err
			}
		}
		return nil
	}
	if err := p.unregisterPodsForClaim(ctx, claimUID, rec.Pods); err != nil {
		return fmt.Errorf("清理 claim %s/%s（uid %s）无驱动结果时的过期登记失败：%w", claim.Namespace, claim.Name, claim.UID, err)
	}
	st.deleteClaim(claimUID)
	if err := p.writeStateLocked(st); err != nil {
		return err
	}
	if len(st.Claims) == 0 {
		if err := cdi.Remove(p.cfg.CDIDir); err != nil {
			return err
		}
	}
	return nil
}

// prepareStateAndRegister updates agent registrations, the CDI spec and
// plugin-state.json atomically with rollback on failure.
func (p *Plugin) prepareStateAndRegister(ctx context.Context, claim *resourceapi.ResourceClaim, desiredPods []string, inputGID uint32) (retErr error) {
	lk, err := p.lockState()
	if err != nil {
		return err
	}
	defer func() {
		if rerr := lk.release(); rerr != nil {
			retErr = errors.Join(retErr, rerr)
		}
	}()

	st, _, err := p.loadStateLocked()
	if err != nil {
		return err
	}
	claimUID := string(claim.UID)
	oldClaim := st.Claims[claimUID]
	var oldPods []string
	if oldClaim != nil {
		oldPods = append(oldPods, oldClaim.Pods...)
	}
	oldSet := make(map[string]bool, len(oldPods))
	for _, pod := range oldPods {
		oldSet[pod] = true
	}
	desiredSet := make(map[string]bool, len(desiredPods))
	for _, pod := range desiredPods {
		desiredSet[pod] = true
	}
	var removedPods []string
	for _, pod := range oldPods {
		if !desiredSet[pod] {
			removedPods = append(removedPods, pod)
		}
	}
	oldClaimsCount := len(st.Claims)

	var registeredAdded []string
	var unregisteredRemoved []string
	rollbackAgent := func() error {
		var errs []error
		if len(registeredAdded) > 0 {
			if err := p.unregisterPodsForClaim(ctx, claimUID, registeredAdded); err != nil {
				errs = append(errs, fmt.Errorf("回滚新登记的 pod 失败：%w", err))
			}
		}
		for _, pod := range unregisteredRemoved {
			if err := p.agentRegister(ctx, pod, claimUID); err != nil {
				errs = append(errs, fmt.Errorf("回滚重新登记已移除的 pod %s 失败：%w", pod, err))
			}
		}
		return errors.Join(errs...)
	}

	for _, pod := range desiredPods {
		if err := p.agentRegister(ctx, pod, claimUID); err != nil {
			return errors.Join(
				fmt.Errorf("登记 pod %s（claim %s/%s uid %s）失败：%w", pod, claim.Namespace, claim.Name, claim.UID, err),
				rollbackAgent(),
			)
		}
		if !oldSet[pod] {
			registeredAdded = append(registeredAdded, pod)
		}
	}
	for _, pod := range removedPods {
		if err := p.agentUnregister(ctx, pod, claimUID); err != nil {
			restoreErr := p.agentRegister(ctx, pod, claimUID)
			if restoreErr != nil {
				restoreErr = fmt.Errorf("回滚重新登记已移除的 pod %s 失败：%w", pod, restoreErr)
			}
			return errors.Join(
				fmt.Errorf("注销过期 pod %s（claim %s/%s uid %s）失败：%w", pod, claim.Namespace, claim.Name, claim.UID, err),
				restoreErr,
				rollbackAgent(),
			)
		}
		unregisteredRemoved = append(unregisteredRemoved, pod)
	}

	createdAt := nowRFC3339()
	if oldClaim != nil && oldClaim.CreatedAt != "" {
		createdAt = oldClaim.CreatedAt
	}
	st.setClaim(claimUID, &ClaimState{
		Namespace: claim.Namespace,
		Name:      claim.Name,
		Pods:      append([]string(nil), desiredPods...),
		CreatedAt: createdAt,
	})

	rollbackState := func(cause error) error {
		rb := rollbackAgent()
		if oldClaimsCount == 0 {
			if rerr := cdi.Remove(p.cfg.CDIDir); rerr != nil {
				rb = errors.Join(rb, fmt.Errorf("回滚删除 CDI spec 失败：%w", rerr))
			}
		}
		return errors.Join(cause, rb)
	}
	if _, err := cdi.Ensure(p.cfg.CDIDir, inputGID); err != nil {
		return rollbackState(fmt.Errorf("写入 CDI spec 失败：%w", err))
	}
	if err := p.writeStateLocked(st); err != nil {
		return rollbackState(fmt.Errorf("持久化插件状态失败：%w", err))
	}
	return nil
}

// UnprepareResourceClaims implements kubeletplugin.DRAPlugin.
func (p *Plugin) UnprepareResourceClaims(ctx context.Context, claims []kubeletplugin.NamespacedObject) (map[types.UID]error, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	p.opMu.Lock()
	defer p.opMu.Unlock()

	result := make(map[types.UID]error, len(claims))
	for _, ref := range claims {
		err := p.unprepareOne(ctx, ref)
		if prev, exists := result[ref.UID]; exists && err == nil {
			result[ref.UID] = prev
		} else {
			result[ref.UID] = err
		}
		if err != nil {
			p.log(ctx).Error(err, "ResourceClaim Unprepare 失败",
				"claimNamespace", ref.Namespace, "claimName", ref.Name, "claimUID", ref.UID)
		} else {
			p.log(ctx).V(2).Info("已完成 ResourceClaim 的 Unprepare",
				"claimNamespace", ref.Namespace, "claimName", ref.Name, "claimUID", ref.UID)
		}
	}
	return result, nil
}

func (p *Plugin) unprepareOne(ctx context.Context, ref kubeletplugin.NamespacedObject) (retErr error) {
	claimUID := string(ref.UID)
	if claimUID == "" {
		return fmt.Errorf("claim %s/%s 的 UID 为空", ref.Namespace, ref.Name)
	}
	lk, err := p.lockState()
	if err != nil {
		return err
	}
	defer func() {
		if rerr := lk.release(); rerr != nil {
			retErr = errors.Join(retErr, rerr)
		}
	}()

	st, _, err := p.loadStateLocked()
	if err != nil {
		return err
	}
	if rec, ok := st.Claims[claimUID]; ok {
		// A claim may be referenced by multiple pods on this node. Kubelet's
		// Unprepare request carries only the claim UID, so decide which
		// (podUID, claimUID) registrations are still needed from the latest
		// claim reservations and live local pods. This keeps a shared claim's
		// other active pods registered when one pod goes away.
		activePods := map[string]bool{}
		claimObj, gerr := p.cfg.KubeClient.GetResourceClaim(ctx, rec.Namespace, rec.Name)
		switch {
		case gerr != nil && apierrors.IsNotFound(gerr):
			// Claim is gone: no reservations remain.
		case gerr != nil:
			return fmt.Errorf("Unprepare 时获取 ResourceClaim %s/%s（uid %s）失败：%w", rec.Namespace, rec.Name, claimUID, gerr)
		case claimObj == nil || string(claimObj.UID) != claimUID:
			// Replaced or vanished claim object: clean up our old state.
		default:
			sel, serr := p.selectLocalPods(ctx, claimObj)
			if serr != nil {
				return fmt.Errorf("解析 claim %s/%s（uid %s）的活动预留 pod 失败：%w", rec.Namespace, rec.Name, claimUID, serr)
			}
			if sel.PodGroup {
				return fmt.Errorf("claim %s/%s（uid %s）存在不支持的 podgroup 预留", rec.Namespace, rec.Name, claimUID)
			}
			for _, pod := range sel.Pods {
				activePods[pod] = true
			}
		}
		activeList := make([]string, 0, len(activePods))
		for pod := range activePods {
			activeList = append(activeList, pod)
		}
		sort.Strings(activeList)
		oldSet := make(map[string]bool, len(rec.Pods))
		for _, pod := range rec.Pods {
			oldSet[pod] = true
		}
		activeSet := make(map[string]bool, len(activeList))
		for _, pod := range activeList {
			activeSet[pod] = true
		}
		var toRemove []string
		for _, pod := range rec.Pods {
			if !activeSet[pod] {
				toRemove = append(toRemove, pod)
			}
		}
		var toAdd []string
		for _, pod := range activeList {
			if !oldSet[pod] {
				toAdd = append(toAdd, pod)
			}
		}
		if len(toRemove) > 0 {
			if err := p.unregisterPodsForClaim(ctx, claimUID, toRemove); err != nil {
				return fmt.Errorf("注销 claim %s/%s（uid %s）的 pod 失败：%w", ref.Namespace, ref.Name, claimUID, err)
			}
		}
		for _, pod := range toAdd {
			if err := p.agentRegister(ctx, pod, claimUID); err != nil {
				if rerr := p.unregisterPodsForClaim(ctx, claimUID, toAdd[:len(toAdd)]); rerr != nil {
					p.log(ctx).Error(rerr, "Unprepare 期间回滚新激活 pod 的登记失败", "claimUID", claimUID)
				}
				for _, oldPod := range toRemove {
					if rerr := p.agentRegister(ctx, oldPod, claimUID); rerr != nil {
						p.log(ctx).Error(rerr, "Unprepare 期间回滚注销失败", "podUID", oldPod, "claimUID", claimUID)
					}
				}
				return fmt.Errorf("登记剩余活动 pod %s（claim %s/%s uid %s）失败：%w", pod, ref.Namespace, ref.Name, claimUID, err)
			}
		}
		if len(activeList) == 0 {
			st.deleteClaim(claimUID)
			p.log(ctx).V(2).Info("已完成 ResourceClaim 的 Unprepare（本地已无活动 pod）",
				"claimNamespace", rec.Namespace, "claimName", rec.Name, "claimUID", claimUID,
				"unregisteredPods", toRemove)
		} else {
			rec.Pods = sortedUniqueStrings(activeList)
			st.rebuildPods()
			p.log(ctx).V(2).Info("已为离开的 pod 完成 ResourceClaim Unprepare；保留活动 pod 的登记",
				"claimNamespace", rec.Namespace, "claimName", rec.Name, "claimUID", claimUID,
				"unregisteredPods", toRemove, "remainingPods", rec.Pods)
		}
		if err := p.writeStateLocked(st); err != nil {
			return err
		}
		if len(st.Claims) == 0 {
			if err := cdi.Remove(p.cfg.CDIDir); err != nil {
				return err
			}
			return nil
		}
		if res := p.host.Check(); res.OK {
			if _, err := cdi.Ensure(p.cfg.CDIDir, res.InputGID); err != nil {
				p.log(ctx).Error(err, "其他 claim 仍存在时确保 CDI spec 失败", "claimUID", claimUID)
			}
		}
		return nil
	}

	// Claim is not in plugin state (for example after state loss or a crash
	// between agent registration and state persistence). Clean up agent
	// registrations via the agent's status report.
	agentStatus, err := p.agentStatus(ctx)
	if err != nil {
		return fmt.Errorf("状态中没有 claim %s/%s（uid %s）；回退查询 agent 状态失败：%w", ref.Namespace, ref.Name, claimUID, err)
	}
	var podsToUnregister []string
	remainingRegistrations := false
	for podUID, claims := range agentStatus.RegisteredPods {
		hasClaim := false
		for _, c := range claims {
			if c == claimUID {
				hasClaim = true
			} else if c != "" {
				remainingRegistrations = true
			}
		}
		if hasClaim {
			podsToUnregister = append(podsToUnregister, podUID)
		}
	}
	sort.Strings(podsToUnregister)
	if err := p.unregisterPodsForClaim(ctx, claimUID, podsToUnregister); err != nil {
		return fmt.Errorf("claim %s/%s（uid %s）的回退清理失败：%w", ref.Namespace, ref.Name, claimUID, err)
	}
	if len(st.Claims) == 0 && !remainingRegistrations {
		if err := cdi.Remove(p.cfg.CDIDir); err != nil {
			return err
		}
	}
	return nil
}
