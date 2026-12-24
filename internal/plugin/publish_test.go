package plugin

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/dynamic-resource-allocation/resourceslice"

	"uinput-dra-driver/internal/cdi"
)

func singleDevice(t *testing.T, resources resourceslice.DriverResources, wantPool string) resourceapi.Device {
	t.Helper()
	if len(resources.Pools) != 1 {
		t.Fatalf("pools = %#v, want exactly 1", resources.Pools)
	}
	pool, ok := resources.Pools[wantPool]
	if !ok {
		t.Fatalf("pool %q missing from %v", wantPool, resources.Pools)
	}
	if len(pool.Slices) != 1 {
		t.Fatalf("slices = %d, want 1", len(pool.Slices))
	}
	if len(pool.Slices[0].Devices) != 1 {
		t.Fatalf("devices = %d, want 1", len(pool.Slices[0].Devices))
	}
	return pool.Slices[0].Devices[0]
}

func TestPublishReadyDeviceAndTransitions(t *testing.T) {
	env := newTestEnv(t)
	ctx := env.ctx()

	readiness, err := env.plugin.PublishOnce(ctx)
	if err != nil {
		t.Fatalf("PublishOnce: %v", err)
	}
	if !readiness.Ready {
		t.Fatalf("not ready: %v", readiness.Reasons)
	}
	if readiness.InputGID != 995 {
		t.Errorf("InputGID = %d, want 995", readiness.InputGID)
	}
	if env.pub.callCount() != 1 {
		t.Fatalf("publish calls = %d, want 1", env.pub.callCount())
	}
	dev := singleDevice(t, env.pub.call(0), "node-a")
	if dev.Name != "input" {
		t.Errorf("device name = %q", dev.Name)
	}
	if dev.AllowMultipleAllocations == nil || !*dev.AllowMultipleAllocations {
		t.Errorf("AllowMultipleAllocations = %v, want true", dev.AllowMultipleAllocations)
	}
	if dev.BindsToNode == nil || !*dev.BindsToNode {
		t.Errorf("BindsToNode = %v, want true", dev.BindsToNode)
	}
	cap, ok := dev.Capacity[resourceapi.QualifiedName("sessions")]
	if !ok {
		t.Fatalf("capacity sessions missing: %#v", dev.Capacity)
	}
	if cap.Value.Cmp(resource.MustParse("64")) != 0 {
		t.Errorf("capacity value = %s, want 64", cap.Value.String())
	}
	if cap.RequestPolicy == nil || cap.RequestPolicy.Default == nil {
		t.Fatalf("RequestPolicy/default missing: %#v", cap.RequestPolicy)
	}
	if cap.RequestPolicy.Default.Cmp(resource.MustParse("1")) != 0 {
		t.Errorf("RequestPolicy default = %s, want 1", cap.RequestPolicy.Default.String())
	}
	if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); !os.IsNotExist(err) {
		t.Fatalf("CDI spec should not exist without claims: %v", err)
	}
	info, err := os.Stat(env.cdiDir)
	if err != nil || !info.IsDir() {
		t.Fatalf("CDI dir missing/not dir: %v", err)
	}

	// No state change -> no redundant publish call.
	if readiness, err := env.plugin.PublishOnce(ctx); err != nil || !readiness.Ready {
		t.Fatalf("second PublishOnce: ready=%v err=%v reasons=%v", readiness.Ready, err, readiness.Reasons)
	}
	if env.pub.callCount() != 1 {
		t.Fatalf("publish calls after unchanged state = %d, want 1", env.pub.callCount())
	}

	// With a prepared claim the CDI spec must exist and be repaired if missing.
	pod := newPod("default", "pod-1", "pod-uid-1", "node-a")
	claim := newClaim("default", "claim-1", "claim-uid-1",
		[]resourceapi.ResourceClaimConsumerReference{podRef("pod-1", "pod-uid-1")}, defaultResult("node-a"))
	env.kube.addPod(pod)
	env.kube.addClaim(claim)
	if res := env.prepareClaim(claim); res.Err != nil {
		t.Fatal(res.Err)
	}
	if err := os.Remove(cdi.SpecPath(env.cdiDir)); err != nil {
		t.Fatal(err)
	}
	if readiness, err := env.plugin.PublishOnce(ctx); err != nil || !readiness.Ready {
		t.Fatalf("PublishOnce with claim: ready=%v err=%v reasons=%v", readiness.Ready, err, readiness.Reasons)
	}
	if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); err != nil {
		t.Fatalf("PublishOnce did not repair CDI spec: %v", err)
	}
	if env.pub.callCount() != 1 {
		t.Fatalf("readiness unchanged but publish calls = %d", env.pub.callCount())
	}
	if len(env.kube.eventList()) != 0 {
		t.Fatalf("unexpected events: %#v", env.kube.eventList())
	}

	// Agent not ready withdraws resources.
	env.agent.setReady(false)
	env.agent.setReasons([]string{"sweep pending"})
	readiness, err = env.plugin.PublishOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if readiness.Ready || !containsSubstring(readiness.Reasons, "agent 未就绪：sweep pending") {
		t.Fatalf("readiness = %+v", readiness)
	}
	if env.pub.callCount() != 2 {
		t.Fatalf("publish calls = %d, want 2", env.pub.callCount())
	}
	if pools := env.pub.last().Pools; len(pools) != 0 {
		t.Fatalf("withdraw published pools: %#v", pools)
	}
	events := env.kube.eventList()
	if len(events) != 1 || events[0].Reason != EventReasonResourcesUnavailable {
		t.Fatalf("events after withdrawal = %#v", events)
	}
	if events[0].InvolvedObject.Kind != "Node" || events[0].InvolvedObject.Name != "node-a" {
		t.Errorf("node event involvedObject = %+v", events[0].InvolvedObject)
	}
	if !strings.Contains(events[0].Message, "node=node-a") || !strings.Contains(events[0].Message, "sweep pending") {
		t.Errorf("node event message = %q", events[0].Message)
	}
	// Still not ready -> no duplicate publish.
	if _, err := env.plugin.PublishOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if env.pub.callCount() != 2 {
		t.Fatalf("publish calls while unchanged not-ready = %d, want 2", env.pub.callCount())
	}

	// Agent recovers -> device republished.
	env.agent.setReady(true)
	env.agent.setReasons(nil)
	readiness, err = env.plugin.PublishOnce(ctx)
	if err != nil || !readiness.Ready {
		t.Fatalf("recovery PublishOnce: ready=%v err=%v reasons=%v", readiness.Ready, err, readiness.Reasons)
	}
	if env.pub.callCount() != 3 {
		t.Fatalf("publish calls after recovery = %d, want 3", env.pub.callCount())
	}
	singleDevice(t, env.pub.last(), "node-a")

	// Host prerequisite loss withdraws resources.
	delete(env.hostFS.stats, "/dev/uhid")
	readiness, err = env.plugin.PublishOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if readiness.Ready || !containsSubstring(readiness.Reasons, "/dev/uhid") {
		t.Fatalf("host failure readiness = %+v", readiness)
	}
	if env.pub.callCount() != 4 || len(env.pub.last().Pools) != 0 {
		t.Fatalf("host failure publish calls=%d pools=%d", env.pub.callCount(), len(env.pub.last().Pools))
	}
	env.hostFS.stats["/dev/uhid"] = charInfo(10, 239, 0, 0o660)
	if readiness, err := env.plugin.PublishOnce(ctx); err != nil || !readiness.Ready {
		t.Fatalf("host recovery readiness=%+v err=%v", readiness, err)
	}
	if env.pub.callCount() != 5 {
		t.Fatalf("publish calls after host recovery = %d, want 5", env.pub.callCount())
	}

	// Kubelet registration confirmation gates publishing.
	env.plugin.SetKubeletConnected(func() bool { return false })
	readiness, err = env.plugin.PublishOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if readiness.Ready || !containsSubstring(readiness.Reasons, "kubelet 插件注册尚未确认") {
		t.Fatalf("not-connected readiness = %+v", readiness)
	}
	if env.pub.callCount() != 6 || len(env.pub.last().Pools) != 0 {
		t.Fatalf("not-connected publish calls=%d", env.pub.callCount())
	}
	env.plugin.SetKubeletConnected(func() bool { return true })
	if readiness, err := env.plugin.PublishOnce(ctx); err != nil || !readiness.Ready {
		t.Fatalf("reconnected readiness=%+v err=%v", readiness, err)
	}
	if env.pub.callCount() != 7 {
		t.Fatalf("publish calls after reconnect = %d, want 7", env.pub.callCount())
	}

	// Agent status request failure withdraws resources.
	env.agent.setStatusErr(errors.New("socket down"))
	readiness, err = env.plugin.PublishOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if readiness.Ready || !containsSubstring(readiness.Reasons, "查询 agent 状态") {
		t.Fatalf("status error readiness = %+v", readiness)
	}
	if env.pub.callCount() != 8 || len(env.pub.last().Pools) != 0 {
		t.Fatalf("status error publish calls=%d", env.pub.callCount())
	}
	env.agent.setStatusErr(nil)
	if readiness, err := env.plugin.PublishOnce(ctx); err != nil || !readiness.Ready {
		t.Fatalf("status recovery readiness=%+v err=%v", readiness, err)
	}
	if env.pub.callCount() != 9 {
		t.Fatalf("publish calls after status recovery = %d, want 9", env.pub.callCount())
	}
}

