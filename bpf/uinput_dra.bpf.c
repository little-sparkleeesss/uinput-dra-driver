// SPDX-License-Identifier: GPL-2.0
// eBPF ownership tracking + LSM access control for /dev/input major 13.
//
// Target: Linux 7.2 (Fedora 45 kernel 7.2.11-300.fc45.x86_64), BTF enabled.
// See README.md, docs/DEPLOY.md and kernel/uinput_dra_handler/README.md.

#include "vmlinux.h"
#include <bpf/bpf_helpers.h>
#include <bpf/bpf_core_read.h>
#include <bpf/bpf_tracing.h>
#include "uinput_dra.h"

char LICENSE[] SEC("license") = "GPL";

/* ------------------------------------------------------------------ */
/* Maps (pinned/reused by the agent through bpffs)                     */
/* ------------------------------------------------------------------ */

struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 4096);
	__type(key, struct pod_uid_key);
	__type(value, struct pod_reg);
} pods SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 16384);
	__type(key, __u64); /* &hid_device->dev */
	__type(value, struct gen_owner);
} hid_creator SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 16384);
	__type(key, __u64); /* struct input_dev * */
	__type(value, struct gen_owner);
} input_owner SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 4096);
	__type(key, __u32); /* input minor */
	__type(value, struct minor_owner);
} minor_owner SEC(".maps");

/* Last known owner of a removed minor. Kept until the next removal overwrites
 * it so userspace can still route a late KOBJ_REMOVE uevent after the live
 * minor_owner record has been deleted. */
struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 4096);
	__type(key, __u32); /* input minor */
	__type(value, struct minor_owner);
} minor_last_owner SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_ARRAY);
	__uint(max_entries, STAT_MAX);
	__type(key, __u32);
	__type(value, __u64);
} stats SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_ARRAY);
	__uint(max_entries, STATE_MAX);
	__type(key, __u32);
	__type(value, __u64);
} state SEC(".maps");

/* ------------------------------------------------------------------ */
/* Small helpers                                                       */
/* ------------------------------------------------------------------ */

static __always_inline void stat_inc(__u32 id)
{
	__u64 *v = bpf_map_lookup_elem(&stats, &id);
	if (v)
		__sync_fetch_and_add(v, 1);
}

static __always_inline void remember_last_owner(__u32 minor,
						struct minor_owner *rec)
{
	if (!rec)
		return;
	if (bpf_map_update_elem(&minor_last_owner, &minor, rec, BPF_ANY))
		stat_inc(STAT_MINOR_UPDATE_FAIL);
}

struct classify_result {
	__u32 kind;
	__u32 pad;
	__u8 pod_uid[UINPUT_DRA_UID_LEN];
	__u64 cgroup_id;
};

static __always_inline int hexval(char c)
{
	if (c >= '0' && c <= '9')
		return c - '0';
	if (c >= 'a' && c <= 'f')
		return c - 'a' + 10;
	if (c >= 'A' && c <= 'F')
		return c - 'A' + 10;
	return -1;
}

static __always_inline int starts_kubepods(const char *s)
{
	return s[0] == 'k' && s[1] == 'u' && s[2] == 'b' && s[3] == 'e' &&
	       s[4] == 'p' && s[5] == 'o' && s[6] == 'd' && s[7] == 's';
}

static __always_inline int has_slice_suffix(const char *s, int pos)
{
	return s[pos] == '.' && s[pos + 1] == 's' && s[pos + 2] == 'l' &&
	       s[pos + 3] == 'i' && s[pos + 4] == 'c' && s[pos + 5] == 'e';
}

/* Only the cgroup subtree roots created by kubelet count as kubepods. */
static __always_inline int is_kubepods_root(const char *s, int len)
{
	if (len < 8)
		return 0;
	if (!starts_kubepods(s))
		return 0;
	if (len == 8)
		return 1;
	if (len != 14)
		return 0;
	return s[8] == '.' && has_slice_suffix(s, 8);
}

