// SPDX-License-Identifier: GPL-2.0
/*
 * uinput_dra_handler - optional full-mode handler isolation for
 * uinput-dra DRA virtual input devices.
 *
 * Policy: for input devices owned by a Kubernetes Pod (authoritative owner
 * recorded by the eBPF agent in its pinned "input_owner" map), only the
 * evdev handler may attach.  All other input handlers (VT keyboard, sysrq,
 * mousedev, joydev, ...) are skipped at input_attach_handler() entry by
 * returning -ENODEV.  Host-owned devices take the untouched original path.
 *
 * The module is tiny on purpose: one kprobe hook, one read-only BPF map
 * reference supplied by the agent, and counters.  Ownership classification
 * (including uhid/hid async registration) stays in the eBPF agent: BPF writes
 * input_owner at input_register_device() entry, before handlers attach.
 *
 * Target: Linux 7.2+ x86_64 (out-of-tree, built via DKMS against the running
 * kernel).  The target function is static and may be renamed by the compiler
 * (e.g. input_attach_handler.isra.0); deploy/host/install.sh resolves the
 * symbol from /proc/kallsyms and passes target_addr=0x... as a module
 * parameter.
 */

#include <linux/module.h>
#include <linux/kernel.h>
#include <linux/version.h>
#include <linux/kprobes.h>
#include <linux/ptrace.h>
#include <linux/input.h>
#include <linux/bpf.h>
#include <linux/miscdevice.h>
#include <linux/fs.h>
#include <linux/uaccess.h>
#include <linux/rcupdate.h>
#include <linux/mutex.h>
#include <linux/atomic.h>
#include <linux/ioctl.h>
#include <linux/err.h>
#include <linux/string.h>

MODULE_LICENSE("GPL");
MODULE_DESCRIPTION("uinput DRA 可选输入 handler 隔离（full 模式）");
MODULE_AUTHOR("uinput-dra");
MODULE_IMPORT_NS("BPF_INTERNAL");

#define UINPUT_DRA_HANDLER_VERSION "0.1.0"
#define UINPUT_DRA_IOC_MAGIC 'U'
#define UINPUT_DRA_IOC_BIND_MAP _IOW(UINPUT_DRA_IOC_MAGIC, 1, __u32)

/* Must match bpf/uinput_dra.h struct gen_owner and enum owner_kind. */
enum {
	UINPUT_OWNER_UNKNOWN = 0,
	UINPUT_OWNER_HOST = 1,
	UINPUT_OWNER_POD = 2,
	UINPUT_OWNER_UNREGISTERED = 3,
};

struct uinput_dra_owner {
	__u32 kind;
	__u32 pad;
	__u8 pod_uid[16];
	__u64 cgroup_id;
	__u64 gen;
};

static_assert(sizeof(struct uinput_dra_owner) == 40);

/* Module parameters. */
static unsigned long target_addr;
module_param(target_addr, ulong, 0444);
MODULE_PARM_DESC(target_addr, "解析得到的 input_attach_handler() 内核地址");

static char *target_name = "";
module_param(target_name, charp, 0444);
MODULE_PARM_DESC(target_name, "解析得到的符号名（诊断用）");

static char *version = UINPUT_DRA_HANDLER_VERSION;
module_param(version, charp, 0444);
MODULE_PARM_DESC(version, "模块 ABI 版本");

/* Hook state. */
static bool hook_installed;
static char hook_error[192];
static struct kprobe attach_kp;

/* Owner map bound by the agent through the misc device. */
static DEFINE_MUTEX(bind_mutex);
static struct bpf_map __rcu *owner_map;

/* Result counters (read-only diagnostics). */
static atomic64_t cnt_pod_evdev;
static atomic64_t cnt_pod_denied;
static atomic64_t cnt_host_allowed;
static atomic64_t cnt_unknown;
static atomic64_t cnt_missing;
static atomic64_t cnt_lookup_err;

static bool module_is_ready(void)
{
	return READ_ONCE(hook_installed) &&
	       rcu_access_pointer(owner_map) != NULL &&
	       atomic64_read(&cnt_unknown) == 0 &&
	       atomic64_read(&cnt_missing) == 0 &&
	       atomic64_read(&cnt_lookup_err) == 0;
}

static int ready_get(char *buf, const struct kernel_param *kp)
{
	(void)kp;
	return scnprintf(buf, PAGE_SIZE, "%s\n", module_is_ready() ? "Y" : "N");
}

static const struct kernel_param_ops ready_ops = {
	.get = ready_get,
};
module_param_cb(ready, &ready_ops, NULL, 0444);