func TestPublishCustomCapacityConfig(t *testing.T) {
	env := newTestEnv(t, func(cfg *Config) {
		cfg.Capacity = 7
		cfg.CapacityName = "slots"
		cfg.DeviceName = "dev-x"
		cfg.PoolName = "custom-pool"
		cfg.CapacityDefaultRequest = false
	})
	readiness, err := env.plugin.PublishOnce(env.ctx())
	if err != nil || !readiness.Ready {
		t.Fatalf("PublishOnce: ready=%v err=%v reasons=%v", readiness.Ready, err, readiness.Reasons)
	}
	dev := singleDevice(t, env.pub.call(0), "custom-pool")
	if dev.Name != "dev-x" {
		t.Errorf("device name = %q, want dev-x", dev.Name)
	}
	cap, ok := dev.Capacity[resourceapi.QualifiedName("slots")]
	if !ok {
		t.Fatalf("capacity slots missing: %#v", dev.Capacity)
	}
	if cap.Value.Cmp(resource.MustParse("7")) != 0 {
		t.Errorf("capacity value = %s, want 7", cap.Value.String())
	}
	if cap.RequestPolicy != nil {
		t.Errorf("RequestPolicy = %#v, want nil", cap.RequestPolicy)
	}
}

func TestPublishCDIDirNotWritable(t *testing.T) {
	env := newTestEnv(t)
	if err := os.RemoveAll(env.cdiDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env.cdiDir, []byte("regular file"), 0o644); err != nil {
		t.Fatal(err)
	}
	readiness, err := env.plugin.PublishOnce(env.ctx())
	if err != nil {
		t.Fatal(err)
	}
	if readiness.Ready {
		t.Fatalf("readiness unexpectedly ready with CDI dir as file")
	}
	if !containsSubstring(readiness.Reasons, "CDI") {
		t.Fatalf("reasons %v missing CDI reason", readiness.Reasons)
	}
	if env.pub.callCount() != 1 || len(env.pub.last().Pools) != 0 {
		t.Fatalf("expected empty publish, calls=%d", env.pub.callCount())
	}
}