/* QoS intermediates directly below the kubepods root (both drivers). */
static __always_inline int is_qos_component(const char *s, int len)
{
	if (len == 9)
		return s[0] == 'b' && s[1] == 'u' && s[2] == 'r' && s[3] == 's' &&
		       s[4] == 't' && s[5] == 'a' && s[6] == 'b' && s[7] == 'l' &&
		       s[8] == 'e';
	if (len == 10)
		return s[0] == 'b' && s[1] == 'e' && s[2] == 's' && s[3] == 't' &&
		       s[4] == 'e' && s[5] == 'f' && s[6] == 'f' && s[7] == 'o' &&
		       s[8] == 'r' && s[9] == 't';
	if (len == 24) {
		if (!starts_kubepods(s) || s[8] != '-')
			return 0;
		return s[9] == 'b' && s[10] == 'u' && s[11] == 'r' &&
		       s[12] == 's' && s[13] == 't' && s[14] == 'a' &&
		       s[15] == 'b' && s[16] == 'l' && s[17] == 'e' &&
		       has_slice_suffix(s, 18);
	}
	if (len == 25) {
		if (!starts_kubepods(s) || s[8] != '-')
			return 0;
		return s[9] == 'b' && s[10] == 'e' && s[11] == 's' &&
		       s[12] == 't' && s[13] == 'e' && s[14] == 'f' &&
		       s[15] == 'f' && s[16] == 'o' && s[17] == 'r' &&
		       s[18] == 't' && has_slice_suffix(s, 19);
	}
	return 0;
}

static __always_inline int parse_uid_core(const char *s, int pos,
					  struct pod_uid_key *out)
{
	char c = s[pos + 8];
	if (c != '-' && c != '_')
		return 0;
	c = s[pos + 13];
	if (c != '-' && c != '_')
		return 0;
	c = s[pos + 18];
	if (c != '-' && c != '_')
		return 0;
	c = s[pos + 23];
	if (c != '-' && c != '_')
		return 0;

	__u8 t[16];

#define UINPUT_PARSE_PAIR(idx, off)					\
	do {								\
		int _a = hexval(s[pos + (off)]);			\
		int _b = hexval(s[pos + (off) + 1]);			\
		if (_a < 0 || _b < 0)					\
			return 0;					\
		t[idx] = (__u8)((_a << 4) | _b);			\
	} while (0)

	UINPUT_PARSE_PAIR(0, 0);
	UINPUT_PARSE_PAIR(1, 2);
	UINPUT_PARSE_PAIR(2, 4);
	UINPUT_PARSE_PAIR(3, 6);
	UINPUT_PARSE_PAIR(4, 9);
	UINPUT_PARSE_PAIR(5, 11);
	UINPUT_PARSE_PAIR(6, 14);
	UINPUT_PARSE_PAIR(7, 16);
	UINPUT_PARSE_PAIR(8, 19);
	UINPUT_PARSE_PAIR(9, 21);
	UINPUT_PARSE_PAIR(10, 24);
	UINPUT_PARSE_PAIR(11, 26);
	UINPUT_PARSE_PAIR(12, 28);
	UINPUT_PARSE_PAIR(13, 30);
	UINPUT_PARSE_PAIR(14, 32);
	UINPUT_PARSE_PAIR(15, 34);
#undef UINPUT_PARSE_PAIR

	__builtin_memcpy(out->b, t, UINPUT_DRA_UID_LEN);
	return 1;
}

/*
 * Parse one exact Pod component (no prefix/suffix variations accepted):
 *   cgroupfs driver: "pod<uid>"
 *   systemd driver:  "kubepods-pod<uid>.slice",
 *                    "kubepods-burstable-pod<uid>.slice",
 *                    "kubepods-besteffort-pod<uid>.slice"
 * The caller must also verify the component sits at the expected depth
 * immediately below the kubepods root (or its QoS child); accepting such a
 * component anywhere in the ancestry would let a container spoof another
 * Pod UID by creating a child cgroup with a crafted name.
 */
