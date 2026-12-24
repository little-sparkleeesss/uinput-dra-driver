package plugin

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"

	"uinput-dra-driver/internal/cdi"
)

func TestPrepareSuccessIdempotentAndState(t *testing.T) {
	env := newTestEnv(t)
	pod := newPod("default", "pod-1", "pod-uid-1", "node-a")
	claim := newClaim("default", "claim-1", "claim-uid-1",
		[]resourceapi.ResourceClaimConsumerReference{podRef("pod-1", "pod-uid-1")},
		defaultResult("node-a"))
	env.kube.addPod(pod)
	env.kube.addClaim(claim)

	res := env.prepareClaim(claim)
	if res.Err != nil {
		t.Fatalf("Prepare failed: %v", res.Err)
	}
	if len(res.Devices) != 1 {
		t.Fatalf("Devices = %#v, want 1", res.Devices)
	}
	dev := res.Devices[0]
	if len(dev.Requests) != 1 || dev.Requests[0] != "input" {
		t.Errorf("Requests = %v, want [input]", dev.Requests)
	}
	if dev.PoolName != "node-a" || dev.DeviceName != "input" {
		t.Errorf("PoolName/DeviceName = %q/%q, want node-a/input", dev.PoolName, dev.DeviceName)
	}
	if len(dev.CDIDeviceIDs) != 1 || dev.CDIDeviceIDs[0] != cdi.DeviceID {
		t.Errorf("CDIDeviceIDs = %v, want [%s]", dev.CDIDeviceIDs, cdi.DeviceID)
	}

	st := env.readState()
	if st.BootID != "boot-1" || st.Version != StateVersion {
		t.Fatalf("state bootID/version = %q/%d", st.BootID, st.Version)
	}
	if len(st.Claims) != 1 {
		t.Fatalf("state claims = %#v", st.Claims)
	}
	cs, ok := st.Claims["claim-uid-1"]
	if !ok {
		t.Fatalf("missing claim-uid-1 in state")
	}
	if cs.Namespace != "default" || cs.Name != "claim-1" {
		t.Errorf("claim record ns/name = %q/%q", cs.Namespace, cs.Name)
	}
	if len(cs.Pods) != 1 || cs.Pods[0] != "pod-uid-1" {
		t.Errorf("claim pods = %v", cs.Pods)
	}
	if _, err := time.Parse(time.RFC3339Nano, cs.CreatedAt); err != nil {
		t.Errorf("createdAt %q is not RFC3339: %v", cs.CreatedAt, err)
	}
	ps, ok := st.Pods["pod-uid-1"]
	if !ok || len(ps.Claims) != 1 || ps.Claims[0] != "claim-uid-1" {
		t.Errorf("pod record = %#v", ps)
	}

	cdiPath := cdi.SpecPath(env.cdiDir)
	data, err := os.ReadFile(cdiPath)
	if err != nil {
		t.Fatalf("read CDI spec: %v", err)
	}
	wantCDI, err := cdi.Marshal(995)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, wantCDI) {
		t.Fatalf("CDI spec mismatch:\n%s\nwant:\n%s", data, wantCDI)
	}
	changed, err := cdi.Ensure(env.cdiDir, 995)
	if err != nil || changed {
		t.Fatalf("Ensure after Prepare: changed=%v err=%v, want unchanged", changed, err)
	}

	if !env.agent.isRegistered("pod-uid-1", "claim-uid-1") {
		t.Fatalf("agent registration missing")
	}
	if pairs := env.agent.registeredPairs(); len(pairs) != 1 {
		t.Fatalf("agent registered pairs = %v, want 1", pairs)
	}
	if events := env.kube.eventList(); len(events) != 0 {
		t.Fatalf("unexpected events on success: %#v", events)
	}

	firstStateBytes, err := os.ReadFile(stateFilePath(env.stateDir))
	if err != nil {
		t.Fatal(err)
	}
	res2 := env.prepareClaim(claim)
	if res2.Err != nil {
		t.Fatalf("second Prepare failed: %v", res2.Err)
	}
	if len(res2.Devices) != 1 || res2.Devices[0].PoolName != dev.PoolName || res2.Devices[0].DeviceName != dev.DeviceName {
		t.Fatalf("second Prepare devices = %#v", res2.Devices)
	}
	secondStateBytes, err := os.ReadFile(stateFilePath(env.stateDir))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(firstStateBytes, secondStateBytes) {
		t.Fatalf("idempotent Prepare changed state:\n%s\nvs\n%s", firstStateBytes, secondStateBytes)
	}
	if len(env.agent.registeredPairs()) != 1 {
		t.Fatalf("idempotent Prepare duplicated agent registration: %v", env.agent.registeredPairs())
	}
	if events := env.kube.eventList(); len(events) != 0 {
		t.Fatalf("unexpected events after idempotent Prepare: %#v", events)
	}
}

func TestPrepareNoDriverResults(t *testing.T) {
	env := newTestEnv(t)
	claim := newClaim("default", "claim-other", "claim-uid-other", nil,
		resourceapi.DeviceRequestAllocationResult{Request: "gpu", Driver: "gpu.example.com", Pool: "gpu-pool", Device: "gpu0"})
	env.kube.addClaim(claim)
	res := env.prepareClaim(claim)
	if res.Err != nil {
		t.Fatalf("Prepare with no driver results failed: %v", res.Err)
	}
	if len(res.Devices) != 0 {
		t.Fatalf("Devices = %#v, want empty", res.Devices)
	}
	if len(env.agent.registerCallList()) != 0 {
		t.Fatalf("unexpected agent register calls: %v", env.agent.registerCallList())
	}
	if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); !os.IsNotExist(err) {
		t.Fatalf("CDI spec present with no results: %v", err)
	}
	st := env.readState()
	if len(st.Claims) != 0 || len(st.Pods) != 0 {
		t.Fatalf("state changed for no driver results: %#v", st)
	}
	if len(env.kube.eventList()) != 0 {
		t.Fatalf("unexpected events: %#v", env.kube.eventList())
	}
}

