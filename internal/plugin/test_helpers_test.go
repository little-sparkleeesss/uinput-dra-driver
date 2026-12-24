package plugin

import (
	"context"
	"path/filepath"
	"sort"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/dynamic-resource-allocation/resourceslice"

	"uinput-dra-driver/internal/agentapi"
	"uinput-dra-driver/internal/cdi"
)

type fakeAgent struct {
	mu              sync.Mutex
	ready           bool
	bootID          string
	reasons         []string
	statusErr       error
	statusOverride  *agentapi.Status
	registered      map[string]map[string]bool
	registerCalls   []agentPair
	unregisterCalls []agentPair
	failRegister    map[string]error
	failUnregister  map[string]error
	statusCalls     int
}

func newFakeAgent() *fakeAgent {
	return &fakeAgent{
		ready:          true,
		registered:     map[string]map[string]bool{},
		failRegister:   map[string]error{},
		failUnregister: map[string]error{},
	}
}

func pairKey(pod, claim string) string { return pod + "|" + claim }

func (a *fakeAgent) Status(ctx context.Context) (*agentapi.Status, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.statusCalls++
	if a.statusErr != nil {
		return nil, a.statusErr
	}
	if a.statusOverride != nil {
		cp := *a.statusOverride
		if cp.RegisteredPods == nil {
			cp.RegisteredPods = a.registeredSnapshotLocked()
		}
		return &cp, nil
	}
	return &agentapi.Status{
		Ready:          a.ready,
		BootID:         a.bootID,
		Reasons:        append([]string(nil), a.reasons...),
		RegisteredPods: a.registeredSnapshotLocked(),
	}, nil
}

func (a *fakeAgent) Register(ctx context.Context, podUID, claimUID string) (*agentapi.RegisterResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.registerCalls = append(a.registerCalls, agentPair{podUID: podUID, claimUID: claimUID})
	if err := a.failRegister[pairKey(podUID, claimUID)]; err != nil {
		return nil, err
	}
	if a.registered[podUID] == nil {
		a.registered[podUID] = map[string]bool{}
	}
	a.registered[podUID][claimUID] = true
	return &agentapi.RegisterResponse{
		PodUID:     podUID,
		ClaimUID:   claimUID,
		Registered: true,
		Claims:     a.podClaimsLocked(podUID),
	}, nil
}

func (a *fakeAgent) Unregister(ctx context.Context, podUID, claimUID string) (*agentapi.UnregisterResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.unregisterCalls = append(a.unregisterCalls, agentPair{podUID: podUID, claimUID: claimUID})
	if err := a.failUnregister[pairKey(podUID, claimUID)]; err != nil {
		return nil, err
	}
	if claims := a.registered[podUID]; claims != nil {
		delete(claims, claimUID)
		if len(claims) == 0 {
			delete(a.registered, podUID)
		}
	}
	return &agentapi.UnregisterResponse{
		PodUID:     podUID,
		ClaimUID:   claimUID,
		Registered: len(a.registered[podUID]) > 0,
		Claims:     a.podClaimsLocked(podUID),
	}, nil
}

func (a *fakeAgent) registeredSnapshotLocked() map[string][]string {
	out := make(map[string][]string, len(a.registered))
	for pod, set := range a.registered {
		claims := make([]string, 0, len(set))
		for claim := range set {
			claims = append(claims, claim)
		}
		sort.Strings(claims)
		out[pod] = claims
	}
	return out
}

func (a *fakeAgent) podClaimsLocked(pod string) []string {
	claims := make([]string, 0, len(a.registered[pod]))
	for claim := range a.registered[pod] {
		claims = append(claims, claim)
	}
	sort.Strings(claims)
	return claims
}

func (a *fakeAgent) setReady(ready bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ready = ready
}

func (a *fakeAgent) setReasons(reasons []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reasons = append([]string(nil), reasons...)
}

func (a *fakeAgent) setBootID(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.bootID = id
}

func (a *fakeAgent) setStatusErr(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.statusErr = err
}

func (a *fakeAgent) setFailRegister(pod, claim string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.failRegister[pairKey(pod, claim)] = err
}

func (a *fakeAgent) setFailUnregister(pod, claim string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.failUnregister[pairKey(pod, claim)] = err
}

func (a *fakeAgent) preRegister(pod, claim string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.registered[pod] == nil {
		a.registered[pod] = map[string]bool{}
	}
	a.registered[pod][claim] = true
}

func (a *fakeAgent) clearRegistrations() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.registered = map[string]map[string]bool{}
}

func (a *fakeAgent) isRegistered(pod, claim string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.registered[pod][claim]
}