static __noinline int parse_pod_component(const char *s, int len,
					  struct pod_uid_key *out)
{
	if (len == 3 + 36 && s[0] == 'p' && s[1] == 'o' && s[2] == 'd')
		return parse_uid_core(s, 3, out);

	if (len < 12 || !starts_kubepods(s) || s[8] != '-')
		return 0;

	if (len == 12 + 36 + 6 && s[9] == 'p' && s[10] == 'o' &&
	    s[11] == 'd' && has_slice_suffix(s, 12 + 36))
		return parse_uid_core(s, 12, out);

	if (len == 22 + 36 + 6 && s[9] == 'b' && s[10] == 'u' &&
	    s[11] == 'r' && s[12] == 's' && s[13] == 't' && s[14] == 'a' &&
	    s[15] == 'b' && s[16] == 'l' && s[17] == 'e' && s[18] == '-' &&
	    s[19] == 'p' && s[20] == 'o' && s[21] == 'd' &&
	    has_slice_suffix(s, 22 + 36))
		return parse_uid_core(s, 22, out);

	if (len == 23 + 36 + 6 && s[9] == 'b' && s[10] == 'e' &&
	    s[11] == 's' && s[12] == 't' && s[13] == 'e' && s[14] == 'f' &&
	    s[15] == 'f' && s[16] == 'o' && s[17] == 'r' && s[18] == 't' &&
	    s[19] == '-' && s[20] == 'p' && s[21] == 'o' && s[22] == 'd' &&
	    has_slice_suffix(s, 23 + 36))
		return parse_uid_core(s, 23, out);
	return 0;
}

static __always_inline struct cgroup *cgroup_ancestor(struct cgroup *cgrp,
						      int idx)
{
	unsigned long arr_off = bpf_core_field_offset(struct cgroup, ancestors);
	unsigned long addr = (unsigned long)cgrp + arr_off +
			     ((unsigned long)idx << 3);
	struct cgroup *node = NULL;

	bpf_probe_read_kernel(&node, sizeof(node), (void *)addr);
	return node;
}

#define CGROUP_NAME_MAX 96

static __always_inline long read_cgroup_name(struct cgroup *cgrp, int idx,
					     char *name)
{
	struct cgroup *node = cgroup_ancestor(cgrp, idx);
	if (!node)
		return -1;
	struct kernfs_node *kn = NULL;
	if (bpf_core_read(&kn, sizeof(kn), &node->kn) || !kn)
		return -1;
	const char *nptr = NULL;
	if (bpf_core_read(&nptr, sizeof(nptr), &kn->name) || !nptr)
		return -1;
	__builtin_memset(name, 0, CGROUP_NAME_MAX);
	long n = bpf_probe_read_kernel_str(name, CGROUP_NAME_MAX, nptr);
	if (n <= 0)
		return -1;
	name[CGROUP_NAME_MAX - 1] = 0;
	long len = n - 1;
	if (len > CGROUP_NAME_MAX - 1)
		len = CGROUP_NAME_MAX - 1;
	return len;
}

/*
 * Classify the current task by walking its cgroup v2 ancestry from the
 * hierarchy root downward.
 *
 *   - inside kubepods subtree with a registered pod UID -> OWNER_POD
 *   - inside kubepods subtree without registered pod UID -> OWNER_UNREGISTERED
 *     (unregistered/prepare-less Pod = other container, deny)
 *   - outside kubepods subtree -> OWNER_HOST
 *
 * Only the first (highest) kubepods root is trusted; the Pod UID must be its
 * immediate child or the child of its exact QoS component. A truncated walk
 * that finds no kubepods root is fail-closed (OWNER_UNKNOWN), never Host.
 */