func TestPrepareUnallocatedClaim(t *testing.T) {
	env := newTestEnv(t)
	claim := newClaim("default", "claim-unalloc", "claim-uid-unalloc", nil)
	claim.Status.Allocation = nil
	env.kube.addClaim(claim)
	res := env.prepareClaim(claim)
	if res.Err == nil || !strings.Contains(res.Err.Error(), "尚未分配") {
		t.Fatalf("Prepare unallocated = %v, want not allocated error", res.Err)
	}
	if len(env.agent.registerCallList()) != 0 {
		t.Fatalf("unexpected agent register calls")
	}
	events := env.kube.eventList()
	if len(events) != 1 || events[0].Reason != EventReasonPrepareFailed {
		t.Fatalf("events = %#v, want one PrepareFailed event", events)
	}
}

func TestPreparePodResolutionErrors(t *testing.T) {
	tests := []struct {
		name         string
		setup        func(*testEnv, *resourceapi.ResourceClaim)
		wantError    string
		eventPodUIDs string
	}{
		{
			name: "pod not found",
			setup: func(env *testEnv, claim *resourceapi.ResourceClaim) {
				// claim references pod-1 but the pod is not added
			},
			wantError:    "没有匹配的已预留 pod",
			eventPodUIDs: "pod-uid-1",
		},
		{
			name: "pod UID mismatch",
			setup: func(env *testEnv, claim *resourceapi.ResourceClaim) {
				env.kube.addPod(newPod("default", "pod-1", "other-uid", "node-a"))
			},
			wantError:    "与 reservedFor UID",
			eventPodUIDs: "pod-uid-1",
		},
		{
			name: "pod on other node",
			setup: func(env *testEnv, claim *resourceapi.ResourceClaim) {
				env.kube.addPod(newPod("default", "pod-1", "pod-uid-1", "node-b"))
			},
			wantError:    `位于节点 "node-b"，而非 "node-a"`,
			eventPodUIDs: "pod-uid-1",
		},
		{
			name: "podgroup reservation",
			setup: func(env *testEnv, claim *resourceapi.ResourceClaim) {
				claim.Status.ReservedFor = append(claim.Status.ReservedFor, resourceapi.ResourceClaimConsumerReference{
					APIGroup: "scheduling.k8s.io",
					Resource: "podgroups",
					Name:     "group-1",
					UID:      "group-uid-1",
				})
			},
			wantError:    "podgroup",
			eventPodUIDs: "pod-uid-1",
		},
		{
			name: "pod API error",
			setup: func(env *testEnv, claim *resourceapi.ResourceClaim) {
				env.kube.setPodErr("default", "pod-1", errors.New("apiserver unavailable"))
			},
			wantError:    "apiserver unavailable",
			eventPodUIDs: "pod-uid-1",
		},
		{
			name: "没有 pod 预留",
			setup: func(env *testEnv, claim *resourceapi.ResourceClaim) {
				claim.Status.ReservedFor = nil
			},
			wantError:    "没有 pod 预留",
			eventPodUIDs: "无",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			claim := newClaim("default", "claim-1", "claim-uid-1",
				[]resourceapi.ResourceClaimConsumerReference{podRef("pod-1", "pod-uid-1")},
				defaultResult("node-a"))
			tc.setup(env, claim)
			env.kube.addClaim(claim)

			res := env.prepareClaim(claim)
			if res.Err == nil {
				t.Fatalf("Prepare succeeded unexpectedly")
			}
			if !strings.Contains(res.Err.Error(), tc.wantError) {
				t.Fatalf("error %q does not contain %q", res.Err, tc.wantError)
			}
			if len(res.Devices) != 0 {
				t.Fatalf("Devices = %#v, want empty", res.Devices)
			}
			if len(env.agent.registerCallList()) != 0 {
				t.Fatalf("unexpected agent register calls: %v", env.agent.registerCallList())
			}
			if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); !os.IsNotExist(err) {
				t.Fatalf("CDI spec unexpectedly created")
			}
			st := env.readState()
			if len(st.Claims) != 0 || len(st.Pods) != 0 {
				t.Fatalf("state unexpectedly changed: %#v", st)
			}
			events := env.kube.eventList()
			if len(events) != 1 {
				t.Fatalf("events = %d, want 1", len(events))
			}
			ev := events[0]
			if ev.Reason != EventReasonPrepareFailed || ev.Type != "Warning" {
				t.Errorf("event reason/type = %q/%q", ev.Reason, ev.Type)
			}
			if ev.InvolvedObject.Kind != "ResourceClaim" || ev.InvolvedObject.Name != "claim-1" ||
				ev.InvolvedObject.Namespace != "default" || ev.InvolvedObject.UID != "claim-uid-1" ||
				ev.InvolvedObject.APIVersion != "resource.k8s.io/v1" {
				t.Errorf("involvedObject = %+v", ev.InvolvedObject)
			}
			msg := ev.Message
			for _, want := range []string{"node=node-a", "claimUID=claim-uid-1", "podUIDs=" + tc.eventPodUIDs, "reason="} {
				if !strings.Contains(msg, want) {
					t.Errorf("event message %q missing %q", msg, want)
				}
			}
		})
	}
}

