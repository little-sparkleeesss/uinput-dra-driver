package plugin

import (
	"os"
	"testing"

	resourceapi "k8s.io/api/resource/v1"

	"uinput-dra-driver/internal/cdi"
)

// A ResourceClaim can be shared by multiple Pods on the same node. Kubelet
// sends Prepare once per claim (not per Pod), so all local reserved pods must
// be registered, and Unprepare for one departing Pod must keep other active
// Pods registered.
func TestSharedClaimMultiplePodsPrepareAndUnprepare(t *testing.T) {
	env := newTestEnv(t)
	pod1 := newPod("default", "pod-1", "pod-uid-1", "node-a")
	pod2 := newPod("default", "pod-2", "pod-uid-2", "node-a")
	claim := newClaim("default", "shared-claim", "shared-uid",
		[]resourceapi.ResourceClaimConsumerReference{
			podRef("pod-1", "pod-uid-1"),
			podRef("pod-2", "pod-uid-2"),
		}, defaultResult("node-a"))
	env.kube.addPod(pod1)
	env.kube.addPod(pod2)
	env.kube.addClaim(claim)

	if res := env.prepareClaim(claim); res.Err != nil {
		t.Fatalf("prepare shared claim: %v", res.Err)
	}
	for _, pod := range []string{"pod-uid-1", "pod-uid-2"} {
		if !env.agent.isRegistered(pod, "shared-uid") {
			t.Fatalf("pod %s not registered for shared claim: %v", pod, env.agent.registeredPairs())
		}
	}
	st := env.readState()
	if got := st.Claims["shared-uid"].Pods; len(got) != 2 {
		t.Fatalf("state claim pods = %v, want both pods", got)
	}

	// Pod 1 is deleted; kubelet Unprepare carries only the claim UID. Pod 2
	// remains active and must stay registered.
	env.kube.removePod("default", "pod-1")
	if err := env.unprepareClaim(claim); err != nil {
		t.Fatalf("unprepare after pod-1 deletion: %v", err)
	}
	if env.agent.isRegistered("pod-uid-1", "shared-uid") {
		t.Fatalf("departed pod-1 still registered")
	}
	if !env.agent.isRegistered("pod-uid-2", "shared-uid") {
		t.Fatalf("active pod-2 was unregistered during pod-1 unprepare")
	}
	st = env.readState()
	if rec := st.Claims["shared-uid"]; rec == nil || len(rec.Pods) != 1 || rec.Pods[0] != "pod-uid-2" {
		t.Fatalf("state after partial unprepare = %#v", st.Claims["shared-uid"])
	}
	if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); err != nil {
		t.Fatalf("CDI spec removed while pod-2 active: %v", err)
	}

	// Second pod now goes away: all state/CDI is cleaned.
	env.kube.removePod("default", "pod-2")
	if err := env.unprepareClaim(claim); err != nil {
		t.Fatalf("unprepare after pod-2 deletion: %v", err)
	}
	if pairs := env.agent.registeredPairs(); len(pairs) != 0 {
		t.Fatalf("agent pairs remain: %v", pairs)
	}
	st = env.readState()
	if len(st.Claims) != 0 || len(st.Pods) != 0 {
		t.Fatalf("state not empty: %#v", st)
	}
	if _, err := os.Stat(cdi.SpecPath(env.cdiDir)); !os.IsNotExist(err) {
		t.Fatalf("CDI spec remains after all pods gone")
	}
}

// When a claim is prepared for pod-1 and later becomes reserved for pod-2 on
// the same node, kubelet does not call Prepare again; reconciliation must
// register the newly reserved pod.
func TestReconcileRegistersNewlyReservedPodForSharedClaim(t *testing.T) {
	env := newTestEnv(t)
	pod1 := newPod("default", "pod-1", "pod-uid-1", "node-a")
	pod2 := newPod("default", "pod-2", "pod-uid-2", "node-a")
	claim := newClaim("default", "shared-claim", "shared-uid",
		[]resourceapi.ResourceClaimConsumerReference{
			podRef("pod-1", "pod-uid-1"),
		}, defaultResult("node-a"))
	env.kube.addPod(pod1)
	env.kube.addClaim(claim)
	if res := env.prepareClaim(claim); res.Err != nil {
		t.Fatalf("prepare: %v", res.Err)
	}
	if !env.agent.isRegistered("pod-uid-1", "shared-uid") {
		t.Fatalf("pod-1 not registered")
	}

	// Pod-2 becomes a consumer and is scheduled on this node.
	env.kube.addPod(pod2)
	claim2 := claim.DeepCopy()
	claim2.Status.ReservedFor = append(claim2.Status.ReservedFor, podRef("pod-2", "pod-uid-2"))
	env.kube.addClaim(claim2)

	env.plugin.ReconcileOnce(env.ctx())
	if !env.agent.isRegistered("pod-uid-2", "shared-uid") {
		t.Fatalf("reconcile did not register newly reserved pod-2: %v", env.agent.registeredPairs())
	}
	if !env.agent.isRegistered("pod-uid-1", "shared-uid") {
		t.Fatalf("reconcile lost pod-1 registration")
	}
	st := env.readState()
	if rec := st.Claims["shared-uid"]; rec == nil || len(rec.Pods) != 2 {
		t.Fatalf("state claim pods = %#v, want 2", rec)
	}
}
