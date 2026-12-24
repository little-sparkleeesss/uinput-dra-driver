package plugin

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"

	"uinput-dra-driver/internal/cdi"
)

func setupPreparedClaim(t *testing.T) (*testEnv, *corev1.Pod, *resourceapi.ResourceClaim) {
	t.Helper()
	env := newTestEnv(t)
	pod := newPod("default", "pod-1", "pod-uid-1", "node-a")
	claim := newClaim("default", "claim-1", "claim-uid-1",
		[]resourceapi.ResourceClaimConsumerReference{podRef("pod-1", "pod-uid-1")}, defaultResult("node-a"))
	env.kube.addPod(pod)
	env.kube.addClaim(claim)
	if res := env.prepareClaim(claim); res.Err != nil {
		t.Fatalf("initial Prepare failed: %v", res.Err)
	}
	if !env.agent.isRegistered("pod-uid-1", "claim-uid-1") {
		t.Fatalf("initial agent registration missing")
	}
	if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); err != nil {
		t.Fatalf("initial CDI spec missing: %v", err)
	}
	return env, pod, claim
}

func assertClaimCleaned(t *testing.T, env *testEnv, claimUID string) {
	t.Helper()
	st := env.readState()
	if _, ok := st.Claims[claimUID]; ok {
		t.Fatalf("state still contains claim %s: %#v", claimUID, st.Claims)
	}
	for _, pair := range env.agent.registeredPairs() {
		if pair.claimUID == claimUID {
			t.Fatalf("agent still has pair for claim %s: %v", claimUID, pair)
		}
	}
}

func TestReconcileCleanupTriggers(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*testEnv, *corev1.Pod, *resourceapi.ResourceClaim)
	}{
		{
			name: "claim deleted",
			mutate: func(env *testEnv, _ *corev1.Pod, _ *resourceapi.ResourceClaim) {
				env.kube.deleteClaim("default", "claim-1")
			},
		},
		{
			name: "claim UID replaced",
			mutate: func(env *testEnv, _ *corev1.Pod, _ *resourceapi.ResourceClaim) {
				env.kube.modifyClaim("default", "claim-1", func(c *resourceapi.ResourceClaim) {
					c.UID = "new-claim-uid"
				})
			},
		},
		{
			name: "claim unallocated",
			mutate: func(env *testEnv, _ *corev1.Pod, _ *resourceapi.ResourceClaim) {
				env.kube.modifyClaim("default", "claim-1", func(c *resourceapi.ResourceClaim) {
					c.Status.Allocation = nil
				})
			},
		},
		{
			name: "claim has no driver results",
			mutate: func(env *testEnv, _ *corev1.Pod, _ *resourceapi.ResourceClaim) {
				env.kube.modifyClaim("default", "claim-1", func(c *resourceapi.ResourceClaim) {
					c.Status.Allocation.Devices.Results = []resourceapi.DeviceRequestAllocationResult{{
						Request: "x", Driver: "other.driver", Pool: "other-pool", Device: "other-dev",
					}}
				})
			},
		},
		{
			name: "pod deleted",
			mutate: func(env *testEnv, _ *corev1.Pod, _ *resourceapi.ResourceClaim) {
				env.kube.deletePod("default", "pod-1")
			},
		},
		{
			name: "pod moved to other node",
			mutate: func(env *testEnv, pod *corev1.Pod, _ *resourceapi.ResourceClaim) {
				moved := pod.DeepCopy()
				moved.Spec.NodeName = "node-b"
				env.kube.updatePod(moved)
			},
		},
		{
			name: "pod UID changed",
			mutate: func(env *testEnv, pod *corev1.Pod, _ *resourceapi.ResourceClaim) {
				replaced := pod.DeepCopy()
				replaced.UID = "pod-new-uid"
				env.kube.updatePod(replaced)
			},
		},
		{
			name: "podgroup reservation added",
			mutate: func(env *testEnv, _ *corev1.Pod, _ *resourceapi.ResourceClaim) {
				env.kube.modifyClaim("default", "claim-1", func(c *resourceapi.ResourceClaim) {
					c.Status.ReservedFor = append(c.Status.ReservedFor, resourceapi.ResourceClaimConsumerReference{
						APIGroup: "scheduling.k8s.io", Resource: "podgroups", Name: "group-1", UID: "group-uid-1",
					})
				})
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env, pod, claim := setupPreparedClaim(t)
			tc.mutate(env, pod, claim)
			env.plugin.ReconcileOnce(env.ctx())
			assertClaimCleaned(t, env, "claim-uid-1")
			st := env.readState()
			if len(st.Claims) != 0 || len(st.Pods) != 0 {
				t.Fatalf("state not empty after cleanup: %#v", st)
			}
			if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); !os.IsNotExist(err) {
				t.Fatalf("CDI spec remains after cleanup: %v", err)
			}
			if events := env.kube.eventList(); len(events) != 0 {
				t.Fatalf("unexpected events from reconcile: %#v", events)
			}
		})
	}
}