func (a *fakeAgent) registeredPairs() []agentPair {
	a.mu.Lock()
	defer a.mu.Unlock()
	var pairs []agentPair
	for pod, claims := range a.registered {
		for claim := range claims {
			pairs = append(pairs, agentPair{podUID: pod, claimUID: claim})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].claimUID != pairs[j].claimUID {
			return pairs[i].claimUID < pairs[j].claimUID
		}
		return pairs[i].podUID < pairs[j].podUID
	})
	return pairs
}

func (a *fakeAgent) registerCallList() []agentPair {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]agentPair(nil), a.registerCalls...)
}

func (a *fakeAgent) unregisterCallList() []agentPair {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]agentPair(nil), a.unregisterCalls...)
}

type fakeKube struct {
	mu        sync.Mutex
	pods      map[string]*corev1.Pod
	claims    map[string]*resourceapi.ResourceClaim
	events    []*corev1.Event
	podErrs   map[string]error
	claimErrs map[string]error
	eventErr  error
}

func newFakeKube() *fakeKube {
	return &fakeKube{
		pods:      map[string]*corev1.Pod{},
		claims:    map[string]*resourceapi.ResourceClaim{},
		podErrs:   map[string]error{},
		claimErrs: map[string]error{},
	}
}

func nsNameKey(ns, name string) string { return ns + "/" + name }

func (k *fakeKube) addPod(pod *corev1.Pod) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.pods[nsNameKey(pod.Namespace, pod.Name)] = pod.DeepCopy()
}

func (k *fakeKube) deletePod(ns, name string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.pods, nsNameKey(ns, name))
}

func (k *fakeKube) updatePod(pod *corev1.Pod) {
	k.addPod(pod)
}

func (k *fakeKube) addClaim(claim *resourceapi.ResourceClaim) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.claims[nsNameKey(claim.Namespace, claim.Name)] = claim.DeepCopy()
}

func (k *fakeKube) deleteClaim(ns, name string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.claims, nsNameKey(ns, name))
}

func (k *fakeKube) updateClaim(claim *resourceapi.ResourceClaim) {
	k.addClaim(claim)
}

func (k *fakeKube) modifyClaim(ns, name string, fn func(*resourceapi.ResourceClaim)) {
	k.mu.Lock()
	defer k.mu.Unlock()
	c, ok := k.claims[nsNameKey(ns, name)]
	if !ok {
		return
	}
	fn(c)
}

func (k *fakeKube) setPodErr(ns, name string, err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.podErrs[nsNameKey(ns, name)] = err
}

func (k *fakeKube) setClaimErr(ns, name string, err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.claimErrs[nsNameKey(ns, name)] = err
}

func (k *fakeKube) setEventErr(err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.eventErr = err
}

func (k *fakeKube) GetPod(ctx context.Context, namespace, name string) (*corev1.Pod, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	key := nsNameKey(namespace, name)
	if err := k.podErrs[key]; err != nil {
		return nil, err
	}
	pod, ok := k.pods[key]
	if !ok {
		return nil, apierrors.NewNotFound(corev1.Resource("pods"), name)
	}
	return pod.DeepCopy(), nil
}

func (k *fakeKube) removePod(namespace, name string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.pods, nsNameKey(namespace, name))
}

func (k *fakeKube) GetResourceClaim(ctx context.Context, namespace, name string) (*resourceapi.ResourceClaim, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	key := nsNameKey(namespace, name)
	if err := k.claimErrs[key]; err != nil {
		return nil, err
	}
	claim, ok := k.claims[key]
	if !ok {
		return nil, apierrors.NewNotFound(schema.GroupResource{Group: "resource.k8s.io", Resource: "resourceclaims"}, name)
	}
	return claim.DeepCopy(), nil
}

func (k *fakeKube) CreateEvent(ctx context.Context, namespace string, event *corev1.Event) (*corev1.Event, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.eventErr != nil {
		return nil, k.eventErr
	}
	cp := event.DeepCopy()
	k.events = append(k.events, cp)
	return cp.DeepCopy(), nil
}

func (k *fakeKube) eventList() []*corev1.Event {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := make([]*corev1.Event, 0, len(k.events))
	for _, ev := range k.events {
		out = append(out, ev.DeepCopy())
	}
	return out
}

type fakePublisher struct {
	mu    sync.Mutex
	calls []resourceslice.DriverResources
	err   error
}

func (f *fakePublisher) PublishResources(ctx context.Context, resources resourceslice.DriverResources) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.calls = append(f.calls, resources)
	return nil
}