func TestPrepareReadinessFailuresAndRecovery(t *testing.T) {
	t.Run("agent not ready then recovers", func(t *testing.T) {
		env := newTestEnv(t)
		pod := newPod("default", "pod-1", "pod-uid-1", "node-a")
		claim := newClaim("default", "claim-1", "claim-uid-1",
			[]resourceapi.ResourceClaimConsumerReference{podRef("pod-1", "pod-uid-1")}, defaultResult("node-a"))
		env.kube.addPod(pod)
		env.agent.setReady(false)
		env.agent.setReasons([]string{"LSM link not attached", "initial sweep pending"})
		res := env.prepareClaim(claim)
		if res.Err == nil || !strings.Contains(res.Err.Error(), "agent 未就绪") ||
			!strings.Contains(res.Err.Error(), "LSM link not attached") {
			t.Fatalf("error = %v, want agent not ready with reasons", res.Err)
		}
		if len(env.agent.registerCallList()) != 0 {
			t.Fatalf("unexpected register calls")
		}
		st := env.readState()
		if len(st.Claims) != 0 {
			t.Fatalf("state changed on failed Prepare: %#v", st)
		}
		if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); !os.IsNotExist(err) {
			t.Fatalf("CDI spec created on failed Prepare")
		}
		events := env.kube.eventList()
		if len(events) != 1 || events[0].Reason != EventReasonPrepareFailed {
			t.Fatalf("events = %#v, want one failure event", events)
		}
		if !strings.Contains(events[0].Message, "agent 未就绪") {
			t.Errorf("event message %q missing reason", events[0].Message)
		}

		env.agent.setReady(true)
		env.agent.setReasons(nil)
		res = env.prepareClaim(claim)
		if res.Err != nil {
			t.Fatalf("Prepare after recovery failed: %v", res.Err)
		}
		if len(res.Devices) != 1 {
			t.Fatalf("Devices after recovery = %#v", res.Devices)
		}
		if !env.agent.isRegistered("pod-uid-1", "claim-uid-1") {
			t.Fatalf("agent not registered after recovery")
		}
	})

	t.Run("agent status error", func(t *testing.T) {
		env := newTestEnv(t)
		claim := newClaim("default", "claim-1", "claim-uid-1", nil, defaultResult("node-a"))
		env.agent.setStatusErr(errors.New("dial unix: no such file"))
		res := env.prepareClaim(claim)
		if res.Err == nil || !strings.Contains(res.Err.Error(), "查询 agent /v1/status") {
			t.Fatalf("error = %v", res.Err)
		}
		if len(env.agent.registerCallList()) != 0 {
			t.Fatalf("unexpected register calls")
		}
	})

	t.Run("agent boot ID mismatch", func(t *testing.T) {
		env := newTestEnv(t)
		claim := newClaim("default", "claim-1", "claim-uid-1", nil, defaultResult("node-a"))
		env.agent.setBootID("different-boot")
		res := env.prepareClaim(claim)
		if res.Err == nil || !strings.Contains(res.Err.Error(), "boot ID") {
			t.Fatalf("error = %v", res.Err)
		}
		if len(env.agent.registerCallList()) != 0 {
			t.Fatalf("unexpected register calls")
		}
	})

	t.Run("host prerequisite missing uinput", func(t *testing.T) {
		env := newTestEnv(t)
		claim := newClaim("default", "claim-1", "claim-uid-1", nil, defaultResult("node-a"))
		delete(env.hostFS.stats, "/dev/uinput")
		res := env.prepareClaim(claim)
		if res.Err == nil || !strings.Contains(res.Err.Error(), "宿主前提不满足") ||
			!strings.Contains(res.Err.Error(), "/dev/uinput") {
			t.Fatalf("error = %v", res.Err)
		}
		if len(env.agent.registerCallList()) != 0 {
			t.Fatalf("unexpected register calls")
		}
	})

	t.Run("host event node wrong gid", func(t *testing.T) {
		env := newTestEnv(t)
		claim := newClaim("default", "claim-1", "claim-uid-1", nil, defaultResult("node-a"))
		env.hostFS.stats["/dev/input/event0"] = charInfo(13, 64, 1000, 0o660)
		env.hostFS.stats["/dev/input/event1"] = charInfo(13, 65, 1000, 0o660)
		res := env.prepareClaim(claim)
		if res.Err == nil || !strings.Contains(res.Err.Error(), "没有任何 /dev/input/event* 节点具有 gid 995") {
			t.Fatalf("error = %v", res.Err)
		}
	})
}