func TestHandleErrorFatalDroppedFields(t *testing.T) {
	env := newTestEnv(t)
	ctx := env.ctx()
	if readiness, err := env.plugin.PublishOnce(ctx); err != nil || !readiness.Ready {
		t.Fatalf("initial PublishOnce: ready=%v err=%v reasons=%v", readiness.Ready, err, readiness.Reasons)
	}
	if env.pub.callCount() != 1 {
		t.Fatalf("initial publish calls = %d", env.pub.callCount())
	}
	dropped := &resourceslice.DroppedFieldsError{
		PoolName:     "node-a",
		SliceIndex:   0,
		DesiredSlice: &resourceapi.ResourceSlice{},
		ActualSlice:  &resourceapi.ResourceSlice{},
	}
	env.plugin.HandleError(ctx, fmt.Errorf("update ResourceSlice: %w", dropped), "ResourceSlice update failed")
	if env.pub.callCount() != 2 {
		t.Fatalf("withdraw publish calls = %d, want 2", env.pub.callCount())
	}
	if len(env.pub.last().Pools) != 0 {
		t.Fatalf("fatal HandleError published non-empty resources")
	}
	events := env.kube.eventList()
	if len(events) != 1 || events[0].Reason != EventReasonResourcesWithdrawn {
		t.Fatalf("events = %#v, want withdrawal event", events)
	}
	readiness := env.plugin.EvaluateReadiness(ctx)
	if readiness.Ready || !containsSubstring(readiness.Reasons, "插件状态异常") {
		t.Fatalf("readiness after fatal = %+v", readiness)
	}
	if _, err := env.plugin.PublishOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if env.pub.callCount() != 2 {
		t.Fatalf("PublishOnce after fatal withdrew again: calls=%d", env.pub.callCount())
	}

	pod := newPod("default", "pod-1", "pod-uid-1", "node-a")
	claim := newClaim("default", "claim-1", "claim-uid-1",
		[]resourceapi.ResourceClaimConsumerReference{podRef("pod-1", "pod-uid-1")}, defaultResult("node-a"))
	env.kube.addPod(pod)
	env.kube.addClaim(claim)
	res := env.prepareClaim(claim)
	if res.Err == nil || !strings.Contains(res.Err.Error(), "插件状态异常") {
		t.Fatalf("Prepare after fatal = %v, want plugin unhealthy", res.Err)
	}
	if len(env.agent.registerCallList()) != 0 {
		t.Fatalf("agent registrations after fatal Prepare: %v", env.agent.registerCallList())
	}
	if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); !os.IsNotExist(err) {
		t.Fatalf("CDI spec created after fatal Prepare")
	}
}