static __noinline int classify_current(struct classify_result *res)
{
	res->kind = OWNER_UNKNOWN;
	res->cgroup_id = 0;
	__builtin_memset(res->pod_uid, 0, UINPUT_DRA_UID_LEN);

	struct task_struct *task = bpf_get_current_task_btf();
	if (!task) {
		stat_inc(STAT_CLASS_PATH_READ_FAIL);
		return -1;
	}
	struct css_set *css = NULL;
	bpf_core_read(&css, sizeof(css), &task->cgroups);
	if (!css) {
		stat_inc(STAT_CLASS_PATH_READ_FAIL);
		return -1;
	}
	struct cgroup *cgrp = NULL;
	bpf_core_read(&cgrp, sizeof(cgrp), &css->dfl_cgrp);
	if (!cgrp) {
		stat_inc(STAT_CLASS_PATH_READ_FAIL);
		return -1;
	}
	res->cgroup_id = bpf_get_current_cgroup_id();

	int level = 0;
	bpf_core_read(&level, sizeof(level), &cgrp->level);
	if (level < 0)
		level = 0;

	int in_kubepods = 0;
	int found_pod = 0;
	struct pod_uid_key found = {};

	char name[CGROUP_NAME_MAX];

#pragma clang loop unroll(disable)
	for (int idx = 0; idx < UINPUT_DRA_MAX_CGROUP_DEPTH; idx++) {
		if (idx > level)
			break;
		long len = read_cgroup_name(cgrp, idx, name);
		if (len < 0) {
			stat_inc(STAT_CLASS_PATH_READ_FAIL);
			return -1;
		}
		if (!is_kubepods_root(name, (int)len))
			continue;

		in_kubepods = 1;
		if (idx + 1 <= level) {
			len = read_cgroup_name(cgrp, idx + 1, name);
			if (len < 0) {
				stat_inc(STAT_CLASS_PATH_READ_FAIL);
				return -1;
			}
			if (parse_pod_component(name, (int)len, &found)) {
				found_pod = 1;
			} else if (is_qos_component(name, (int)len) &&
				   idx + 2 <= level) {
				len = read_cgroup_name(cgrp, idx + 2, name);
				if (len < 0) {
					stat_inc(STAT_CLASS_PATH_READ_FAIL);
					return -1;
				}
				if (parse_pod_component(name, (int)len,
							&found))
					found_pod = 1;
			}
		}
		break;
	}

	/* A walk truncated by the depth cap cannot prove Host ownership. */
	if (!in_kubepods && level >= UINPUT_DRA_MAX_CGROUP_DEPTH) {
		stat_inc(STAT_CLASS_PATH_READ_FAIL);
		return -1;
	}

	if (in_kubepods) {
		if (found_pod) {
			struct pod_reg *pr = bpf_map_lookup_elem(&pods, &found);
			if (pr && pr->present) {
				res->kind = OWNER_POD;
				__builtin_memcpy(res->pod_uid, found.b,
						 UINPUT_DRA_UID_LEN);
				stat_inc(STAT_CLASS_POD);
				return 0;
			}
		}
		/* kubepods subtree without a registered Pod UID: not Host,
		 * never treated as Host by LSM or the isolation module. */
		res->kind = OWNER_UNREGISTERED;
		stat_inc(STAT_CLASS_OTHER);
		return 0;
	}

	res->kind = OWNER_HOST;
	stat_inc(STAT_CLASS_HOST);
	return 0;
}

/* ------------------------------------------------------------------ */
/* Creator tracking: hid_device -> input_dev -> evdev minor            */
/* ------------------------------------------------------------------ */

static __always_inline void fill_owner_from_class(struct gen_owner *rec,
						  struct classify_result *res)
{
	rec->kind = res->kind;
	rec->cgroup_id = res->cgroup_id;
	__builtin_memcpy(rec->pod_uid, res->pod_uid, UINPUT_DRA_UID_LEN);
	rec->gen = bpf_ktime_get_ns();
}

/*
 * Capture the creator of every HID device at allocation time (task context).
 * For uhid this runs in the writer's context (the Pod), while hid_add_device
 * and hidinput_connect later run asynchronously in a kworker.
 */