func TestPrepareAgentRegisterRollback(t *testing.T) {
	t.Run("rollback newly registered pod on second pod failure", func(t *testing.T) {
		env := newTestEnv(t)
		pod1 := newPod("default", "pod-1", "pod-uid-1", "node-a")
		pod2 := newPod("default", "pod-2", "pod-uid-2", "node-a")
		claim := newClaim("default", "claim-1", "claim-uid-1",
			[]resourceapi.ResourceClaimConsumerReference{podRef("pod-1", "pod-uid-1"), podRef("pod-2", "pod-uid-2")},
			defaultResult("node-a"))
		env.kube.addPod(pod1)
		env.kube.addPod(pod2)
		env.kube.addClaim(claim)
		env.agent.setFailRegister("pod-uid-2", "claim-uid-1", errors.New("agent boom"))

		res := env.prepareClaim(claim)
		if res.Err == nil || !strings.Contains(res.Err.Error(), "登记 pod pod-uid-2") ||
			!strings.Contains(res.Err.Error(), "agent boom") {
			t.Fatalf("error = %v", res.Err)
		}
		if len(res.Devices) != 0 {
			t.Fatalf("Devices on failure = %#v", res.Devices)
		}
		if pairs := env.agent.registeredPairs(); len(pairs) != 0 {
			t.Fatalf("agent registrations not rolled back: %v", pairs)
		}
		unregs := env.agent.unregisterCallList()
		if len(unregs) != 1 || unregs[0].podUID != "pod-uid-1" || unregs[0].claimUID != "claim-uid-1" {
			t.Fatalf("unregister rollback calls = %v", unregs)
		}
		st := env.readState()
		if len(st.Claims) != 0 || len(st.Pods) != 0 {
			t.Fatalf("state changed on failed Prepare: %#v", st)
		}
		if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); !os.IsNotExist(err) {
			t.Fatalf("CDI spec unexpectedly exists")
		}
		if events := env.kube.eventList(); len(events) != 1 {
			t.Fatalf("events = %d, want 1", len(events))
		}
	})

	t.Run("existing claim is not unregistered when new pod registration fails", func(t *testing.T) {
		env := newTestEnv(t)
		pod1 := newPod("default", "pod-1", "pod-uid-1", "node-a")
		pod2 := newPod("default", "pod-2", "pod-uid-2", "node-a")
		claim := newClaim("default", "claim-1", "claim-uid-1",
			[]resourceapi.ResourceClaimConsumerReference{podRef("pod-1", "pod-uid-1")}, defaultResult("node-a"))
		env.kube.addPod(pod1)
		env.kube.addPod(pod2)
		env.kube.addClaim(claim)
		if res := env.prepareClaim(claim); res.Err != nil {
			t.Fatalf("initial Prepare failed: %v", res.Err)
		}

		claim.Status.ReservedFor = append(claim.Status.ReservedFor, podRef("pod-2", "pod-uid-2"))
		env.kube.addClaim(claim)
		env.agent.setFailRegister("pod-uid-2", "claim-uid-1", errors.New("register failed"))

		res := env.prepareClaim(claim)
		if res.Err == nil || !strings.Contains(res.Err.Error(), "登记 pod pod-uid-2") {
			t.Fatalf("error = %v", res.Err)
		}
		if !env.agent.isRegistered("pod-uid-1", "claim-uid-1") {
			t.Fatalf("existing pod registration was removed")
		}
		if env.agent.isRegistered("pod-uid-2", "claim-uid-1") {
			t.Fatalf("failed pod registration exists")
		}
		st := env.readState()
		rec := st.Claims["claim-uid-1"]
		if rec == nil || len(rec.Pods) != 1 || rec.Pods[0] != "pod-uid-1" {
			t.Fatalf("state claim pods = %#v, want [pod-uid-1]", rec)
		}
		if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); err != nil {
			t.Fatalf("CDI spec missing after failed update: %v", err)
		}
	})

	t.Run("obsolete pod unregister failure restores registrations", func(t *testing.T) {
		env := newTestEnv(t)
		pod1 := newPod("default", "pod-1", "pod-uid-1", "node-a")
		pod2 := newPod("default", "pod-2", "pod-uid-2", "node-a")
		claim := newClaim("default", "claim-1", "claim-uid-1",
			[]resourceapi.ResourceClaimConsumerReference{podRef("pod-1", "pod-uid-1"), podRef("pod-2", "pod-uid-2")},
			defaultResult("node-a"))
		env.kube.addPod(pod1)
		env.kube.addPod(pod2)
		env.kube.addClaim(claim)
		if res := env.prepareClaim(claim); res.Err != nil {
			t.Fatalf("initial Prepare failed: %v", res.Err)
		}

		claim.Status.ReservedFor = []resourceapi.ResourceClaimConsumerReference{podRef("pod-1", "pod-uid-1")}
		env.kube.addClaim(claim)
		env.agent.setFailUnregister("pod-uid-2", "claim-uid-1", errors.New("unregister boom"))

		res := env.prepareClaim(claim)
		if res.Err == nil || !strings.Contains(res.Err.Error(), "注销过期 pod pod-uid-2") {
			t.Fatalf("error = %v", res.Err)
		}
		if !env.agent.isRegistered("pod-uid-1", "claim-uid-1") || !env.agent.isRegistered("pod-uid-2", "claim-uid-1") {
			t.Fatalf("agent registrations not restored: %v", env.agent.registeredPairs())
		}
		st := env.readState()
		rec := st.Claims["claim-uid-1"]
		if rec == nil || len(rec.Pods) != 2 {
			t.Fatalf("state claim pods changed on failure: %#v", rec)
		}
	})

	t.Run("CDI write failure rolls back agent registration", func(t *testing.T) {
		env := newTestEnv(t)
		if err := os.WriteFile(env.cdiDir, []byte("not a directory"), 0o644); err != nil {
			t.Fatal(err)
		}
		pod := newPod("default", "pod-1", "pod-uid-1", "node-a")
		claim := newClaim("default", "claim-1", "claim-uid-1",
			[]resourceapi.ResourceClaimConsumerReference{podRef("pod-1", "pod-uid-1")}, defaultResult("node-a"))
		env.kube.addPod(pod)
		env.kube.addClaim(claim)

		res := env.prepareClaim(claim)
		if res.Err == nil || !strings.Contains(res.Err.Error(), "写入 CDI spec") {
			t.Fatalf("error = %v, want write CDI spec", res.Err)
		}
		if pairs := env.agent.registeredPairs(); len(pairs) != 0 {
			t.Fatalf("agent registrations not rolled back: %v", pairs)
		}
		st := env.readState()
		if len(st.Claims) != 0 {
			t.Fatalf("state claims populated after CDI failure: %#v", st.Claims)
		}
		if events := env.kube.eventList(); len(events) != 1 {
			t.Fatalf("events = %d, want 1", len(events))
		}
	})

	t.Run("state write failure rolls back agent registration and CDI", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("permission-based write failure test is unreliable as root")
		}
		env := newTestEnv(t)
		pod := newPod("default", "pod-1", "pod-uid-1", "node-a")
		claim := newClaim("default", "claim-1", "claim-uid-1",
			[]resourceapi.ResourceClaimConsumerReference{podRef("pod-1", "pod-uid-1")}, defaultResult("node-a"))
		env.kube.addPod(pod)
		env.kube.addClaim(claim)
		if err := os.Chmod(env.stateDir, 0o555); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(env.stateDir, 0o755) }()

		res := env.prepareClaim(claim)
		if res.Err == nil || !strings.Contains(res.Err.Error(), "持久化插件状态") {
			t.Fatalf("error = %v, want persist plugin state", res.Err)
		}
		if err := os.Chmod(env.stateDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if pairs := env.agent.registeredPairs(); len(pairs) != 0 {
			t.Fatalf("agent registrations not rolled back: %v", pairs)
		}
		st := env.readState()
		if len(st.Claims) != 0 {
			t.Fatalf("state claims populated after write failure: %#v", st.Claims)
		}
		if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); !os.IsNotExist(err) {
			t.Fatalf("CDI spec left behind after state write failure: %v", err)
		}
	})
}