func (f *fakePublisher) setErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *fakePublisher) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakePublisher) call(i int) resourceslice.DriverResources {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[i]
}

func (f *fakePublisher) last() resourceslice.DriverResources {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[len(f.calls)-1]
}

type testEnv struct {
	t        *testing.T
	baseDir  string
	stateDir string
	cdiDir   string
	bootFile string
	hostFS   *fakeFS
	hostCfg  HostConfig
	kube     *fakeKube
	agent    *fakeAgent
	pub      *fakePublisher
	plugin   *Plugin
	cfg      Config
}

func newTestEnv(t *testing.T, mutators ...func(*Config)) *testEnv {
	t.Helper()
	base := t.TempDir()
	stateDir := filepath.Join(base, "state")
	cdiDir := filepath.Join(base, "cdi")
	bootFile := filepath.Join(base, "boot_id")
	if err := writeFileAtomic(bootFile, []byte("boot-1\n"), 0o644); err != nil {
		t.Fatalf("write boot id: %v", err)
	}
	fs, hostCfg := validHostFixture(t, 995)
	kube := newFakeKube()
	agent := newFakeAgent()
	pub := &fakePublisher{}
	cfg := Config{
		DriverName:             cdi.DriverName,
		NodeName:               "node-a",
		NodeUID:                "node-uid-a",
		StateDir:               stateDir,
		CDIDir:                 cdiDir,
		Host:                   hostCfg,
		KubeClient:             kube,
		Agent:                  agent,
		BootIDPath:             bootFile,
		CapacityDefaultRequest: true,
	}
	for _, mutate := range mutators {
		mutate(&cfg)
	}
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New plugin: %v", err)
	}
	p.SetPublisher(pub)
	return &testEnv{
		t:        t,
		baseDir:  base,
		stateDir: stateDir,
		cdiDir:   cdiDir,
		bootFile: bootFile,
		hostFS:   fs,
		hostCfg:  hostCfg,
		kube:     kube,
		agent:    agent,
		pub:      pub,
		plugin:   p,
		cfg:      cfg,
	}
}

func (e *testEnv) readState() *State {
	e.t.Helper()
	st, exists, err := readStateFile(stateFilePath(e.stateDir))
	if err != nil {
		e.t.Fatalf("read state: %v", err)
	}
	if !exists {
		e.t.Fatalf("state file does not exist")
	}
	return st
}

func (e *testEnv) ctx() context.Context { return context.Background() }

func newPod(ns, name string, uid types.UID, node string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: uid},
		Spec:       corev1.PodSpec{NodeName: node},
	}
}

func podRef(name string, uid types.UID) resourceapi.ResourceClaimConsumerReference {
	return resourceapi.ResourceClaimConsumerReference{
		APIGroup: "",
		Resource: "pods",
		Name:     name,
		UID:      uid,
	}
}

func defaultResult(pool string) resourceapi.DeviceRequestAllocationResult {
	return resourceapi.DeviceRequestAllocationResult{
		Request: "input",
		Driver:  cdi.DriverName,
		Pool:    pool,
		Device:  "input",
	}
}

func newClaim(ns, name string, uid types.UID, refs []resourceapi.ResourceClaimConsumerReference, results ...resourceapi.DeviceRequestAllocationResult) *resourceapi.ResourceClaim {
	return &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: uid},
		Status: resourceapi.ResourceClaimStatus{
			Allocation: &resourceapi.AllocationResult{
				Devices: resourceapi.DeviceAllocationResult{Results: results},
			},
			ReservedFor: refs,
		},
	}
}

func (e *testEnv) prepareClaim(claim *resourceapi.ResourceClaim) kubeletplugin.PrepareResult {
	e.t.Helper()
	results, err := e.plugin.PrepareResourceClaims(e.ctx(), []*resourceapi.ResourceClaim{claim})
	if err != nil {
		e.t.Fatalf("PrepareResourceClaims returned top-level error: %v", err)
	}
	res, ok := results[claim.UID]
	if !ok {
		e.t.Fatalf("Prepare result missing claim UID %s", claim.UID)
	}
	return res
}

func (e *testEnv) unprepareClaim(claim *resourceapi.ResourceClaim) error {
	e.t.Helper()
	results, err := e.plugin.UnprepareResourceClaims(e.ctx(), []kubeletplugin.NamespacedObject{{
		NamespacedName: types.NamespacedName{Namespace: claim.Namespace, Name: claim.Name},
		UID:            claim.UID,
	}})
	if err != nil {
		e.t.Fatalf("UnprepareResourceClaims returned top-level error: %v", err)
	}
	return results[claim.UID]
}