static int reason_get(char *buf, const struct kernel_param *kp)
{
	(void)kp;
	if (hook_error[0])
		return scnprintf(buf, PAGE_SIZE, "%s\n", hook_error);
	if (!READ_ONCE(hook_installed))
		return scnprintf(buf, PAGE_SIZE, "target hook 未安装\n");
	if (!rcu_access_pointer(owner_map))
		return scnprintf(buf, PAGE_SIZE, "owner map 未绑定（等待 agent）\n");
	if (atomic64_read(&cnt_unknown) > 0)
		return scnprintf(buf, PAGE_SIZE,
				 "遇到未知归属（%lld）；无法保证 full 隔离\n",
				 (long long)atomic64_read(&cnt_unknown));
	if (atomic64_read(&cnt_missing) > 0)
		return scnprintf(buf, PAGE_SIZE,
				 "已注册设备缺少 input_owner 记录（%lld）\n",
				 (long long)atomic64_read(&cnt_missing));
	if (atomic64_read(&cnt_lookup_err) > 0)
		return scnprintf(buf, PAGE_SIZE,
				 "owner map 查询失败（%lld）\n",
				 (long long)atomic64_read(&cnt_lookup_err));
	return scnprintf(buf, PAGE_SIZE, "hook 已安装且 owner map 已绑定\n");
}

static const struct kernel_param_ops reason_ops = {
	.get = reason_get,
};
module_param_cb(reason, &reason_ops, NULL, 0444);

static int stats_get(char *buf, const struct kernel_param *kp)
{
	(void)kp;
	return scnprintf(buf, PAGE_SIZE,
			 "pod_evdev=%lld pod_denied=%lld host_allowed=%lld unknown=%lld missing=%lld lookup_err=%lld\n",
			 (long long)atomic64_read(&cnt_pod_evdev),
			 (long long)atomic64_read(&cnt_pod_denied),
			 (long long)atomic64_read(&cnt_host_allowed),
			 (long long)atomic64_read(&cnt_unknown),
			 (long long)atomic64_read(&cnt_missing),
			 (long long)atomic64_read(&cnt_lookup_err));
}

static const struct kernel_param_ops stats_ops = {
	.get = stats_get,
};
module_param_cb(stats, &stats_ops, NULL, 0444);

/*
 * Look up the authoritative owner of an input_dev in the agent's BPF map.
 * Returns:
 *   >= 0 : owner kind (0 unknown, 1 host, 2 pod, 3 unregistered-kubepods)
 *   -1   : map not bound (module not ready, no policy applied)
 *   -2   : lookup error
 *   -3   : no record for this device
 */
static int lookup_owner(struct input_dev *dev)
{
	struct bpf_map *map;
	struct uinput_dra_owner *rec;
	__u64 key = (__u64)(unsigned long)dev;
	int kind = -3;
	bool found = false;

	rcu_read_lock();
	map = rcu_dereference(owner_map);
	if (!map) {
		rcu_read_unlock();
		return -1;
	}
	if (!map->ops || !map->ops->map_lookup_elem) {
		rcu_read_unlock();
		return -2;
	}
	rec = map->ops->map_lookup_elem(map, &key);
	if (rec) {
		kind = READ_ONCE(rec->kind);
		found = true;
	}
	rcu_read_unlock();
	return found ? kind : -3;
}

#if defined(CONFIG_X86_64)
/*
 * Return from the hooked function before its body executes.  The kprobe is
 * installed at function entry, so the caller's return address is at the top
 * of the stack and no callee-saved registers have been touched.  Returning 1
 * from the pre_handler tells kprobe to skip single-stepping/post-handling and
 * resume at the modified instruction pointer.
 */
static void skip_input_attach(struct pt_regs *regs)
{
	unsigned long ret_addr = READ_ONCE(*(unsigned long *)regs->sp);

	regs->ip = ret_addr;
	regs->sp += sizeof(unsigned long);
	regs_set_return_value(regs, (unsigned long)-ENODEV);
}

/*
 * ftrace-based kprobes return through the ftrace trampoline: the trampoline
 * performs the final RET into our modified IP, so jumping directly to the
 * caller's return address would not pop the caller's return slot.  Redirect to
 * this tiny function instead; entering it via the trampoline RET gives it the
 * exact stack layout of a normal return from input_attach_handler(), and its
 * own RET returns -ENODEV to the original caller.
 */
static noinline int uinput_dra_skip_return(void)
{
	return -ENODEV;
}
#endif

static int handler_pre(struct kprobe *p, struct pt_regs *regs)
{
#if !defined(CONFIG_X86_64)
	return 0;
#else
	struct input_dev *dev;
	struct input_handler *handler;
	bool is_evdev;
	int owner;

	if (!READ_ONCE(hook_installed))
		return 0;

	dev = (struct input_dev *)regs_get_kernel_argument(regs, 0);
	handler = (struct input_handler *)regs_get_kernel_argument(regs, 1);
	if (!dev || !handler)
		return 0;

	/*
	 * handler->name is a kernel-owned static string identifying the
	 * registered handler (not a device field controlled by userspace).
	 * Only evdev is allowed for Pod-owned devices; every other handler
	 * (kbd, sysrq, mousedev, joydev, future global handlers) is skipped.
	 */
	is_evdev = handler->name && strcmp(handler->name, "evdev") == 0;

	owner = lookup_owner(dev);
	if (owner == -1)
		return 0; /* module not ready: no policy applied */
	if (owner == -2) {
		atomic64_inc(&cnt_lookup_err);
		return 0; /* do not harm host; ready becomes N */
	}
	if (owner == -3) {
		atomic64_inc(&cnt_missing);
		return 0; /* do not harm host; ready becomes N */
	}

	if (owner == UINPUT_OWNER_POD || owner == UINPUT_OWNER_UNREGISTERED) {
		if (is_evdev) {
			atomic64_inc(&cnt_pod_evdev);
			return 0;
		}
		atomic64_inc(&cnt_pod_denied);
#if defined(CONFIG_X86_64)
		if (kprobe_ftrace(p))
			instruction_pointer_set(regs, (unsigned long)uinput_dra_skip_return);
		else
			skip_input_attach(regs);
#endif
		return 1;
	}

	if (owner == UINPUT_OWNER_HOST) {
		atomic64_inc(&cnt_host_allowed);
		return 0;
	}

	/* Unknown ownership: never harm host devices; report full not ready. */
	atomic64_inc(&cnt_unknown);
	return 0;
#endif
}