func TestPrepareEventFailureDoesNotMaskError(t *testing.T) {
	env := newTestEnv(t)
	claim := newClaim("default", "claim-1", "claim-uid-1", nil, defaultResult("node-a"))
	env.kube.addClaim(claim)
	env.kube.setEventErr(errors.New("events rejected"))
	env.agent.setReady(false)
	env.agent.setReasons([]string{"not ready"})
	res := env.prepareClaim(claim)
	if res.Err == nil || !strings.Contains(res.Err.Error(), "agent 未就绪") {
		t.Fatalf("error = %v, want agent not ready", res.Err)
	}
	if events := env.kube.eventList(); len(events) != 0 {
		t.Fatalf("events recorded despite CreateEvent error: %v", events)
	}
}

func TestUnprepareMultiClaimIdempotency(t *testing.T) {
	env := newTestEnv(t)
	pod1 := newPod("default", "pod-1", "pod-uid-1", "node-a")
	pod2 := newPod("default", "pod-2", "pod-uid-2", "node-a")
	claim1 := newClaim("default", "claim-1", "claim-uid-1",
		[]resourceapi.ResourceClaimConsumerReference{podRef("pod-1", "pod-uid-1")}, defaultResult("node-a"))
	claim2 := newClaim("default", "claim-2", "claim-uid-2",
		[]resourceapi.ResourceClaimConsumerReference{podRef("pod-2", "pod-uid-2")}, defaultResult("node-a"))
	env.kube.addPod(pod1)
	env.kube.addPod(pod2)
	env.kube.addClaim(claim1)
	env.kube.addClaim(claim2)

	if res := env.prepareClaim(claim1); res.Err != nil {
		t.Fatalf("prepare claim1: %v", res.Err)
	}
	if res := env.prepareClaim(claim2); res.Err != nil {
		t.Fatalf("prepare claim2: %v", res.Err)
	}
	st := env.readState()
	if len(st.Claims) != 2 || len(st.Pods) != 2 {
		t.Fatalf("state after prepare: %#v", st)
	}

	env.kube.removePod("default", "pod-1")
	if err := env.unprepareClaim(claim1); err != nil {
		t.Fatalf("unprepare claim1: %v", err)
	}
	if env.agent.isRegistered("pod-uid-1", "claim-uid-1") {
		t.Fatalf("claim1 registration remains")
	}
	if !env.agent.isRegistered("pod-uid-2", "claim-uid-2") {
		t.Fatalf("claim2 registration was removed")
	}
	st = env.readState()
	if len(st.Claims) != 1 || st.Claims["claim-uid-2"] == nil {
		t.Fatalf("state after unprepare claim1: %#v", st.Claims)
	}
	if _, ok := st.Pods["pod-uid-1"]; ok {
		t.Fatalf("pod-uid-1 still in state pods")
	}
	if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); err != nil {
		t.Fatalf("CDI spec removed while claim2 remains: %v", err)
	}

	// Idempotent repeated Unprepare for a claim absent from state must run the
	// agent fallback and keep the CDI spec because claim2 is still registered.
	if err := env.unprepareClaim(claim1); err != nil {
		t.Fatalf("second unprepare claim1: %v", err)
	}
	if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); err != nil {
		t.Fatalf("CDI spec removed by repeated Unprepare while claim2 remains: %v", err)
	}
	if !env.agent.isRegistered("pod-uid-2", "claim-uid-2") {
		t.Fatalf("claim2 registration lost")
	}

	env.kube.removePod("default", "pod-2")
	if err := env.unprepareClaim(claim2); err != nil {
		t.Fatalf("unprepare claim2: %v", err)
	}
	if pairs := env.agent.registeredPairs(); len(pairs) != 0 {
		t.Fatalf("agent pairs remain: %v", pairs)
	}
	st = env.readState()
	if len(st.Claims) != 0 || len(st.Pods) != 0 {
		t.Fatalf("state not empty after unprepare all: %#v", st)
	}
	if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); !os.IsNotExist(err) {
		t.Fatalf("CDI spec remains after unprepare all: %v", err)
	}

	if err := env.unprepareClaim(claim2); err != nil {
		t.Fatalf("repeated unprepare claim2: %v", err)
	}
	if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); !os.IsNotExist(err) {
		t.Fatalf("CDI spec recreated by repeated unprepare")
	}
}

func TestUnprepareSharedPodMultipleClaims(t *testing.T) {
	env := newTestEnv(t)
	pod := newPod("default", "pod-1", "pod-uid-1", "node-a")
	claim1 := newClaim("default", "claim-1", "claim-uid-1",
		[]resourceapi.ResourceClaimConsumerReference{podRef("pod-1", "pod-uid-1")}, defaultResult("node-a"))
	claim2 := newClaim("default", "claim-2", "claim-uid-2",
		[]resourceapi.ResourceClaimConsumerReference{podRef("pod-1", "pod-uid-1")}, defaultResult("node-a"))
	env.kube.addPod(pod)
	env.kube.addClaim(claim1)
	env.kube.addClaim(claim2)
	if res := env.prepareClaim(claim1); res.Err != nil {
		t.Fatal(res.Err)
	}
	if res := env.prepareClaim(claim2); res.Err != nil {
		t.Fatal(res.Err)
	}
	st := env.readState()
	ps := st.Pods["pod-uid-1"]
	if ps == nil || len(ps.Claims) != 2 || ps.Claims[0] != "claim-uid-1" || ps.Claims[1] != "claim-uid-2" {
		t.Fatalf("pod state claims = %#v", ps)
	}
	env.kube.removePod("default", "pod-1")
	if err := env.unprepareClaim(claim1); err != nil {
		t.Fatal(err)
	}
	if env.agent.isRegistered("pod-uid-1", "claim-uid-1") || !env.agent.isRegistered("pod-uid-1", "claim-uid-2") {
		t.Fatalf("agent registrations after unprepare claim1: %v", env.agent.registeredPairs())
	}
	st = env.readState()
	ps = st.Pods["pod-uid-1"]
	if ps == nil || len(ps.Claims) != 1 || ps.Claims[0] != "claim-uid-2" {
		t.Fatalf("pod state after unprepare claim1 = %#v", ps)
	}
	if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); err != nil {
		t.Fatalf("CDI spec removed with second claim active: %v", err)
	}
	if err := env.unprepareClaim(claim2); err != nil {
		t.Fatal(err)
	}
	if pairs := env.agent.registeredPairs(); len(pairs) != 0 {
		t.Fatalf("agent pairs remain: %v", pairs)
	}
	st = env.readState()
	if len(st.Claims) != 0 || len(st.Pods) != 0 {
		t.Fatalf("state after all unprepare: %#v", st)
	}
	if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); !os.IsNotExist(err) {
		t.Fatalf("CDI spec remains")
	}
}

