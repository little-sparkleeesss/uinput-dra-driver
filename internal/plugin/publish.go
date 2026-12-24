package plugin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/dynamic-resource-allocation/resourceslice"

	"uinput-dra-driver/internal/cdi"
)

// Publisher is the ResourceSlice publishing interface implemented by
// kubeletplugin.Helper. It is an interface so tests can observe published
// resources without a real kubelet connection.
type Publisher interface {
	PublishResources(ctx context.Context, resources resourceslice.DriverResources) error
}

// Readiness describes the plugin's current readiness to serve input claims.
type Readiness struct {
	Ready    bool
	Reasons  []string
	InputGID uint32
}

// AttachHelper wires the kubeletplugin helper as the ResourceSlice publisher.
func (p *Plugin) AttachHelper(helper *kubeletplugin.Helper) {
	if helper == nil {
		return
	}
	p.SetPublisher(helper)
}

// SetPublisher sets the ResourceSlice publisher.
func (p *Plugin) SetPublisher(pub Publisher) {
	p.publishMu.Lock()
	defer p.publishMu.Unlock()
	p.publisher = pub
}

// SetKubeletConnected sets the callback reporting whether the kubelet has
// confirmed registration of this DRA plugin.
func (p *Plugin) SetKubeletConnected(fn func() bool) {
	p.connectedMu.Lock()
	defer p.connectedMu.Unlock()
	p.kubeletConnected = fn
}

func (p *Plugin) isKubeletConnected() bool {
	p.connectedMu.RLock()
	fn := p.kubeletConnected
	p.connectedMu.RUnlock()
	if fn == nil {
		return true
	}
	return fn()
}

// EvaluateReadiness evaluates host prerequisites, agent status, fatal state and
// CDI health. It may ensure or clean up the CDI spec file.
func (p *Plugin) EvaluateReadiness(ctx context.Context) Readiness {
	if ctx == nil {
		ctx = context.Background()
	}
	var res Readiness
	if ferr := p.getFatalErr(); ferr != nil {
		res.Reasons = append(res.Reasons, fmt.Sprintf("插件状态异常：%v", ferr))
	}
	hostRes := p.host.Check()
	res.InputGID = hostRes.InputGID
	if !hostRes.OK {
		res.Reasons = append(res.Reasons, hostRes.Reasons...)
	}
	if p.cfg.Agent == nil {
		res.Reasons = append(res.Reasons, "未配置 agent client")
	} else {
		status, err := p.agentStatus(ctx)
		if err != nil {
			res.Reasons = append(res.Reasons, fmt.Sprintf("查询 agent 状态失败：%v", err))
		} else {
			if status.BootID != "" && status.BootID != p.bootID {
				res.Reasons = append(res.Reasons, fmt.Sprintf("agent boot ID %q 与节点 boot ID %q 不一致", status.BootID, p.bootID))
			}
			if !status.Ready {
				if len(status.Reasons) == 0 {
					res.Reasons = append(res.Reasons, "agent 报告 ready=false 但未给出原因")
				} else {
					for _, r := range status.Reasons {
						res.Reasons = append(res.Reasons, "agent 未就绪："+r)
					}
				}
			}
		}
	}
	p.checkCDIReadiness(hostRes, &res)
	res.Ready = len(res.Reasons) == 0
	return res
}

func (p *Plugin) checkCDIReadiness(hostRes HostCheckResult, res *Readiness) {
	lk, err := p.lockState()
	if err != nil {
		res.Reasons = append(res.Reasons, fmt.Sprintf("锁定状态失败：%v", err))
		return
	}
	defer func() { _ = lk.release() }()
	st, _, err := p.loadStateLocked()
	if err != nil {
		res.Reasons = append(res.Reasons, fmt.Sprintf("加载状态失败：%v", err))
		return
	}
	if len(st.Claims) == 0 {
		if err := cdi.Remove(p.cfg.CDIDir); err != nil {
			res.Reasons = append(res.Reasons, fmt.Sprintf("移除孤立的 CDI spec 失败：%v", err))
		}
		if err := cdi.CheckWritable(p.cfg.CDIDir); err != nil {
			res.Reasons = append(res.Reasons, fmt.Sprintf("CDI 目录：%v", err))
		}
		return
	}
	if !hostRes.OK {
		// Without a resolved host input GID the CDI spec cannot be validated or
		// rewritten; the host prerequisite reasons already make the plugin
		// not ready.
		return
	}
	if _, err := cdi.Ensure(p.cfg.CDIDir, hostRes.InputGID); err != nil {
		res.Reasons = append(res.Reasons, fmt.Sprintf("确保 CDI spec 失败：%v", err))
	}
}

func (p *Plugin) desiredResources() resourceslice.DriverResources {
	capacity := *resource.NewQuantity(p.cfg.Capacity, resource.DecimalSI)
	deviceCapacity := resourceapi.DeviceCapacity{Value: capacity}
	if p.cfg.CapacityDefaultRequest {
		deviceCapacity.RequestPolicy = &resourceapi.CapacityRequestPolicy{
			Default: resource.NewQuantity(1, resource.DecimalSI),
		}
	}
	allowMultiple := true
	bindsToNode := true
	device := resourceapi.Device{
		Name:                     p.cfg.DeviceName,
		AllowMultipleAllocations: &allowMultiple,
		BindsToNode:              &bindsToNode,
		Capacity: map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{
			resourceapi.QualifiedName(p.cfg.CapacityName): deviceCapacity,
		},
	}
	poolName := p.cfg.PoolName
	if poolName == "" {
		poolName = p.cfg.NodeName
	}
	return resourceslice.DriverResources{
		Pools: map[string]resourceslice.Pool{
			poolName: {
				Slices: []resourceslice.Slice{
					{Devices: []resourceapi.Device{device}},
				},
			},
		},
	}
}