SEC("fexit/hid_allocate_device")
int BPF_PROG(uinput_fexit_hid_allocate, struct hid_device *hid)
{
	if (!hid || (unsigned long)hid >= 0xfffffffffffff001UL)
		return 0;

	struct classify_result res = {};
	if (classify_current(&res) != 0) {
		res.kind = OWNER_UNKNOWN;
		res.cgroup_id = 0;
	}

	struct gen_owner rec = {};
	fill_owner_from_class(&rec, &res);

	unsigned long dev_off = bpf_core_field_offset(struct hid_device, dev);
	__u64 key = (__u64)hid + dev_off;
	if (bpf_map_update_elem(&hid_creator, &key, &rec, BPF_ANY))
		stat_inc(STAT_HID_MAP_UPDATE_FAIL);
	return 0;
}

SEC("fentry/hid_destroy_device")
int BPF_PROG(uinput_fentry_hid_destroy, struct hid_device *hid)
{
	if (!hid)
		return 0;
	unsigned long dev_off = bpf_core_field_offset(struct hid_device, dev);
	__u64 key = (__u64)hid + dev_off;
	bpf_map_delete_elem(&hid_creator, &key);
	return 0;
}

SEC("fentry/input_register_device")
int BPF_PROG(uinput_fentry_input_register, struct input_dev *dev)
{
	if (!dev)
		return 0;

	struct gen_owner rec = {};
	struct device *parent = NULL;
	bpf_core_read(&parent, sizeof(parent), &dev->dev.parent);

	int have_parent_owner = 0;
	if (parent) {
		struct bus_type *bus = NULL;
		bpf_core_read(&bus, sizeof(bus), &parent->bus);
		int is_hid = 0;
		if (bus) {
			const char *bname = NULL;
			bpf_core_read(&bname, sizeof(bname), &bus->name);
			if (bname) {
				char bbuf[8] = {};
				if (bpf_probe_read_kernel_str(bbuf, sizeof(bbuf),
							      bname) > 0) {
					is_hid = (bbuf[0] == 'h' &&
						  bbuf[1] == 'i' &&
						  bbuf[2] == 'd' &&
						  bbuf[3] == '\0');
				}
			}
		}
		if (is_hid) {
			__u64 key = (__u64)parent;
			struct gen_owner *h =
				bpf_map_lookup_elem(&hid_creator, &key);
			if (h) {
				rec.kind = h->kind;
				rec.cgroup_id = h->cgroup_id;
				__builtin_memcpy(rec.pod_uid, h->pod_uid,
						 UINPUT_DRA_UID_LEN);
				rec.gen = bpf_ktime_get_ns();
				have_parent_owner = 1;
			} else {
				/* Never fall back to the kworker's (Host) context
				 * for an unknown HID parent. */
				rec.kind = OWNER_UNKNOWN;
				rec.gen = bpf_ktime_get_ns();
				have_parent_owner = 1;
				stat_inc(STAT_HID_PARENT_UNTRACKED);
			}
		}
	}

	if (!have_parent_owner) {
		/* uinput and other synchronous creators inherit current task. */
		struct classify_result res = {};
		if (classify_current(&res) != 0) {
			res.kind = OWNER_UNKNOWN;
			res.cgroup_id = 0;
		}
		fill_owner_from_class(&rec, &res);
	}

	__u64 key = (__u64)dev;
	if (bpf_map_update_elem(&input_owner, &key, &rec, BPF_ANY))
		stat_inc(STAT_INPUT_MAP_UPDATE_FAIL);
	return 0;
}

SEC("fentry/input_free_device")
int BPF_PROG(uinput_fentry_input_free, struct input_dev *dev)
{
	if (!dev)
		return 0;
	__u64 key = (__u64)dev;
	bpf_map_delete_elem(&input_owner, &key);
	return 0;
}