func TestUnprepareFailureRetainsState(t *testing.T) {
	env := newTestEnv(t)
	pod := newPod("default", "pod-1", "pod-uid-1", "node-a")
	claim := newClaim("default", "claim-1", "claim-uid-1",
		[]resourceapi.ResourceClaimConsumerReference{podRef("pod-1", "pod-uid-1")}, defaultResult("node-a"))
	env.kube.addPod(pod)
	env.kube.addClaim(claim)
	if res := env.prepareClaim(claim); res.Err != nil {
		t.Fatal(res.Err)
	}
	env.kube.removePod("default", "pod-1")
	env.agent.setFailUnregister("pod-uid-1", "claim-uid-1", errors.New("agent unavailable"))
	err := env.unprepareClaim(claim)
	if err == nil || !strings.Contains(err.Error(), "注销 claim") {
		t.Fatalf("unprepare error = %v", err)
	}
	st := env.readState()
	if st.Claims["claim-uid-1"] == nil {
		t.Fatalf("state claim removed despite unregister failure")
	}
	if !env.agent.isRegistered("pod-uid-1", "claim-uid-1") {
		t.Fatalf("agent registration removed despite failure")
	}
	if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); err != nil {
		t.Fatalf("CDI spec removed despite failure: %v", err)
	}
	env.agent.setFailUnregister("pod-uid-1", "claim-uid-1", nil)
	if err := env.unprepareClaim(claim); err != nil {
		t.Fatalf("retry unprepare failed: %v", err)
	}
	if env.agent.isRegistered("pod-uid-1", "claim-uid-1") {
		t.Fatalf("agent registration remains after retry")
	}
	st = env.readState()
	if len(st.Claims) != 0 {
		t.Fatalf("state not cleared after retry: %#v", st.Claims)
	}
	if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); !os.IsNotExist(err) {
		t.Fatalf("CDI spec remains after retry")
	}
}

func TestUnprepareFallbackCleanup(t *testing.T) {
	t.Run("cleans stale pair and keeps CDI while other registration remains", func(t *testing.T) {
		env := newTestEnv(t)
		env.agent.preRegister("pod-x", "claim-stale")
		env.agent.preRegister("pod-y", "claim-other")
		if err := cdi.Write(env.cdiDir, 995); err != nil {
			t.Fatal(err)
		}
		claim := newClaim("default", "claim-stale", "claim-stale", nil)
		if err := env.unprepareClaim(claim); err != nil {
			t.Fatalf("unprepare fallback: %v", err)
		}
		if env.agent.isRegistered("pod-x", "claim-stale") {
			t.Fatalf("stale pair not removed")
		}
		if !env.agent.isRegistered("pod-y", "claim-other") {
			t.Fatalf("other pair removed")
		}
		if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); err != nil {
			t.Fatalf("CDI spec removed while other registration remains: %v", err)
		}
	})

	t.Run("cleans stale pair and removes CDI when nothing remains", func(t *testing.T) {
		env := newTestEnv(t)
		env.agent.preRegister("pod-x", "claim-stale")
		if err := cdi.Write(env.cdiDir, 995); err != nil {
			t.Fatal(err)
		}
		claim := newClaim("default", "claim-stale", "claim-stale", nil)
		if err := env.unprepareClaim(claim); err != nil {
			t.Fatalf("unprepare fallback: %v", err)
		}
		if pairs := env.agent.registeredPairs(); len(pairs) != 0 {
			t.Fatalf("agent pairs remain: %v", pairs)
		}
		if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); !os.IsNotExist(err) {
			t.Fatalf("CDI spec not removed: %v", err)
		}
	})

	t.Run("no registrations removes orphan CDI", func(t *testing.T) {
		env := newTestEnv(t)
		if err := cdi.Write(env.cdiDir, 995); err != nil {
			t.Fatal(err)
		}
		claim := newClaim("default", "claim-none", "claim-none", nil)
		if err := env.unprepareClaim(claim); err != nil {
			t.Fatalf("unprepare fallback: %v", err)
		}
		if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); !os.IsNotExist(err) {
			t.Fatalf("orphan CDI spec not removed: %v", err)
		}
	})

	t.Run("agent status failure returns error", func(t *testing.T) {
		env := newTestEnv(t)
		env.agent.setStatusErr(errors.New("agent down"))
		claim := newClaim("default", "claim-missing", "claim-missing", nil)
		err := env.unprepareClaim(claim)
		if err == nil || !strings.Contains(err.Error(), "回退查询 agent 状态失败") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("fallback unregister failure returns error and retries", func(t *testing.T) {
		env := newTestEnv(t)
		env.agent.preRegister("pod-x", "claim-stale")
		if err := cdi.Write(env.cdiDir, 995); err != nil {
			t.Fatal(err)
		}
		env.agent.setFailUnregister("pod-x", "claim-stale", errors.New("unregister failed"))
		claim := newClaim("default", "claim-stale", "claim-stale", nil)
		err := env.unprepareClaim(claim)
		if err == nil || !strings.Contains(err.Error(), "回退清理") {
			t.Fatalf("error = %v", err)
		}
		if !env.agent.isRegistered("pod-x", "claim-stale") {
			t.Fatalf("pair disappeared despite failure")
		}
		if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); err != nil {
			t.Fatalf("CDI spec removed despite failure: %v", err)
		}
		env.agent.setFailUnregister("pod-x", "claim-stale", nil)
		if err := env.unprepareClaim(claim); err != nil {
			t.Fatalf("retry failed: %v", err)
		}
		if pairs := env.agent.registeredPairs(); len(pairs) != 0 {
			t.Fatalf("pairs remain after retry: %v", pairs)
		}
		if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); !os.IsNotExist(err) {
			t.Fatalf("CDI spec remains after retry")
		}
	})
}