// PublishOnce re-evaluates readiness and publishes or withdraws the
// ResourceSlice when the ready state changed (or on the first call).
func (p *Plugin) PublishOnce(ctx context.Context) (Readiness, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	readiness := p.EvaluateReadiness(ctx)
	if readiness.Ready && !p.isKubeletConnected() {
		readiness.Ready = false
		readiness.Reasons = append(readiness.Reasons, "kubelet 插件注册尚未确认")
	}
	var resources resourceslice.DriverResources
	if readiness.Ready {
		resources = p.desiredResources()
	}

	p.publishMu.Lock()
	pub := p.publisher
	if pub == nil {
		p.publishMu.Unlock()
		return readiness, errors.New("资源发布器未附加")
	}
	// Re-check fatal state under the publish lock so a concurrent HandleError
	// cannot lose a withdrawal race.
	if readiness.Ready {
		if ferr := p.getFatalErr(); ferr != nil {
			readiness.Ready = false
			readiness.Reasons = append(readiness.Reasons, fmt.Sprintf("插件状态异常：%v", ferr))
			resources = resourceslice.DriverResources{}
		}
	}
	var publishErr error
	transitioned := false
	if !p.publishedOnce || p.lastReady != readiness.Ready {
		if err := pub.PublishResources(ctx, resources); err != nil {
			publishErr = err
		} else {
			p.publishedOnce = true
			p.lastReady = readiness.Ready
			transitioned = true
		}
	}
	p.publishMu.Unlock()

	if publishErr != nil {
		return readiness, fmt.Errorf("发布 ResourceSlice 失败：%w", publishErr)
	}
	if transitioned {
		logger := p.log(ctx)
		if readiness.Ready {
			logger.Info("已发布输入设备 ResourceSlice",
				"pool", p.poolName(),
				"device", p.cfg.DeviceName,
				"capacityName", p.cfg.CapacityName,
				"capacity", p.cfg.Capacity,
				"inputGID", readiness.InputGID,
			)
		} else {
			reason := strings.Join(readiness.Reasons, "; ")
			if reason == "" {
				reason = "未知原因"
			}
			logger.Info("已撤回输入设备 ResourceSlice", "pool", p.poolName(), "reasons", readiness.Reasons)
			p.emitNodeEvent(ctx, EventReasonResourcesUnavailable, "输入 DRA 资源不可用："+reason)
		}
	}
	return readiness, nil
}

func (p *Plugin) poolName() string {
	if p.cfg.PoolName != "" {
		return p.cfg.PoolName
	}
	return p.cfg.NodeName
}

func (p *Plugin) publishTimeout() time.Duration {
	timeout := p.cfg.AgentTimeout + 5*time.Second
	if timeout < 10*time.Second {
		timeout = 10 * time.Second
	}
	return timeout
}

func (p *Plugin) publishLoop(ctx context.Context) {
	defer p.wg.Done()
	tick := func() {
		if ctx.Err() != nil {
			return
		}
		tctx, cancel := context.WithTimeout(ctx, p.publishTimeout())
		readiness, err := p.PublishOnce(tctx)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			p.log(ctx).Error(err, "发布 ResourceSlices 失败", "ready", readiness.Ready)
		}
	}
	tick()
	if p.cfg.PublishInterval <= 0 {
		return
	}
	ticker := time.NewTicker(p.cfg.PublishInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tick()
		}
	}
}

// HandleError implements kubeletplugin.DRAPlugin. Dropped fields or invalid
// ResourceSlice specs are fatal: resources are withdrawn and Prepare fails
// until the plugin is restarted with compatible configuration.
func (p *Plugin) HandleError(ctx context.Context, err error, msg string) {
	if ctx == nil {
		ctx = context.Background()
	}
	logger := p.log(ctx)
	var dropped *resourceslice.DroppedFieldsError
	isDropped := errors.As(err, &dropped)
	isInvalid := apierrors.IsInvalid(err)
	if !isDropped && !isInvalid {
		logger.Error(err, msg, "fatal", false)
		return
	}
	first := p.recordFatal(err)
	logger.Error(err, msg, "fatal", true, "droppedFields", isDropped, "firstFailure", first)
	if first {
		p.withdrawResourcesNow(ctx, err.Error())
	}
}

func (p *Plugin) withdrawResourcesNow(ctx context.Context, reason string) {
	if ctx == nil {
		ctx = context.Background()
	}
	p.publishMu.Lock()
	pub := p.publisher
	if pub == nil {
		p.publishMu.Unlock()
		return
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	err := pub.PublishResources(wctx, resourceslice.DriverResources{})
	cancel()
	if err != nil {
		p.publishMu.Unlock()
		p.log(ctx).Error(err, "致命错误后撤回 ResourceSlices 失败", "reason", reason)
		return
	}
	p.publishedOnce = true
	p.lastReady = false
	p.publishMu.Unlock()
	p.log(ctx).Info("致命错误后已撤回 ResourceSlices", "reason", reason)
	p.emitNodeEvent(ctx, EventReasonResourcesWithdrawn, "致命错误后撤回资源："+reason)
}