SEC("fentry/input_dev_release")
int BPF_PROG(uinput_fentry_input_release, struct device *device)
{
	if (!device)
		return 0;
	unsigned long dev_off = bpf_core_field_offset(struct input_dev, dev);
	__u64 key = (__u64)device - dev_off;
	bpf_map_delete_elem(&input_owner, &key);
	return 0;
}

/*
 * Record evdev (and dynamically spilled legacy) major-13 devices right before
 * cdev_device_add() makes them visible (devtmpfs node + uevent happen inside
 * device_add()).  This is before /dev/input/eventN can be opened by anyone.
 */
SEC("fentry/cdev_device_add")
int BPF_PROG(uinput_fentry_cdev_add, struct cdev *cdev, struct device *dev)
{
	if (!dev)
		return 0;
	__u32 devt = 0;
	bpf_core_read(&devt, sizeof(devt), &dev->devt);
	if ((devt >> 20) != INPUT_MAJOR)
		return 0;
	__u32 minor = devt & 0xfffff;

	int is_evdev = 0;
	int is_dynamic = 0;

	if (minor >= EVDEV_LEGACY_MIN && minor <= EVDEV_LEGACY_MAX) {
		is_evdev = 1;
	} else if (minor >= DYNAMIC_MINOR_MIN && minor <= DYNAMIC_MINOR_MAX) {
		is_dynamic = 1;
		char name[32] = {};
		const char *nptr = NULL;
		bpf_core_read(&nptr, sizeof(nptr), &dev->kobj.name);
		if (!nptr)
			return 0;
		if (bpf_probe_read_kernel_str(name, sizeof(name), nptr) <= 0)
			return 0;
		name[sizeof(name) - 1] = 0;

		if (name[0] == 'e' && name[1] == 'v' && name[2] == 'e' &&
		    name[3] == 'n' && name[4] == 't') {
			is_evdev = 1;
		} else if ((name[0] == 'm' && name[1] == 'o' &&
			    name[2] == 'u' && name[3] == 's' &&
			    name[4] == 'e') ||
			   (name[0] == 'm' && name[1] == 'i' &&
			    name[2] == 'c' && name[3] == 'e') ||
			   (name[0] == 'j' && name[1] == 's')) {
			/* Legacy handler spilled into the dynamic range:
			 * static Host-only, never open to containers. */
			struct minor_owner lrec = {};
			lrec.kind = OWNER_HOST;
			lrec.node_type = NODE_LEGACY;
			lrec.dev_ptr = (__u64)dev;
			lrec.created_ns = bpf_ktime_get_ns();
			__u32 mk = minor;
			if (bpf_map_update_elem(&minor_owner, &mk, &lrec,
						BPF_ANY))
				stat_inc(STAT_MINOR_UPDATE_FAIL);
			else
				stat_inc(STAT_MINOR_WRITE_LEGACY);
			return 0;
		} else {
			struct minor_owner urec = {};
			urec.kind = OWNER_UNKNOWN;
			urec.node_type = NODE_UNKNOWN;
			urec.dev_ptr = (__u64)dev;
			urec.created_ns = bpf_ktime_get_ns();
			__u32 mk = minor;
			if (bpf_map_update_elem(&minor_owner, &mk, &urec,
						BPF_ANY))
				stat_inc(STAT_MINOR_UPDATE_FAIL);
			else
				stat_inc(STAT_MINOR_WRITE_UNKNOWN_DEV);
			return 0;
		}
	} else {
		/* Static legacy ranges (0..63) are handled in the LSM by minor;
		 * 96..255 is unknown and always denied. */
		return 0;
	}

	if (!is_evdev)
		return 0;
	(void)is_dynamic;

	struct minor_owner rec = {};
	rec.node_type = NODE_EVDEV;
	rec.dev_ptr = (__u64)dev;
	rec.created_ns = bpf_ktime_get_ns();

	struct device *parent = NULL;
	bpf_core_read(&parent, sizeof(parent), &dev->parent);
	if (parent) {
		unsigned long in_off =
			bpf_core_field_offset(struct input_dev, dev);
		__u64 ikey = (__u64)parent - in_off;
		rec.input_dev = ikey;
		struct gen_owner *own =
			bpf_map_lookup_elem(&input_owner, &ikey);
		if (own) {
			rec.kind = own->kind;
			rec.gen = own->gen;
			rec.cgroup_id = own->cgroup_id;
			__builtin_memcpy(rec.pod_uid, own->pod_uid,
					 UINPUT_DRA_UID_LEN);
		} else {
			rec.kind = OWNER_UNKNOWN;
		}
	} else {
		rec.kind = OWNER_UNKNOWN;
	}

	__u32 mk = minor;
	if (bpf_map_update_elem(&minor_owner, &mk, &rec, BPF_ANY))
		stat_inc(STAT_MINOR_UPDATE_FAIL);
	else
		stat_inc(STAT_MINOR_WRITE_EVDEV);
	return 0;
}