func TestUnprepareEmptyUIDError(t *testing.T) {
	env := newTestEnv(t)
	results, err := env.plugin.UnprepareResourceClaims(env.ctx(), []kubeletplugin.NamespacedObject{{
		NamespacedName: types.NamespacedName{Namespace: "default", Name: "claim-1"},
	}})
	if err != nil {
		t.Fatalf("top-level error: %v", err)
	}
	if e := results[""]; e == nil || !strings.Contains(e.Error(), "UID 为空") {
		t.Fatalf("result error = %v", e)
	}
}

func TestPluginRestartSameBoot(t *testing.T) {
	env := newTestEnv(t)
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

	cfg2 := env.cfg
	cfg2.KubeClient = env.kube
	cfg2.Agent = env.agent
	p2, err := New(cfg2)
	if err != nil {
		t.Fatalf("restart New: %v", err)
	}
	if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); err != nil {
		t.Fatalf("restart did not repair missing CDI spec: %v", err)
	}
	st, _, err := readStateFile(stateFilePath(env.stateDir))
	if err != nil || st.Claims["claim-uid-1"] == nil {
		t.Fatalf("state lost on same-boot restart: %#v err=%v", st, err)
	}
	env.kube.removePod("default", "pod-1")
	p2.SetPublisher(env.pub)
	results, err := p2.UnprepareResourceClaims(env.ctx(), []kubeletplugin.NamespacedObject{{
		NamespacedName: types.NamespacedName{Namespace: "default", Name: "claim-1"},
		UID:            "claim-uid-1",
	}})
	if err != nil {
		t.Fatalf("unprepare after restart top-level: %v", err)
	}
	if e := results["claim-uid-1"]; e != nil {
		t.Fatalf("unprepare after restart: %v", e)
	}
	if pairs := env.agent.registeredPairs(); len(pairs) != 0 {
		t.Fatalf("agent pairs remain after restart unprepare: %v", pairs)
	}
	st = env.readState()
	if len(st.Claims) != 0 || len(st.Pods) != 0 {
		t.Fatalf("state not empty after restart unprepare: %#v", st)
	}
	if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); !os.IsNotExist(err) {
		t.Fatalf("CDI spec remains after restart unprepare")
	}
}

func TestPluginRestartBootMismatchClearsStateAndCDI(t *testing.T) {
	env := newTestEnv(t)
	pod := newPod("default", "pod-1", "pod-uid-1", "node-a")
	claim := newClaim("default", "claim-1", "claim-uid-1",
		[]resourceapi.ResourceClaimConsumerReference{podRef("pod-1", "pod-uid-1")}, defaultResult("node-a"))
	env.kube.addPod(pod)
	env.kube.addClaim(claim)
	if res := env.prepareClaim(claim); res.Err != nil {
		t.Fatal(res.Err)
	}
	if err := os.WriteFile(env.bootFile, []byte("boot-2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	freshAgent := newFakeAgent()
	cfg2 := env.cfg
	cfg2.KubeClient = env.kube
	cfg2.Agent = freshAgent
	p2, err := New(cfg2)
	if err != nil {
		t.Fatalf("New after reboot: %v", err)
	}
	if p2 == nil {
		t.Fatal("nil plugin")
	}
	st := env.readState()
	if st.BootID != "boot-2" || st.Version != StateVersion {
		t.Fatalf("state after reboot = %#v", st)
	}
	if len(st.Claims) != 0 || len(st.Pods) != 0 {
		t.Fatalf("state not cleared after reboot: %#v", st)
	}
	if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); !os.IsNotExist(err) {
		t.Fatalf("CDI spec not removed after reboot: %v", err)
	}
	if len(freshAgent.registerCallList()) != 0 || len(freshAgent.unregisterCallList()) != 0 {
		t.Fatalf("unexpected agent calls on boot reset")
	}
}

func TestNewStateErrors(t *testing.T) {
	t.Run("corrupt state", func(t *testing.T) {
		env := newTestEnv(t)
		if err := os.WriteFile(stateFilePath(env.stateDir), []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := env.cfg
		cfg.KubeClient = env.kube
		cfg.Agent = env.agent
		if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "解码状态文件") {
			t.Fatalf("New error = %v, want decode error", err)
		}
	})

	t.Run("unsupported state version", func(t *testing.T) {
		env := newTestEnv(t)
		content := `{"bootID":"boot-1","version":2,"claims":{},"pods":{}}`
		if err := os.WriteFile(stateFilePath(env.stateDir), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := env.cfg
		cfg.KubeClient = env.kube
		cfg.Agent = env.agent
		if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "不受支持") {
			t.Fatalf("New error = %v, want unsupported version", err)
		}
	})

	t.Run("missing state file creates empty state", func(t *testing.T) {
		env := newTestEnv(t)
		if err := os.Remove(stateFilePath(env.stateDir)); err != nil {
			t.Fatal(err)
		}
		cfg := env.cfg
		cfg.KubeClient = env.kube
		cfg.Agent = env.agent
		if _, err := New(cfg); err != nil {
			t.Fatalf("New with missing state: %v", err)
		}
		st := env.readState()
		if st.BootID != "boot-1" || len(st.Claims) != 0 {
			t.Fatalf("recreated state = %#v", st)
		}
	})

	t.Run("missing boot ID file", func(t *testing.T) {
		env := newTestEnv(t)
		cfg := env.cfg
		cfg.KubeClient = env.kube
		cfg.Agent = env.agent
		cfg.BootIDPath = filepath.Join(t.TempDir(), "missing-boot-id")
		if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "boot ID") {
			t.Fatalf("New error = %v, want boot ID error", err)
		}
	})
}