func TestReconcileAPIErrorsKeepState(t *testing.T) {
	t.Run("claim get error", func(t *testing.T) {
		env, _, _ := setupPreparedClaim(t)
		env.kube.setClaimErr("default", "claim-1", errors.New("api down"))
		env.plugin.ReconcileOnce(env.ctx())
		st := env.readState()
		if st.Claims["claim-uid-1"] == nil {
			t.Fatalf("claim removed despite API error")
		}
		if !env.agent.isRegistered("pod-uid-1", "claim-uid-1") {
			t.Fatalf("agent registration removed despite API error")
		}
		if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); err != nil {
			t.Fatalf("CDI spec removed despite API error: %v", err)
		}
	})

	t.Run("pod get error", func(t *testing.T) {
		env, _, _ := setupPreparedClaim(t)
		env.kube.setPodErr("default", "pod-1", errors.New("pod api down"))
		env.plugin.ReconcileOnce(env.ctx())
		st := env.readState()
		if st.Claims["claim-uid-1"] == nil {
			t.Fatalf("claim removed despite pod API error")
		}
		if !env.agent.isRegistered("pod-uid-1", "claim-uid-1") {
			t.Fatalf("agent registration removed despite pod API error")
		}
		if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); err != nil {
			t.Fatalf("CDI spec removed despite pod API error: %v", err)
		}
	})
}

func TestReconcileUnregisterFailureRetries(t *testing.T) {
	env, _, _ := setupPreparedClaim(t)
	env.kube.deleteClaim("default", "claim-1")
	env.agent.setFailUnregister("pod-uid-1", "claim-uid-1", errors.New("agent failure"))
	env.plugin.ReconcileOnce(env.ctx())
	st := env.readState()
	if st.Claims["claim-uid-1"] == nil {
		t.Fatalf("claim removed despite unregister failure")
	}
	if !env.agent.isRegistered("pod-uid-1", "claim-uid-1") {
		t.Fatalf("agent registration removed despite failure")
	}
	if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); err != nil {
		t.Fatalf("CDI spec removed despite failure: %v", err)
	}

	env.agent.setFailUnregister("pod-uid-1", "claim-uid-1", nil)
	env.plugin.ReconcileOnce(env.ctx())
	st = env.readState()
	if len(st.Claims) != 0 || len(st.Pods) != 0 {
		t.Fatalf("state not cleaned on retry: %#v", st)
	}
	if pairs := env.agent.registeredPairs(); len(pairs) != 0 {
		t.Fatalf("agent pairs remain on retry: %v", pairs)
	}
	if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); !os.IsNotExist(err) {
		t.Fatalf("CDI spec remains on retry")
	}
}

func TestReconcilePartialPodRemoval(t *testing.T) {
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
		t.Fatal(res.Err)
	}
	if len(env.agent.registeredPairs()) != 2 {
		t.Fatalf("initial pairs = %v", env.agent.registeredPairs())
	}

	// Pod 2 is no longer reserved for this claim.
	env.kube.modifyClaim("default", "claim-1", func(c *resourceapi.ResourceClaim) {
		c.Status.ReservedFor = []resourceapi.ResourceClaimConsumerReference{podRef("pod-1", "pod-uid-1")}
	})
	env.plugin.ReconcileOnce(env.ctx())

	if !env.agent.isRegistered("pod-uid-1", "claim-uid-1") {
		t.Fatalf("pod-1 registration removed")
	}
	if env.agent.isRegistered("pod-uid-2", "claim-uid-1") {
		t.Fatalf("pod-2 registration not removed")
	}
	st := env.readState()
	rec := st.Claims["claim-uid-1"]
	if rec == nil {
		t.Fatalf("claim removed on partial update")
	}
	if len(rec.Pods) != 1 || rec.Pods[0] != "pod-uid-1" {
		t.Fatalf("claim pods after reconcile = %v", rec.Pods)
	}
	if len(st.Pods) != 1 {
		t.Fatalf("state pods = %#v", st.Pods)
	}
	if ps := st.Pods["pod-uid-1"]; ps == nil || len(ps.Claims) != 1 || ps.Claims[0] != "claim-uid-1" {
		t.Fatalf("pod state = %#v", ps)
	}
	if _, ok := st.Pods["pod-uid-2"]; ok {
		t.Fatalf("pod-2 still in state pods")
	}
	if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); err != nil {
		t.Fatalf("CDI spec removed on partial update: %v", err)
	}
}

