/* SPDX-License-Identifier: GPL-2.0 */
#ifndef __UINPUT_DRA_H
#define __UINPUT_DRA_H

#define UINPUT_DRA_UID_LEN 16
#define UINPUT_DRA_MAX_CGROUP_DEPTH 16

/* Major/minor layout used by the target kernel (Linux 7.2, drivers/input):
 *   joydev   : 0..15   (JOYDEV_MINOR_BASE=0, JOYDEV_MINORS=16, may spill dynamic)
 *   unused   : 16..31
 *   mousedev : 32..62, mice = 63 (MOUSEDEV_MINOR_BASE=32, MOUSEDEV_MINORS=31)
 *   evdev    : 64..95  (EVDEV_MINOR_BASE=64, EVDEV_MINORS=32)
 *   unused   : 96..255
 *   dynamic  : 256..1023 (INPUT_FIRST_DYNAMIC_DEV..INPUT_MAX_CHAR_DEVICES-1)
 * Checked against /proc/kallsyms, /sys/class/input and live uinput/uhid.
 */
#define INPUT_MAJOR 13
#define EVDEV_LEGACY_MIN 64
#define EVDEV_LEGACY_MAX 95
#define LEGACY_JOY_MIN 0
#define LEGACY_JOY_MAX 15
#define LEGACY_MOUSE_MIN 32
#define LEGACY_MOUSE_MAX 63
#define DYNAMIC_MINOR_MIN 256
#define DYNAMIC_MINOR_MAX 1023

enum owner_kind {
	OWNER_UNKNOWN = 0,
	OWNER_HOST = 1,
	OWNER_POD = 2,
	/* Inside the kubepods subtree (or another unregistered container) but
	 * not an authorized Pod. LSM denies it and the handler-isolation module
	 * treats it as Pod-side for non-evdev handler blocking. */
	OWNER_UNREGISTERED = 3,
};

enum node_type {
	NODE_UNKNOWN = 0,
	NODE_EVDEV = 1,
	NODE_LEGACY = 2,
};

enum stat_id {
	STAT_OPEN_ALLOWED = 0,
	STAT_OPEN_DENIED_UNKNOWN_MINOR,
	STAT_OPEN_DENIED_OWNER_MISMATCH,
	STAT_OPEN_DENIED_OWNER_UNKNOWN,
	STAT_OPEN_DENIED_OTHER_CONTAINER,
	STAT_CLASS_HOST,
	STAT_CLASS_POD,
	STAT_CLASS_OTHER,
	STAT_MINOR_UPDATE_FAIL,
	STAT_MINOR_WRITE_EVDEV,
	STAT_MINOR_WRITE_LEGACY,
	STAT_MINOR_WRITE_UNKNOWN_DEV,
	STAT_MINOR_DELETE,
	STAT_MINOR_CLEAN_MISMATCH,
	STAT_INPUT_MAP_UPDATE_FAIL,
	STAT_HID_MAP_UPDATE_FAIL,
	STAT_HID_PARENT_UNTRACKED,
	STAT_CLASS_PATH_READ_FAIL,
	STAT_MAX,
};

struct pod_uid_key {
	__u8 b[UINPUT_DRA_UID_LEN];
};

/* Value for the registered-pod map. Non-zero means registered. */
struct pod_reg {
	__u32 present;
	__u32 pad;
};

/* Creator/owner information for hid_device and input_dev tables. */
struct gen_owner {
	__u32 kind;
	__u32 pad;
	__u8 pod_uid[UINPUT_DRA_UID_LEN];
	__u64 cgroup_id;
	__u64 gen;
};

/* Ownership record for a dynamic major-13 minor (evdev or spilled legacy). */
struct minor_owner {
	__u32 kind;
	__u32 node_type;
	__u8 pod_uid[UINPUT_DRA_UID_LEN];
	__u64 cgroup_id;
	__u64 input_dev;
	__u64 dev_ptr;
	__u64 gen;
	__u64 created_ns;
};

/* State array indices. */
#define STATE_SWEEP_DONE 0
#define STATE_LAYOUT_VERSION 1
#define STATE_LAYOUT_VERSION_VALUE 1
#define STATE_MAX 4

#endif /* __UINPUT_DRA_H */