SEC("fentry/cdev_device_del")
int BPF_PROG(uinput_fentry_cdev_del, struct cdev *cdev, struct device *dev)
{
	if (!dev)
		return 0;
	__u32 devt = 0;
	bpf_core_read(&devt, sizeof(devt), &dev->devt);
	if ((devt >> 20) != INPUT_MAJOR)
		return 0;
	__u32 minor = devt & 0xfffff;
	if (!((minor >= EVDEV_LEGACY_MIN && minor <= EVDEV_LEGACY_MAX) ||
	      (minor >= DYNAMIC_MINOR_MIN && minor <= DYNAMIC_MINOR_MAX)))
		return 0;

	struct minor_owner *rec = bpf_map_lookup_elem(&minor_owner, &minor);
	if (!rec)
		return 0;
	if (rec->dev_ptr == 0 || rec->dev_ptr == (__u64)dev) {
		remember_last_owner(minor, rec);
		bpf_map_delete_elem(&minor_owner, &minor);
		stat_inc(STAT_MINOR_DELETE);
	} else {
		stat_inc(STAT_MINOR_CLEAN_MISMATCH);
	}
	return 0;
}

SEC("fentry/evdev_disconnect")
int BPF_PROG(uinput_fentry_evdev_disconnect, struct input_handle *handle)
{
	if (!handle)
		return 0;
	void *private = NULL;
	bpf_core_read(&private, sizeof(private), &handle->private);
	if (!private)
		return 0;

	unsigned long dev_off = bpf_core_field_offset(struct evdev, dev);
	unsigned long devt_off = bpf_core_field_offset(struct device, devt);
	__u64 dptr = (__u64)private + dev_off;
	__u32 devt = 0;
	bpf_probe_read_kernel(&devt, sizeof(devt),
			      (void *)(dptr + devt_off));
	if ((devt >> 20) != INPUT_MAJOR)
		return 0;
	__u32 minor = devt & 0xfffff;

	struct minor_owner *rec = bpf_map_lookup_elem(&minor_owner, &minor);
	if (!rec)
		return 0;
	struct input_dev *idev = NULL;
	bpf_core_read(&idev, sizeof(idev), &handle->dev);
	if ((rec->dev_ptr == 0 || rec->dev_ptr == dptr) &&
	    (rec->input_dev == 0 || rec->input_dev == (__u64)idev)) {
		remember_last_owner(minor, rec);
		bpf_map_delete_elem(&minor_owner, &minor);
		stat_inc(STAT_MINOR_DELETE);
	} else {
		stat_inc(STAT_MINOR_CLEAN_MISMATCH);
	}
	return 0;
}

/* ------------------------------------------------------------------ */
/* LSM file_open access control                                        */
/* ------------------------------------------------------------------ */