static int bind_owner_map(u32 ufd)
{
	struct bpf_map *map;
	struct bpf_map *old;

	map = bpf_map_get(ufd);
	if (IS_ERR(map))
		return PTR_ERR(map);

	if (map->map_type != BPF_MAP_TYPE_HASH ||
	    map->key_size != sizeof(__u64) ||
	    map->value_size != sizeof(struct uinput_dra_owner) ||
	    strncmp(map->name, "input_owner", sizeof("input_owner")) != 0 ||
	    !map->ops || !map->ops->map_lookup_elem) {
		bpf_map_put(map);
		return -EINVAL;
	}

	mutex_lock(&bind_mutex);
	old = rcu_dereference_protected(owner_map,
					lockdep_is_held(&bind_mutex));
	if (old == map) {
		mutex_unlock(&bind_mutex);
		bpf_map_put(map);
		return 0;
	}
	rcu_assign_pointer(owner_map, map);
	mutex_unlock(&bind_mutex);

	synchronize_rcu();
	if (old)
		bpf_map_put(old);
	return 0;
}

static long handler_dev_ioctl(struct file *file, unsigned int cmd,
			      unsigned long arg)
{
	__u32 ufd;

	(void)file;
	if (cmd != UINPUT_DRA_IOC_BIND_MAP)
		return -ENOTTY;
	if (copy_from_user(&ufd, (void __user *)arg, sizeof(ufd)))
		return -EFAULT;
	return bind_owner_map(ufd);
}

static const struct file_operations handler_fops = {
	.owner = THIS_MODULE,
	.unlocked_ioctl = handler_dev_ioctl,
};

static struct miscdevice handler_misc = {
	.minor = MISC_DYNAMIC_MINOR,
	.name = "uinput_dra_handler",
	.fops = &handler_fops,
	.mode = 0600,
};

static int __init uinput_dra_handler_init(void)
{
	int ret;

	memset(&attach_kp, 0, sizeof(attach_kp));
	attach_kp.pre_handler = handler_pre;

#if !defined(CONFIG_X86_64)
	snprintf(hook_error, sizeof(hook_error),
		 "不支持的架构（仅实现 x86_64）");
#else
	if (target_addr == 0) {
		snprintf(hook_error, sizeof(hook_error),
			 "未提供 target_addr（未解析 input_attach_handler 符号）");
	} else {
		attach_kp.addr = (kprobe_opcode_t *)target_addr;
		ret = register_kprobe(&attach_kp);
		if (ret != 0) {
			snprintf(hook_error, sizeof(hook_error),
				 "register_kprobe(0x%lx, %s) 失败：%d",
				 target_addr, target_name ? target_name : "?", ret);
		} else {
			WRITE_ONCE(hook_installed, true);
			pr_info("uinput_dra_handler: 已在 0x%lx（%s）安装 hook\n",
				target_addr, target_name ? target_name : "?");
		}
	}
#endif

	ret = misc_register(&handler_misc);
	if (ret != 0) {
		pr_err("uinput_dra_handler: misc_register 失败：%d\n", ret);
		if (READ_ONCE(hook_installed)) {
			unregister_kprobe(&attach_kp);
			WRITE_ONCE(hook_installed, false);
		}
		return ret;
	}

	if (hook_error[0])
		pr_warn("uinput_dra_handler: 已加载但未就绪：%s\n", hook_error);
	return 0;
}

static void __exit uinput_dra_handler_exit(void)
{
	struct bpf_map *map;

	if (READ_ONCE(hook_installed)) {
		unregister_kprobe(&attach_kp);
		WRITE_ONCE(hook_installed, false);
	}
	misc_deregister(&handler_misc);

	mutex_lock(&bind_mutex);
	map = rcu_dereference_protected(owner_map,
					lockdep_is_held(&bind_mutex));
	rcu_assign_pointer(owner_map, NULL);
	mutex_unlock(&bind_mutex);
	synchronize_rcu();
	if (map)
		bpf_map_put(map);
}

module_init(uinput_dra_handler_init);
module_exit(uinput_dra_handler_exit);