func TestHandleErrorFatalInvalidAndNonFatal(t *testing.T) {
	t.Run("invalid API error is fatal", func(t *testing.T) {
		env := newTestEnv(t)
		if readiness, err := env.plugin.PublishOnce(env.ctx()); err != nil || !readiness.Ready {
			t.Fatalf("initial publish: ready=%v err=%v", readiness.Ready, err)
		}
		invalid := &apierrors.StatusError{ErrStatus: metav1.Status{
			Status:  metav1.StatusFailure,
			Reason:  metav1.StatusReasonInvalid,
			Code:    422,
			Message: "invalid ResourceSlice",
		}}
		env.plugin.HandleError(env.ctx(), invalid, "publish invalid")
		if env.pub.callCount() != 2 || len(env.pub.last().Pools) != 0 {
			t.Fatalf("invalid error did not withdraw: calls=%d", env.pub.callCount())
		}
		if readiness := env.plugin.EvaluateReadiness(env.ctx()); readiness.Ready {
			t.Fatalf("plugin ready after invalid error")
		}
	})

	t.Run("recoverable non-fatal error only logs", func(t *testing.T) {
		env := newTestEnv(t)
		if readiness, err := env.plugin.PublishOnce(env.ctx()); err != nil || !readiness.Ready {
			t.Fatalf("initial publish: ready=%v err=%v", readiness.Ready, err)
		}
		env.plugin.HandleError(env.ctx(), errors.New("transient apiserver error"), "publish transient")
		if env.pub.callCount() != 1 {
			t.Fatalf("non-fatal error published/withdrew: calls=%d", env.pub.callCount())
		}
		if readiness := env.plugin.EvaluateReadiness(env.ctx()); !readiness.Ready {
			t.Fatalf("plugin unexpectedly not ready: %v", readiness.Reasons)
		}
	})
}