static __always_inline int owner_matches(struct minor_owner *rec,
					 struct classify_result *cls)
{
	if (rec->kind == OWNER_HOST) {
		if (cls->kind == OWNER_HOST)
			return 1;
		stat_inc(STAT_OPEN_DENIED_OWNER_MISMATCH);
		return 0;
	}
	if (rec->kind == OWNER_POD) {
		if (cls->kind != OWNER_POD) {
			stat_inc(STAT_OPEN_DENIED_OWNER_MISMATCH);
			return 0;
		}
		int diff = 0;
#pragma clang loop unroll(full)
		for (int i = 0; i < UINPUT_DRA_UID_LEN; i++)
			diff |= (rec->pod_uid[i] ^ cls->pod_uid[i]);
		if (diff == 0)
			return 1;
		stat_inc(STAT_OPEN_DENIED_OWNER_MISMATCH);
		return 0;
	}
	stat_inc(STAT_OPEN_DENIED_OWNER_UNKNOWN);
	return 0;
}

SEC("lsm/file_open")
int BPF_PROG(uinput_lsm_file_open, struct file *file)
{
	if (!file) {
		stat_inc(STAT_CLASS_PATH_READ_FAIL);
		return -13;
	}
	struct inode *inode = NULL;
	if (bpf_core_read(&inode, sizeof(inode), &file->f_inode) != 0 ||
	    !inode) {
		stat_inc(STAT_CLASS_PATH_READ_FAIL);
		return -13;
	}
	umode_t mode = 0;
	if (bpf_core_read(&mode, sizeof(mode), &inode->i_mode) != 0) {
		stat_inc(STAT_CLASS_PATH_READ_FAIL);
		return -13;
	}
	if ((mode & 0170000) != 0020000)
		return 0;
	__u32 rdev = 0;
	if (bpf_core_read(&rdev, sizeof(rdev), &inode->i_rdev) != 0) {
		stat_inc(STAT_CLASS_PATH_READ_FAIL);
		return -13;
	}
	if ((rdev >> 20) != INPUT_MAJOR)
		return 0;
	__u32 minor = rdev & 0xfffff;

	struct classify_result cls = {};
	if (classify_current(&cls) != 0) {
		stat_inc(STAT_OPEN_DENIED_OWNER_UNKNOWN);
		return -13;
	}

	int allowed = 0;

	if (minor >= EVDEV_LEGACY_MIN && minor <= EVDEV_LEGACY_MAX) {
		struct minor_owner *rec =
			bpf_map_lookup_elem(&minor_owner, &minor);
		if (!rec) {
			stat_inc(STAT_OPEN_DENIED_UNKNOWN_MINOR);
			return -13;
		}
		if (rec->node_type != NODE_EVDEV) {
			stat_inc(STAT_OPEN_DENIED_OWNER_UNKNOWN);
			return -13;
		}
		allowed = owner_matches(rec, &cls);
	} else if ((minor >= LEGACY_JOY_MIN && minor <= LEGACY_JOY_MAX) ||
		   (minor >= LEGACY_MOUSE_MIN && minor <= LEGACY_MOUSE_MAX)) {
		if (cls.kind == OWNER_HOST)
			allowed = 1;
		else
			stat_inc(STAT_OPEN_DENIED_OWNER_MISMATCH);
	} else if (minor >= DYNAMIC_MINOR_MIN && minor <= DYNAMIC_MINOR_MAX) {
		struct minor_owner *rec =
			bpf_map_lookup_elem(&minor_owner, &minor);
		if (!rec) {
			stat_inc(STAT_OPEN_DENIED_UNKNOWN_MINOR);
			return -13;
		}
		if (rec->node_type == NODE_EVDEV) {
			allowed = owner_matches(rec, &cls);
		} else if (rec->node_type == NODE_LEGACY) {
			if (cls.kind == OWNER_HOST)
				allowed = 1;
			else
				stat_inc(STAT_OPEN_DENIED_OWNER_MISMATCH);
		} else {
			stat_inc(STAT_OPEN_DENIED_OWNER_UNKNOWN);
			return -13;
		}
	} else {
		stat_inc(STAT_OPEN_DENIED_UNKNOWN_MINOR);
		return -13;
	}

	if (allowed) {
		stat_inc(STAT_OPEN_ALLOWED);
		return 0;
	}
	return -13;
}
