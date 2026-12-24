package agent

import (
	"strings"
	"testing"
	"time"
)

func TestExtractPodUIDFromCgroupPath(t *testing.T) {
	const uid = "80a64862-9b3d-0a3e-624b-523c00000001"
	const uid2 = "12345678-1234-1234-1234-123456789abc"
	uidEsc := strings.ReplaceAll(uid, "-", "_")

	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "systemd guaranteed",
			in:   "0::/kubepods.slice/kubepods-pod" + uid + ".slice/cri-containerd-abc.scope",
			want: uid,
		},
		{
			name: "systemd burstable escaped",
			in:   "0::/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod" + uidEsc + ".slice/cri-containerd-abc.scope",
			want: uid,
		},
		{
			name: "systemd besteffort",
			in:   "0::/kubepods.slice/kubepods-besteffort.slice/kubepods-besteffort-pod" + uid + ".slice/cri-containerd-abc.scope",
			want: uid,
		},
		{
			name: "cgroupfs guaranteed",
			in:   "0::/kubepods/pod" + uid + "/container",
			want: uid,
		},
		{
			name: "cgroupfs burstable",
			in:   "0::/kubepods/burstable/pod" + uid + "/container",
			want: uid,
		},
		{
			name: "nested spoof under real pod ignored",
			in: "0::/kubepods.slice/kubepods-pod" + uid + ".slice/cri-containerd-abc.scope" +
				"/kubepods.slice/kubepods-pod" + uid2 + ".slice",
			want: uid,
		},
		{
			name: "pod component outside kubepods rejected",
			in:   "0::/system.slice/pod" + uid,
			want: "",
		},
		{
			name: "kubepods root without pod child",
			in:   "0::/kubepods.slice/kubepods-burstable.slice/sub.slice",
			want: "",
		},
		{
			name: "pod component with unexpected suffix rejected",
			in:   "0::/kubepods/pod" + uid + ".slice",
			want: "",
		},
		{
			name: "pod slice component with extra suffix rejected",
			in:   "0::/kubepods.slice/kubepods-pod" + uid + ".slice.evil/cri-containerd-abc.scope",
			want: "",
		},
		{
			name: "empty input",
			in:   "",
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExtractPodUIDFromCgroupPath(tc.in); got != tc.want {
				t.Fatalf("ExtractPodUIDFromCgroupPath(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func minorOwnerForTest(t *testing.T, podUID string, kind, nodeType uint32) *minorOwner {
	t.Helper()
	rec := &minorOwner{Kind: kind, NodeType: nodeType}
	if podUID != "" {
		bin, _, err := ParsePodUID(podUID)
		if err != nil {
			t.Fatalf("ParsePodUID(%q): %v", podUID, err)
		}
		rec.PodUID = bin
	}
	return rec
}

func TestOwnerForMinorUsesLastOwnerAfterRemove(t *testing.T) {
	const podA = "12345678-1234-1234-1234-123456789abc"
	const podB = "80a64862-9b3d-0a3e-624b-523c00000001"
	const minor = uint32(256)

	tests := []struct {
		name   string
		action string
		live   *minorOwner
		last   *minorOwner
		want   string
	}{
		{
			name:   "remove prefers last owner",
			action: "remove",
			live:   minorOwnerForTest(t, podB, OwnerPod, NodeEvdev),
			last:   minorOwnerForTest(t, podA, OwnerPod, NodeEvdev),
			want:   podA,
		},
		{
			name:   "add prefers live owner",
			action: "add",
			live:   minorOwnerForTest(t, podB, OwnerPod, NodeEvdev),
			last:   minorOwnerForTest(t, podA, OwnerPod, NodeEvdev),
			want:   podB,
		},
		{
			name:   "remove falls back to live when last missing",
			action: "remove",
			live:   minorOwnerForTest(t, podB, OwnerPod, NodeEvdev),
			want:   podB,
		},
		{
			name:   "add falls back to last when live missing",
			action: "add",
			last:   minorOwnerForTest(t, podA, OwnerPod, NodeEvdev),
			want:   podA,
		},
		{
			name:   "remove of host device is not relayed",
			action: "remove",
			live:   minorOwnerForTest(t, podB, OwnerPod, NodeEvdev),
			last:   minorOwnerForTest(t, "", OwnerHost, NodeEvdev),
			want:   "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := NewUeventRelay(Config{}, nil, nil)
			r.lookupLiveMinor = func(uint32) (*minorOwner, error) { return tc.live, nil }
			r.lookupLastMinor = func(uint32) (*minorOwner, error) { return tc.last, nil }
			if got := r.ownerForMinor(minor, tc.action); got != tc.want {
				t.Fatalf("ownerForMinor(%d, %q) = %q, want %q", minor, tc.action, got, tc.want)
			}
		})
	}
}

func TestOwnerForMinorHostClearsCacheAndCacheFallback(t *testing.T) {
	const pod = "12345678-1234-1234-1234-123456789abc"
	const minor = uint32(300)

	r := NewUeventRelay(Config{}, nil, nil)
	r.rememberMinor(minor, pod)
	if got := r.ownerForMinor(minor, "add"); got != pod {
		t.Fatalf("cache fallback = %q, want %q", got, pod)
	}

	// A definitive non-pod record must clear the cached pod owner.
	r.lookupLiveMinor = func(uint32) (*minorOwner, error) {
		return &minorOwner{Kind: OwnerHost, NodeType: NodeEvdev}, nil
	}
	if got := r.ownerForMinor(minor, "add"); got != "" {
		t.Fatalf("host record returned %q, want empty", got)
	}
	r.lookupLiveMinor = nil
	if got := r.ownerForMinor(minor, "add"); got != "" {
		t.Fatalf("stale cache returned %q after host record", got)
	}

	// Cache fallback still expires after the TTL.
	r.rememberMinor(minor, pod)
	r.mu.Lock()
	r.minors[minor] = minorCacheEntry{podUID: pod, at: time.Now().Add(-minorCacheTTL - time.Second)}
	r.mu.Unlock()
	if got := r.ownerForMinor(minor, "remove"); got != "" {
		t.Fatalf("expired cache returned %q, want empty", got)
	}
}