func TestPublishFailureRetried(t *testing.T) {
	env := newTestEnv(t)
	env.pub.setErr(errors.New("apiserver down"))
	readiness, err := env.plugin.PublishOnce(env.ctx())
	if err == nil || !strings.Contains(err.Error(), "发布 ResourceSlice") {
		t.Fatalf("PublishOnce error = %v", err)
	}
	if !readiness.Ready {
		t.Fatalf("readiness should still reflect computed ready state: %+v", readiness)
	}
	if env.pub.callCount() != 0 {
		t.Fatalf("fake publisher recorded calls on error: %d", env.pub.callCount())
	}
	env.pub.setErr(nil)
	readiness, err = env.plugin.PublishOnce(env.ctx())
	if err != nil || !readiness.Ready {
		t.Fatalf("retry PublishOnce: ready=%v err=%v reasons=%v", readiness.Ready, err, readiness.Reasons)
	}
	if env.pub.callCount() != 1 {
		t.Fatalf("publish calls after retry = %d, want 1", env.pub.callCount())
	}
	singleDevice(t, env.pub.call(0), "node-a")
}

func TestPublishOnceWithoutPublisher(t *testing.T) {
	env := newTestEnv(t)
	env.plugin.SetPublisher(nil)
	_, err := env.plugin.PublishOnce(env.ctx())
	if err == nil || !strings.Contains(err.Error(), "资源发布器未附加") {
		t.Fatalf("error = %v, want publisher not attached", err)
	}
}

func TestPublishOnceInitialNotReadyPublishesEmpty(t *testing.T) {
	env := newTestEnv(t)
	env.agent.setReady(false)
	readiness, err := env.plugin.PublishOnce(env.ctx())
	if err != nil {
		t.Fatal(err)
	}
	if readiness.Ready {
		t.Fatalf("unexpected ready")
	}
	if env.pub.callCount() != 1 || len(env.pub.call(0).Pools) != 0 {
		t.Fatalf("initial not-ready publish = %d calls, %d pools", env.pub.callCount(), len(env.pub.call(0).Pools))
	}
}

func TestPublishRewritesCDIOnInputGIDChange(t *testing.T) {
	env := newTestEnv(t)
	pod := newPod("default", "pod-1", "pod-uid-1", "node-a")
	claim := newClaim("default", "claim-1", "claim-uid-1",
		[]resourceapi.ResourceClaimConsumerReference{podRef("pod-1", "pod-uid-1")}, defaultResult("node-a"))
	env.kube.addPod(pod)
	env.kube.addClaim(claim)
	if res := env.prepareClaim(claim); res.Err != nil {
		t.Fatal(res.Err)
	}
	if err := os.WriteFile(env.hostCfg.GroupFile, []byte("root:x:0:\ninput:x:1000:\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	env.hostFS.stats["/dev/input/event0"] = charInfo(13, 64, 1000, 0o660)
	env.hostFS.stats["/dev/input/event1"] = charInfo(13, 65, 1000, 0o660)
	readiness, err := env.plugin.PublishOnce(env.ctx())
	if err != nil || !readiness.Ready {
		t.Fatalf("PublishOnce after gid change: ready=%v err=%v reasons=%v", readiness.Ready, err, readiness.Reasons)
	}
	if readiness.InputGID != 1000 {
		t.Fatalf("InputGID = %d, want 1000", readiness.InputGID)
	}
	changed, err := cdi.Ensure(env.cdiDir, 1000)
	if err != nil || changed {
		t.Fatalf("CDI not rewritten for new gid: changed=%v err=%v", changed, err)
	}
	guessedChanged, err := cdi.Ensure(env.cdiDir, 995)
	if err != nil || !guessedChanged {
		t.Fatalf("CDI still matched old gid: changed=%v err=%v", guessedChanged, err)
	}
}