func TestReconcileStaleAgentPairs(t *testing.T) {
	env, _, _ := setupPreparedClaim(t)
	env.agent.preRegister("pod-stale", "claim-stale")
	env.agent.preRegister("pod-stale", "claim-stale-2")
	env.agent.preRegister("pod-stale-2", "claim-other")
	// A stale pod paired with a still-valid claim must also be removed.
	env.agent.preRegister("pod-stale-3", "claim-uid-1")

	env.plugin.ReconcileOnce(env.ctx())

	if !env.agent.isRegistered("pod-uid-1", "claim-uid-1") {
		t.Fatalf("valid registration removed")
	}
	for _, pair := range []agentPair{
		{podUID: "pod-stale", claimUID: "claim-stale"},
		{podUID: "pod-stale", claimUID: "claim-stale-2"},
		{podUID: "pod-stale-2", claimUID: "claim-other"},
		{podUID: "pod-stale-3", claimUID: "claim-uid-1"},
	} {
		if env.agent.isRegistered(pair.podUID, pair.claimUID) {
			t.Fatalf("stale pair %v not removed", pair)
		}
	}
	st := env.readState()
	if st.Claims["claim-uid-1"] == nil {
		t.Fatalf("valid state claim removed")
	}
}

func TestReconcileRepairsMissingAgentRegistrations(t *testing.T) {
	t.Run("agent state lost", func(t *testing.T) {
		env, _, _ := setupPreparedClaim(t)
		env.agent.clearRegistrations()
		env.plugin.ReconcileOnce(env.ctx())
		if !env.agent.isRegistered("pod-uid-1", "claim-uid-1") {
			t.Fatalf("missing agent registration not repaired")
		}
		st := env.readState()
		if st.Claims["claim-uid-1"] == nil {
			t.Fatalf("plugin state changed unexpectedly: %#v", st)
		}
		if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); err != nil {
			t.Fatalf("CDI spec missing after repair: %v", err)
		}
	})

	t.Run("repair retries after agent failure", func(t *testing.T) {
		env, _, _ := setupPreparedClaim(t)
		env.agent.clearRegistrations()
		env.agent.setFailRegister("pod-uid-1", "claim-uid-1", errors.New("agent busy"))
		env.plugin.ReconcileOnce(env.ctx())
		if env.agent.isRegistered("pod-uid-1", "claim-uid-1") {
			t.Fatalf("registration succeeded despite injected failure")
		}
		env.agent.setFailRegister("pod-uid-1", "claim-uid-1", nil)
		env.plugin.ReconcileOnce(env.ctx())
		if !env.agent.isRegistered("pod-uid-1", "claim-uid-1") {
			t.Fatalf("registration not repaired on retry")
		}
	})
}

func TestReconcileEmptyStateCleansStalePairsAndCDI(t *testing.T) {
	env := newTestEnv(t)
	env.agent.preRegister("pod-a", "claim-a")
	env.agent.preRegister("pod-b", "claim-b")
	if err := cdi.Write(env.cdiDir, 995); err != nil {
		t.Fatal(err)
	}
	env.plugin.ReconcileOnce(env.ctx())
	if pairs := env.agent.registeredPairs(); len(pairs) != 0 {
		t.Fatalf("stale pairs remain: %v", pairs)
	}
	if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); !os.IsNotExist(err) {
		t.Fatalf("orphan CDI spec remains: %v", err)
	}
	st := env.readState()
	if len(st.Claims) != 0 || len(st.Pods) != 0 {
		t.Fatalf("state changed unexpectedly: %#v", st)
	}
}

