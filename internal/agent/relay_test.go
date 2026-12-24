package agent

import (
	"strings"
	"testing"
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