func TestPrepareStateFilePermissionsAndNoTempFiles(t *testing.T) {
	env := newTestEnv(t)
	pod := newPod("default", "pod-1", "pod-uid-1", "node-a")
	claim := newClaim("default", "claim-1", "claim-uid-1",
		[]resourceapi.ResourceClaimConsumerReference{podRef("pod-1", "pod-uid-1")}, defaultResult("node-a"))
	env.kube.addPod(pod)
	env.kube.addClaim(claim)
	if res := env.prepareClaim(claim); res.Err != nil {
		t.Fatal(res.Err)
	}
	path := stateFilePath(env.stateDir)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("state mode = %04o, want 0600", perm)
	}
	entries, err := os.ReadDir(env.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".tmp-") {
			t.Errorf("temporary state file left behind: %s", entry.Name())
		}
	}
}

func TestPrepareBatchPerClaimErrors(t *testing.T) {
	env := newTestEnv(t)
	badClaim := newClaim("default", "claim-bad", "claim-uid-bad", nil, defaultResult("node-a"))
	goodPod := newPod("default", "pod-good", "pod-uid-good", "node-a")
	goodClaim := newClaim("default", "claim-good", "claim-uid-good",
		[]resourceapi.ResourceClaimConsumerReference{podRef("pod-good", "pod-uid-good")}, defaultResult("node-a"))
	env.kube.addPod(goodPod)
	env.kube.addClaim(badClaim)
	env.kube.addClaim(goodClaim)

	result, err := env.plugin.PrepareResourceClaims(env.ctx(), []*resourceapi.ResourceClaim{badClaim, goodClaim})
	if err != nil {
		t.Fatalf("top-level error: %v", err)
	}
	if len(result) != 2 {
		t.Fatalf("result entries = %d, want 2", len(result))
	}
	if result[badClaim.UID].Err == nil || !strings.Contains(result[badClaim.UID].Err.Error(), "没有 pod 预留") {
		t.Fatalf("bad claim error = %v", result[badClaim.UID].Err)
	}
	if result[goodClaim.UID].Err != nil {
		t.Fatalf("good claim error = %v", result[goodClaim.UID].Err)
	}
	if len(result[goodClaim.UID].Devices) != 1 {
		t.Fatalf("good claim devices = %#v", result[goodClaim.UID].Devices)
	}
	st := env.readState()
	if _, ok := st.Claims["claim-uid-bad"]; ok {
		t.Fatalf("bad claim recorded in state")
	}
	if st.Claims["claim-uid-good"] == nil {
		t.Fatalf("good claim missing from state")
	}
	if !env.agent.isRegistered("pod-uid-good", "claim-uid-good") {
		t.Fatalf("good claim not registered")
	}
	if len(env.agent.registeredPairs()) != 1 {
		t.Fatalf("agent pairs = %v", env.agent.registeredPairs())
	}
	if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); err != nil {
		t.Fatalf("CDI spec missing for good claim: %v", err)
	}
	events := env.kube.eventList()
	if len(events) != 1 || !strings.Contains(events[0].Message, "claimUID=claim-uid-bad") {
		t.Fatalf("events = %#v, want only bad claim event", events)
	}
}

func TestUnprepareBatchPerClaimErrors(t *testing.T) {
	env := newTestEnv(t)
	pod1 := newPod("default", "pod-1", "pod-uid-1", "node-a")
	pod2 := newPod("default", "pod-2", "pod-uid-2", "node-a")
	claim1 := newClaim("default", "claim-1", "claim-uid-1",
		[]resourceapi.ResourceClaimConsumerReference{podRef("pod-1", "pod-uid-1")}, defaultResult("node-a"))
	claim2 := newClaim("default", "claim-2", "claim-uid-2",
		[]resourceapi.ResourceClaimConsumerReference{podRef("pod-2", "pod-uid-2")}, defaultResult("node-a"))
	env.kube.addPod(pod1)
	env.kube.addPod(pod2)
	env.kube.addClaim(claim1)
	env.kube.addClaim(claim2)
	if res := env.prepareClaim(claim1); res.Err != nil {
		t.Fatal(res.Err)
	}
	if res := env.prepareClaim(claim2); res.Err != nil {
		t.Fatal(res.Err)
	}
	env.kube.removePod("default", "pod-1")
	env.kube.removePod("default", "pod-2")
	env.agent.setFailUnregister("pod-uid-1", "claim-uid-1", errors.New("agent fail"))

	result, err := env.plugin.UnprepareResourceClaims(env.ctx(), []kubeletplugin.NamespacedObject{
		{NamespacedName: types.NamespacedName{Namespace: "default", Name: "claim-1"}, UID: "claim-uid-1"},
		{NamespacedName: types.NamespacedName{Namespace: "default", Name: "claim-2"}, UID: "claim-uid-2"},
	})
	if err != nil {
		t.Fatalf("top-level error: %v", err)
	}
	if result["claim-uid-1"] == nil || !strings.Contains(result["claim-uid-1"].Error(), "注销 claim") {
		t.Fatalf("claim1 unprepare error = %v", result["claim-uid-1"])
	}
	if result["claim-uid-2"] != nil {
		t.Fatalf("claim2 unprepare error = %v", result["claim-uid-2"])
	}
	st := env.readState()
	if st.Claims["claim-uid-1"] == nil {
		t.Fatalf("failed claim1 removed from state")
	}
	if st.Claims["claim-uid-2"] != nil {
		t.Fatalf("successful claim2 still in state")
	}
	if !env.agent.isRegistered("pod-uid-1", "claim-uid-1") {
		t.Fatalf("claim1 agent registration removed")
	}
	if env.agent.isRegistered("pod-uid-2", "claim-uid-2") {
		t.Fatalf("claim2 agent registration remains")
	}
	if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); err != nil {
		t.Fatalf("CDI spec removed while claim1 remains: %v", err)
	}
}