func TestReconcileCDIRepairAndOrphanRemoval(t *testing.T) {
	t.Run("repairs missing CDI with existing claims", func(t *testing.T) {
		env, _, _ := setupPreparedClaim(t)
		if err := os.Remove(cdi.SpecPath(env.cdiDir)); err != nil {
			t.Fatal(err)
		}
		env.plugin.ReconcileOnce(env.ctx())
		data, err := os.ReadFile(cdi.SpecPath(env.cdiDir))
		if err != nil {
			t.Fatalf("CDI spec not repaired: %v", err)
		}
		want, _ := cdi.Marshal(995)
		if !bytes.Equal(data, want) {
			t.Fatalf("repaired CDI spec mismatch")
		}
	})

	t.Run("removes orphan CDI with no claims", func(t *testing.T) {
		env := newTestEnv(t)
		if err := cdi.Write(env.cdiDir, 995); err != nil {
			t.Fatal(err)
		}
		env.plugin.ReconcileOnce(env.ctx())
		if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); !os.IsNotExist(err) {
			t.Fatalf("orphan CDI spec not removed: %v", err)
		}
	})

	t.Run("host prerequisite failure skips CDI rewrite but keeps claims", func(t *testing.T) {
		env, _, _ := setupPreparedClaim(t)
		if err := os.Remove(cdi.SpecPath(env.cdiDir)); err != nil {
			t.Fatal(err)
		}
		delete(env.hostFS.stats, "/dev/uinput")
		env.plugin.ReconcileOnce(env.ctx())
		if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); !os.IsNotExist(err) {
			t.Fatalf("CDI spec written despite host prerequisite failure")
		}
		st := env.readState()
		if st.Claims["claim-uid-1"] == nil {
			t.Fatalf("claim cleaned despite host prerequisite failure")
		}
		env.hostFS.stats["/dev/uinput"] = charInfo(10, 223, 0, 0o660)
		env.plugin.ReconcileOnce(env.ctx())
		if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); err != nil {
			t.Fatalf("CDI spec not repaired after host recovery: %v", err)
		}
	})
}

func TestReconcilePreservesValidClaimAndOtherClaims(t *testing.T) {
	t.Run("valid claim state unchanged", func(t *testing.T) {
		env, _, _ := setupPreparedClaim(t)
		before, err := os.ReadFile(stateFilePath(env.stateDir))
		if err != nil {
			t.Fatal(err)
		}
		env.plugin.ReconcileOnce(env.ctx())
		after, err := os.ReadFile(stateFilePath(env.stateDir))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(before, after) {
			t.Fatalf("state changed for valid claim:\n%s\nvs\n%s", before, after)
		}
		if !env.agent.isRegistered("pod-uid-1", "claim-uid-1") {
			t.Fatalf("valid registration removed")
		}
		if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); err != nil {
			t.Fatalf("CDI spec removed: %v", err)
		}
	})

	t.Run("only stale claim cleaned among multiple", func(t *testing.T) {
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
		env.kube.deleteClaim("default", "claim-1")
		env.plugin.ReconcileOnce(env.ctx())

		st := env.readState()
		if _, ok := st.Claims["claim-uid-1"]; ok {
			t.Fatalf("stale claim-1 remains")
		}
		if st.Claims["claim-uid-2"] == nil {
			t.Fatalf("valid claim-2 removed")
		}
		if env.agent.isRegistered("pod-uid-1", "claim-uid-1") {
			t.Fatalf("stale agent pair remains")
		}
		if !env.agent.isRegistered("pod-uid-2", "claim-uid-2") {
			t.Fatalf("valid agent pair removed")
		}
		if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); err != nil {
			t.Fatalf("CDI spec removed while claim-2 remains: %v", err)
		}
		if !strings.Contains(string(mustReadFile(t, stateFilePath(env.stateDir))), "claim-uid-2") {
			t.Fatalf("state file missing valid claim")
		}
	})
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestStartStopLoops(t *testing.T) {
	env := newTestEnv(t, func(cfg *Config) {
		cfg.PublishInterval = 20 * time.Millisecond
		cfg.ReconcileInterval = 20 * time.Millisecond
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := env.plugin.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := env.plugin.Start(ctx); err == nil {
		t.Fatalf("second Start succeeded unexpectedly")
	}
	deadline := time.Now().Add(2 * time.Second)
	for env.pub.callCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("publish loop did not publish")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(env.pub.call(0).Pools) != 1 {
		t.Fatalf("first publish did not contain device: %#v", env.pub.call(0))
	}
	// Let the reconcile loop run at least once.
	deadline = time.Now().Add(2 * time.Second)
	for {
		env.agent.mu.Lock()
		statusCalls := env.agent.statusCalls
		env.agent.mu.Unlock()
		if statusCalls >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("loops did not run (status calls=%d)", statusCalls)
		}
		time.Sleep(5 * time.Millisecond)
	}
	env.plugin.Stop()
	callsAfterStop := env.pub.callCount()
	time.Sleep(60 * time.Millisecond)
	if got := env.pub.callCount(); got != callsAfterStop {
		t.Fatalf("publish loop still running after Stop: %d -> %d", callsAfterStop, got)
	}
	env.plugin.Stop()
	cancel()
}
