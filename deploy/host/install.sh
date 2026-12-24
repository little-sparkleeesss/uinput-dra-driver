#!/bin/sh
# Host-side install/uninstall script for the uinput-dra host artifacts.
#
# Run as root on a node. Idempotent: only files owned by this installer are
# created or removed; existing containerd/k3s configuration files and host
# /dev, udev rules and /etc/group are never modified.
#
# Usage:
#   install.sh [--install|--uninstall] [--bindir DIR] [--runc PATH]
#              [--config-dir DIR] [--binary PATH] [--selinux]
#              [--selinux-pkg FILE] [--kernel-module]
#              [--module-source DIR] [--module-name NAME]
#
# See deploy/host/README.md for details and rollback instructions.

set -eu

PROG=$(basename "$0")
DEFAULT_BINDIR=/usr/local/bin
DEFAULT_CONFIG_DIR=/etc/uinput-dra
DEFAULT_RUNC_CANDIDATES="/var/lib/rancher/k3s/data/current/bin/runc /usr/bin/runc /usr/local/bin/runc"

K3S_DROPIN_DIR=/var/lib/rancher/k3s/agent/etc/containerd/config-v3.toml.d
K3S_DROPIN="$K3S_DROPIN_DIR/99-uinput-dra.toml"
STOCK_DROPIN_DIR=/etc/containerd/config.toml.d
STOCK_DROPIN="$STOCK_DROPIN_DIR/99-uinput-dra.toml"

CDI_DIR=/var/run/cdi
STATE_DIR=/var/lib/uinput-dra
BPF_FS_DIR=/sys/fs/bpf

SELINUX_MODULE=uinput_dra

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
DEFAULT_BINARY_SOURCE="$SCRIPT_DIR/../../bin/uinput-dra-runc"
DEFAULT_SELINUX_SOURCE="$SCRIPT_DIR/../selinux/uinput-dra.te"
DEFAULT_SELINUX_PP="$SCRIPT_DIR/../selinux/uinput_dra.pp"
DEFAULT_MODULE_SOURCE="$SCRIPT_DIR/../../kernel/uinput_dra_handler"
DEFAULT_MODULE_NAME=uinput_dra_handler

NEWLINE='
'

usage() {
	cat <<EOF
用法：$PROG [选项]

安装或卸载 uinput-dra 宿主侧产物（runc 包装器及可选的 SELinux 策略 / 内核模块）。

选项：
  --install            安装产物（默认）。
  --uninstall          移除本脚本写入的 drop-in 与 runc.json 配置（保留目录和
                       包装器二进制）。
  --bindir DIR         包装器二进制安装目录（默认：$DEFAULT_BINDIR）。
  --runc PATH          显式指定真实 runc 二进制路径（默认：自动探测，并保留
                       runc.json 中已有的有效 realRunc 值）。
  --config-dir DIR     runc.json 配置目录（默认：$DEFAULT_CONFIG_DIR）。
  --binary PATH        待安装的包装器二进制（默认：
                       $DEFAULT_BINARY_SOURCE）。
  --selinux            同时安装 SELinux 策略模块（尽力而为；见
                       deploy/selinux/README.md）。存在预编译的
                       deploy/selinux/uinput_dra.pp 时直接使用，否则从
                       deploy/selinux/uinput-dra.te 编译。
  --selinux-pkg FILE   与 --selinux 配合，显式指定预编译的 SELinux 策略包
                       （.pp，覆盖自动探测）。
  --kernel-module      与 --install 配合：通过宿主 DKMS 构建并加载可选的
                       handler-isolation 内核模块（full 模式）。
                       与 --uninstall 配合：卸载模块，并移除其 DKMS 注册和
                       暂存的源码目录。
  --module-source DIR  DKMS 模块源码目录（默认：
                       $DEFAULT_MODULE_SOURCE）。
  --module-name NAME   内核模块名（默认：$DEFAULT_MODULE_NAME）。
  -h, --help           显示本帮助。

本脚本不会重启 k3s 或 containerd，只打印重启提示。
EOF
}

log() {
	printf '%s: %s\n' "$PROG" "$*"
}

warn() {
	printf '%s: 警告：%s\n' "$PROG" "$*" >&2
}

die() {
	printf '%s: 错误：%s\n' "$PROG" "$*" >&2
	exit 1
}

abs_path() {
	case "$1" in
		/*) printf '%s\n' "$1" ;;
		*) printf '%s/%s\n' "$(pwd)" "$1" ;;
	esac
}

strip_trailing_slashes() {
	p=$1
	while [ "$p" != "/" ] && [ "${p%/}" != "$p" ]; do
		p=${p%/}
	done
	printf '%s\n' "$p"
}

validate_no_newline() {
	case "$1" in
		*"$NEWLINE"*) die "路径包含换行符，拒绝使用" ;;
	esac
}

json_escape() {
	printf '%s' "$1" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g'
}

toml_escape() {
	printf '%s' "$1" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g'
}

path_is_executable() {
	[ -n "$1" ] && [ -f "$1" ] && [ -x "$1" ]
}

# same_path prints nothing; returns 0 when both paths resolve to the same file.
same_path() {
	if command -v readlink >/dev/null 2>&1; then
		ra=$(readlink -f -- "$1" 2>/dev/null || printf '%s' "$1")
		rb=$(readlink -f -- "$2" 2>/dev/null || printf '%s' "$2")
		[ "$ra" = "$rb" ]
	else
		[ "$1" = "$2" ]
	fi
}

ensure_dir() {
	dir=$1
	mode=$2
	if [ -d "$dir" ]; then
		return 0
	fi
	mkdir -p -- "$dir" || die "创建目录失败：$dir"
	chmod "$mode" "$dir" || die "执行 chmod $mode $dir 失败"
	log "已创建目录 $dir（$mode）"
}

# install_text DEST MODE reads content from stdin and atomically installs it at
# DEST with MODE. If DEST already has identical content, it is left untouched.
install_text() {
	dest=$1
	mode=$2
	dir=$(dirname -- "$dest")
	base=$(basename -- "$dest")
	tmp="$dir/.$base.tmp.$$"
	if ! cat > "$tmp"; then
		rm -f -- "$tmp"
		die "写入临时文件失败：$tmp"
	fi
	if [ -f "$dest" ] && cmp -s "$tmp" "$dest"; then
		rm -f -- "$tmp"
		log "内容未变化：$dest"
		return 0
	fi
	if ! chmod "$mode" "$tmp"; then
		rm -f -- "$tmp"
		die "chmod $tmp 失败"
	fi
	if ! mv -f -- "$tmp" "$dest"; then
		rm -f -- "$tmp"
		die "安装 $dest 失败"
	fi
	log "已写入：$dest"
}

remove_file() {
	f=$1
	if [ -e "$f" ] || [ -L "$f" ]; then
		rm -f -- "$f" || die "删除 $f 失败"
		log "已删除：$f"
		return 0
	fi
	log "不存在（跳过）：$f"
	return 1
}

ensure_bpf_mounted() {
	if awk '$2 == "/sys/fs/bpf" && $3 == "bpf" { found = 1 } END { exit(found ? 0 : 1) }' /proc/mounts 2>/dev/null; then
		log "bpffs 已挂载于 $BPF_FS_DIR"
		return 0
	fi
	if [ ! -d "$BPF_FS_DIR" ]; then
		mkdir -p -- "$BPF_FS_DIR" || die "创建 $BPF_FS_DIR 失败"
	fi
	if ! mount -t bpf bpf "$BPF_FS_DIR"; then
		die "在 $BPF_FS_DIR 挂载 bpffs 失败（agent 需要它来保存 pinned maps/links）"
	fi
	log "已在 $BPF_FS_DIR 挂载 bpffs"
}

# detect_real_runc sets REAL_RUNC. It exits via die on an invalid explicit
# --runc, otherwise returns 1 when no candidate is usable.
detect_real_runc() {
	if [ -n "$RUNC_OVERRIDE" ]; then
		cand=$RUNC_OVERRIDE
		case "$cand" in
			/*) ;;
			*) cand=$(abs_path "$cand") ;;
		esac
		cand=$(strip_trailing_slashes "$cand")
		validate_no_newline "$cand"
		if ! path_is_executable "$cand"; then
			die "--runc 不是可执行文件：$cand"
		fi
		if same_path "$cand" "$WRAPPER_PATH"; then
			die "--runc 指向包装器二进制自身：$cand"
		fi
		REAL_RUNC=$cand
		return 0
	fi

	# Preserve an existing valid realRunc setting from runc.json (the file is
	# rewritten in canonical form only if the value is still valid).
	if [ -f "$CONFIG_DIR/runc.json" ]; then
		existing=$(sed -n 's/.*"realRunc"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$CONFIG_DIR/runc.json" 2>/dev/null | head -n 1 || true)
		if [ -n "$existing" ] && path_is_executable "$existing" && ! same_path "$existing" "$WRAPPER_PATH"; then
			log "沿用 $CONFIG_DIR/runc.json 中已有的 realRunc：$existing" >&2
			REAL_RUNC=$existing
			return 0
		fi
	fi

	for cand in $DEFAULT_RUNC_CANDIDATES; do
		if path_is_executable "$cand" && ! same_path "$cand" "$WRAPPER_PATH"; then
			REAL_RUNC=$cand
			return 0
		fi
	done

	if command -v runc >/dev/null 2>&1; then
		cand=$(command -v runc)
		case "$cand" in
			/*) ;;
			*) cand=$(abs_path "$cand") ;;
		esac
		cand=$(strip_trailing_slashes "$cand")
		if path_is_executable "$cand" && ! same_path "$cand" "$WRAPPER_PATH"; then
			REAL_RUNC=$cand
			return 0
		fi
		warn "忽略 PATH 中的 runc（$cand）：不可执行或与包装器二进制为同一文件"
	fi
	return 1
}

install_binary() {
	if [ ! -f "$BINARY_SOURCE" ] || [ ! -r "$BINARY_SOURCE" ]; then
		die "找不到包装器二进制或不可读：$BINARY_SOURCE（请先执行 'make bins' 或 'go build -o bin/uinput-dra-runc ./cmd/uinput-dra-runc'，或传入 --binary PATH）"
	fi
	if ! command -v install >/dev/null 2>&1; then
		die "需要 'install' 工具（coreutils）"
	fi
	ensure_dir "$BINDIR" 0755
	tmp="$BINDIR/.uinput-dra-runc.tmp.$$"
	if ! install -m 0755 -- "$BINARY_SOURCE" "$tmp"; then
		rm -f -- "$tmp"
		die "安装包装器二进制到 $tmp 失败"
	fi
	if ! mv -f -- "$tmp" "$WRAPPER_PATH"; then
		rm -f -- "$tmp"
		die "安装包装器二进制到 $WRAPPER_PATH 失败"
	fi
	log "已安装包装器二进制：$WRAPPER_PATH"
}

write_dropins() {
	ensure_dir "$K3S_DROPIN_DIR" 0755
	install_text "$K3S_DROPIN" 0644 <<EOF
# 由 uinput-dra deploy/host/install.sh 管理；请勿手工编辑。
# k3s containerd 配置 v3 drop-in：让 runc runtime 经由 uinput-dra
# device cgroup 包装器执行。需要 k3s 合并 config-v3.toml.d
# （见 deploy/host/README.md）并重启 k3s 后生效。
[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runc.options]
  BinaryName = "$(toml_escape "$WRAPPER_PATH")"
EOF

	ensure_dir "$STOCK_DROPIN_DIR" 0755
	install_text "$STOCK_DROPIN" 0644 <<EOF
# 由 uinput-dra deploy/host/install.sh 管理；请勿手工编辑。
# stock containerd 不会自动加载 config.toml.d。启用本片段请在
# /etc/containerd/config.toml 顶部（任何 [table] 段之前）加入下面一行，
# 然后重启 containerd：
#   imports = ["/etc/containerd/config.toml.d/*.toml"]
[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runc.options]
  BinaryName = "$(toml_escape "$WRAPPER_PATH")"
EOF
}

install_selinux_policy() {
	selinux_enabled=0
	if command -v selinuxenabled >/dev/null 2>&1 && selinuxenabled; then
		selinux_enabled=1
	fi
	if [ "$selinux_enabled" -ne 1 ]; then
		log "宿主未启用 SELinux；跳过 --selinux 策略模块安装（策略源码：deploy/selinux/uinput-dra.te）"
		return 0
	fi
	if ! command -v semodule >/dev/null 2>&1; then
		die "已请求 --selinux，但找不到 'semodule'"
	fi
	pkg=
	if [ -n "$SELINUX_PKG" ]; then
		if [ ! -f "$SELINUX_PKG" ]; then
			die "找不到 --selinux-pkg 指定的文件：$SELINUX_PKG"
		fi
		pkg=$SELINUX_PKG
	elif [ -f "$DEFAULT_SELINUX_PP" ]; then
		pkg=$DEFAULT_SELINUX_PP
	fi
	if [ -n "$pkg" ]; then
		semodule -i "$pkg" || die "semodule -i 安装 $SELINUX_MODULE（$pkg）失败"
		log "已从 $pkg 安装 SELinux 策略模块 $SELINUX_MODULE（见 deploy/selinux/README.md）"
		return 0
	fi
	for tool in checkmodule semodule_package; do
		if ! command -v "$tool" >/dev/null 2>&1; then
			die "已请求 --selinux，但找不到 '$tool'（请安装 policycoreutils-devel 或传入 --selinux-pkg PATH）"
		fi
	done
	te=${SELINUX_SOURCE:-$DEFAULT_SELINUX_SOURCE}
	if [ ! -f "$te" ]; then
		die "找不到 SELinux 策略源码：$te"
	fi
	tmpdir=$(mktemp -d) || die "创建临时目录失败"
	trap 'rm -rf -- "$tmpdir"' EXIT HUP INT TERM
	checkmodule -M -m -o "$tmpdir/$SELINUX_MODULE.mod" "$te" || die "checkmodule 编译 $te 失败（见 deploy/selinux/README.md）"
	semodule_package -o "$tmpdir/$SELINUX_MODULE.pp" -m "$tmpdir/$SELINUX_MODULE.mod" || die "semodule_package 打包失败"
	semodule -i "$tmpdir/$SELINUX_MODULE.pp" || die "semodule -i 安装 $SELINUX_MODULE 失败"
	rm -rf -- "$tmpdir"
	trap - EXIT HUP INT TERM
	log "已安装 SELinux 策略模块 $SELINUX_MODULE（见 deploy/selinux/README.md）"
}

uninstall_selinux_policy() {
	if ! command -v semodule >/dev/null 2>&1; then
		warn "找不到 semodule；跳过 SELinux 策略模块移除"
		return 0
	fi
	if semodule -l 2>/dev/null | awk '{print $1}' | grep -qx "$SELINUX_MODULE"; then
		semodule -r "$SELINUX_MODULE" || die "移除 SELinux 策略模块 $SELINUX_MODULE 失败"
		log "已移除 SELinux 策略模块 $SELINUX_MODULE"
	else
		log "SELinux 策略模块 $SELINUX_MODULE 未安装（跳过）"
	fi
}

module_parse_dkms_conf() {
	conf="$MODULE_SOURCE/dkms.conf"
	if [ ! -f "$conf" ]; then
		die "找不到内核模块源码：$conf（请传入 --module-source DIR）"
	fi
	PACKAGE_NAME=$(sed -n 's/^[[:space:]]*PACKAGE_NAME[[:space:]]*=[[:space:]]*//p' "$conf" | head -n 1 | sed -e 's/[[:space:]]*$//' -e 's/^"\(.*\)"$/\1/' -e "s/^'\(.*\)'$/\1/")
	PACKAGE_VERSION=$(sed -n 's/^[[:space:]]*PACKAGE_VERSION[[:space:]]*=[[:space:]]*//p' "$conf" | head -n 1 | sed -e 's/[[:space:]]*$//' -e 's/^"\(.*\)"$/\1/' -e "s/^'\(.*\)'$/\1/")
	if [ -z "$PACKAGE_NAME" ] || [ -z "$PACKAGE_VERSION" ]; then
		die "dkms.conf 缺少 PACKAGE_NAME/PACKAGE_VERSION：$conf"
	fi
	for v in "$PACKAGE_NAME" "$PACKAGE_VERSION"; do
		case "$v" in
			*[!A-Za-z0-9._+~-]*)
				die "dkms.conf 中的值含不安全字符：$v"
				;;
		esac
	done
}

module_find_file() {
	mf_release=$1
	MODULE_FILE=
	for dir in \
		"/lib/modules/$mf_release/updates/dkms" \
		"/lib/modules/$mf_release/extra" \
		"/lib/modules/$mf_release/extra/uinput-dra" \
		"/usr/lib/modules/$mf_release/updates/dkms" \
		"/usr/lib/modules/$mf_release/extra" \
		"/usr/lib/modules/$mf_release/extra/uinput-dra"; do
		for ext in .ko .ko.xz .ko.gz .ko.zst; do
			if [ -f "$dir/$MODULE_NAME$ext" ]; then
				MODULE_FILE="$dir/$MODULE_NAME$ext"
				return 0
			fi
		done
	done
	return 1
}

module_resolve_target() {
	if [ ! -r /proc/kallsyms ]; then
		die "无法读取 /proc/kallsyms"
	fi
	if ! out=$(awk -v sym="input_attach_handler" '
		NF >= 3 && $2 ~ /^[tT]$/ && $1 ~ /^[0-9a-fA-F]+$/ && $1 !~ /^0+$/ {
			if (index($3, ".cold") != 0)
				next
			if ($3 == sym)
				prio = 0
			else if (index($3, sym ".") == 1)
				prio = 1
			else
				next
			if (best == "" || prio < best_prio || (prio == best_prio && $3 < best)) {
				best = $3
				best_prio = prio
				addr = $1
			}
		}
		END {
			if (best == "")
				exit 1
			printf "%s %s\n", addr, best
		}' /proc/kallsyms); then
		die "在 /proc/kallsyms 中找不到 input_attach_handler 符号（地址可能被 kptr_restrict 隐藏）"
	fi
	ATTACH_ADDR=${out%% *}
	ATTACH_SYMBOL=${out#* }
}

rmmod_module() {
	if command -v rmmod >/dev/null 2>&1; then
		rmmod "$MODULE_NAME"
		return $?
	fi
	for p in /usr/sbin/rmmod /usr/bin/rmmod /sbin/rmmod /bin/rmmod; do
		if [ -x "$p" ]; then
			"$p" "$MODULE_NAME"
			return $?
		fi
	done
	warn "找不到 rmmod"
	return 1
}

module_log_status() {
	if [ -d "/sys/module/$MODULE_NAME" ]; then
		ready_val=$(cat "/sys/module/$MODULE_NAME/parameters/ready" 2>/dev/null || true)
		reason_val=$(cat "/sys/module/$MODULE_NAME/parameters/reason" 2>/dev/null || true)
		log "模块 $MODULE_NAME 已加载：ready=${ready_val:-?} reason=${reason_val:-?}"
		case "${reason_val:-}" in
			*"owner map 未绑定"*)
				log "提示：agent DaemonSet 启动后会自动绑定 owner map，绑定后 ready 变为 Y"
				;;
		esac
	else
		log "模块 $MODULE_NAME 未加载"
	fi
}

install_kernel_module() {
	module_parse_dkms_conf
	if ! command -v dkms >/dev/null 2>&1; then
		die "--kernel-module 需要宿主安装 dkms（以及匹配内核的 kernel-devel、gcc/make 和 kmod）"
	fi
	release=$(uname -r)
	if [ ! -f "/lib/modules/$release/build/Makefile" ] && [ ! -f "/usr/lib/modules/$release/build/Makefile" ]; then
		die "未安装匹配当前内核的头文件（缺少 /lib/modules/$release/build）"
	fi
	stage_dir="/usr/src/$PACKAGE_NAME-$PACKAGE_VERSION"
	rm -rf -- "$stage_dir" || die "清理 $stage_dir 失败"
	mkdir -p -- "$stage_dir" || die "创建 $stage_dir 失败"
	cp -a "$MODULE_SOURCE/." "$stage_dir/" || die "从 $MODULE_SOURCE 暂存模块源码失败"
	log "已暂存模块源码：$stage_dir"

	if ! out=$(dkms add -m "$PACKAGE_NAME" -v "$PACKAGE_VERSION" 2>&1); then
		case "$out" in
			*already*)
				log "DKMS 模块 $PACKAGE_NAME/$PACKAGE_VERSION 已添加"
				;;
			*)
				die "dkms add 失败：$out"
				;;
		esac
	fi
	if ! out=$(dkms build -m "$PACKAGE_NAME" -v "$PACKAGE_VERSION" -k "$release" --force 2>&1); then
		die "dkms build 失败：$out"
	fi
	if ! out=$(dkms install -m "$PACKAGE_NAME" -v "$PACKAGE_VERSION" -k "$release" --force 2>&1); then
		# Some distros configure a post_transaction hook (e.g. dracut) whose
		# failure makes dkms exit non-zero even though the module was installed.
		if ! module_find_file "$release"; then
			die "dkms install 失败：$out"
		fi
		log "dkms install 返回非零，但模块文件已存在：$out"
	fi
	if ! module_find_file "$release"; then
		die "dkms install 已完成，但在 /lib/modules/$release 下找不到构建出的模块文件"
	fi
	log "已安装模块文件：$MODULE_FILE"

	# Unload an older module version, or one auto-loaded by DKMS without the
	# required target_addr parameter, so it can be reloaded correctly.
	if [ -d "/sys/module/$MODULE_NAME" ]; then
		cur_version=$(cat "/sys/module/$MODULE_NAME/parameters/version" 2>/dev/null || true)
		if [ -n "$cur_version" ] && [ "$cur_version" != "$PACKAGE_VERSION" ]; then
			if ! rmmod_module; then
				die "卸载旧模块 $MODULE_NAME（版本 $cur_version）失败（期望版本 $PACKAGE_VERSION）"
			fi
			log "已卸载旧模块 $MODULE_NAME（版本 $cur_version）"
		fi
	fi
	if [ -d "/sys/module/$MODULE_NAME" ]; then
		ready_val=$(cat "/sys/module/$MODULE_NAME/parameters/ready" 2>/dev/null || true)
		reason_val=$(cat "/sys/module/$MODULE_NAME/parameters/reason" 2>/dev/null || true)
		if [ "$ready_val" != "Y" ]; then
			case "$reason_val" in
				*target_addr*)
					if ! rmmod_module; then
						die "卸载自动加载的模块 $MODULE_NAME 失败：$reason_val"
					fi
					log "已卸载无 target_addr 自动加载的模块 $MODULE_NAME"
					;;
			esac
		fi
	fi
	if [ -d "/sys/module/$MODULE_NAME" ]; then
		log "模块 $MODULE_NAME 已加载，保持现状"
		module_log_status
		return 0
	fi

	module_resolve_target
	log "已解析 $ATTACH_SYMBOL，地址 0x$ATTACH_ADDR"
	insmod_bin=
	for p in /usr/sbin/insmod /usr/bin/insmod /sbin/insmod /bin/insmod; do
		if [ -x "$p" ]; then
			insmod_bin=$p
			break
		fi
	done
	if [ -z "$insmod_bin" ]; then
		die "找不到 insmod（请安装 kmod）"
	fi
	if ! out=$("$insmod_bin" "$MODULE_FILE" "target_addr=0x$ATTACH_ADDR" "target_name=$ATTACH_SYMBOL" 2>&1); then
		if [ -d "/sys/module/$MODULE_NAME" ]; then
			log "insmod 报错但模块已加载：$out"
		else
			die "insmod 失败（Secure Boot 下模块未签名？）：$out"
		fi
	fi
	if [ ! -d "/sys/module/$MODULE_NAME" ]; then
		die "insmod 返回成功，但 /sys/module/$MODULE_NAME 不存在"
	fi
	log "已加载模块 $MODULE_NAME（target=$ATTACH_SYMBOL addr=0x$ATTACH_ADDR）"
	module_log_status
}

uninstall_kernel_module() {
	if [ -d "/sys/module/$MODULE_NAME" ]; then
		if ! rmmod_module; then
			die "卸载内核模块 $MODULE_NAME 失败"
		fi
		log "已卸载内核模块 $MODULE_NAME"
	else
		log "内核模块 $MODULE_NAME 未加载（跳过）"
	fi
	if [ -f "$MODULE_SOURCE/dkms.conf" ]; then
		module_parse_dkms_conf
		if command -v dkms >/dev/null 2>&1; then
			if out=$(dkms remove -m "$PACKAGE_NAME" -v "$PACKAGE_VERSION" --all 2>&1); then
				log "已移除 DKMS 模块 $PACKAGE_NAME/$PACKAGE_VERSION"
			else
				case "$out" in
					*"not found"*|*"does not exist"*|*"not in DKMS"*)
						log "DKMS 模块 $PACKAGE_NAME/$PACKAGE_VERSION 未注册（跳过）"
						;;
					*)
						warn "dkms remove 失败：$out"
						;;
				esac
			fi
		else
			warn "找不到 dkms；跳过 dkms remove"
		fi
		stage_dir="/usr/src/$PACKAGE_NAME-$PACKAGE_VERSION"
		if [ -d "$stage_dir" ]; then
			rm -rf -- "$stage_dir" || warn "删除 $stage_dir 失败"
			log "已删除暂存源码：$stage_dir"
		fi
	else
		warn "在 $MODULE_SOURCE/dkms.conf 找不到模块源码；跳过 dkms remove 和源码清理"
	fi
	log "提示：卸载内核模块无需重启运行时；卸载后 agent 会回到 baseline 模式"
}

do_install() {
	ensure_dir "$CDI_DIR" 0755
	ensure_dir "$STATE_DIR" 0750
	ensure_dir "$CONFIG_DIR" 0755
	ensure_bpf_mounted

	install_binary

	if ! detect_real_runc; then
		die "找不到可用的真实 runc 二进制；已检查：$DEFAULT_RUNC_CANDIDATES 和 PATH（排除 $WRAPPER_PATH）。请传入 --runc PATH"
	fi
	log "真实 runc：$REAL_RUNC"
	install_text "$CONFIG_DIR/runc.json" 0644 <<EOF
{"realRunc":"$(json_escape "$REAL_RUNC")"}
EOF

	write_dropins

	if [ "$DO_SELINUX" -eq 1 ]; then
		install_selinux_policy
	fi

	if [ "$DO_MODULE" -eq 1 ]; then
		install_kernel_module
	fi

	log "安装完成"
	log "需要重启：请在本节点重启 k3s（server）/ k3s-agent，使 containerd 加载 $K3S_DROPIN"
	log "若使用 stock containerd 而非 k3s：请在 /etc/containerd/config.toml 顶部加入 imports = [\"/etc/containerd/config.toml.d/*.toml\"] 并重启 containerd"
}

do_uninstall() {
	removed_dropin=0
	if remove_file "$K3S_DROPIN"; then
		removed_dropin=1
	fi
	if remove_file "$STOCK_DROPIN"; then
		removed_dropin=1
	fi
	if [ -e "$CONFIG_DIR/runc.json" ] || [ -L "$CONFIG_DIR/runc.json" ]; then
		rm -f -- "$CONFIG_DIR/runc.json" || die "删除 $CONFIG_DIR/runc.json 失败"
		log "已删除：$CONFIG_DIR/runc.json"
	else
		log "不存在（跳过）：$CONFIG_DIR/runc.json"
	fi
	if [ "$DO_SELINUX" -eq 1 ]; then
		uninstall_selinux_policy
	fi
	if [ "$DO_MODULE" -eq 1 ]; then
		uninstall_kernel_module
	fi

	log "卸载完成（目录 $CDI_DIR、$STATE_DIR、$CONFIG_DIR 和包装器二进制 $WRAPPER_PATH 保留在原处）"
	if [ "$removed_dropin" -eq 1 ]; then
		log "需要重启：请重启 k3s（server）/ k3s-agent 或 containerd 以应用回滚"
		log "重启后可删除包装器二进制：rm -f -- '$WRAPPER_PATH'"
	else
		log "未发现 drop-in 文件；无需重启"
	fi
}

# --- argument parsing -------------------------------------------------------

ACTION=install
BINDIR=$DEFAULT_BINDIR
CONFIG_DIR=$DEFAULT_CONFIG_DIR
RUNC_OVERRIDE=
BINARY_SOURCE=$DEFAULT_BINARY_SOURCE
SELINUX_SOURCE=$DEFAULT_SELINUX_SOURCE
SELINUX_PKG=
DO_SELINUX=0
DO_MODULE=0
MODULE_SOURCE=$DEFAULT_MODULE_SOURCE
MODULE_NAME=$DEFAULT_MODULE_NAME

while [ $# -gt 0 ]; do
	case "$1" in
		--install)
			ACTION=install
			shift
			;;
		--uninstall)
			ACTION=uninstall
			shift
			;;
		--bindir)
			[ $# -ge 2 ] || die "--bindir 需要一个参数值"
			BINDIR=$2
			shift 2
			;;
		--bindir=*)
			BINDIR=${1#*=}
			shift
			;;
		--runc)
			[ $# -ge 2 ] || die "--runc 需要一个参数值"
			RUNC_OVERRIDE=$2
			shift 2
			;;
		--runc=*)
			RUNC_OVERRIDE=${1#*=}
			shift
			;;
		--config-dir)
			[ $# -ge 2 ] || die "--config-dir 需要一个参数值"
			CONFIG_DIR=$2
			shift 2
			;;
		--config-dir=*)
			CONFIG_DIR=${1#*=}
			shift
			;;
		--binary)
			[ $# -ge 2 ] || die "--binary 需要一个参数值"
			BINARY_SOURCE=$2
			shift 2
			;;
		--binary=*)
			BINARY_SOURCE=${1#*=}
			shift
			;;
		--selinux)
			DO_SELINUX=1
			shift
			;;
		--selinux-pkg)
			[ $# -ge 2 ] || die "--selinux-pkg 需要一个参数值"
			SELINUX_PKG=$2
			shift 2
			;;
		--selinux-pkg=*)
			SELINUX_PKG=${1#*=}
			shift
			;;
		--kernel-module)
			DO_MODULE=1
			shift
			;;
		--module-source)
			[ $# -ge 2 ] || die "--module-source 需要一个参数值"
			MODULE_SOURCE=$2
			shift 2
			;;
		--module-source=*)
			MODULE_SOURCE=${1#*=}
			shift
			;;
		--module-name)
			[ $# -ge 2 ] || die "--module-name 需要一个参数值"
			MODULE_NAME=$2
			shift 2
			;;
		--module-name=*)
			MODULE_NAME=${1#*=}
			shift
			;;
		-h|--help)
			usage
			exit 0
			;;
		--)
			shift
			if [ $# -gt 0 ]; then
				die "多余的参数：$1"
			fi
			break
			;;
		-*)
			die "未知选项：$1（见 --help）"
			;;
		*)
			die "多余的参数：$1（见 --help）"
			;;
	esac
done

if [ -z "$BINDIR" ]; then
	die "--bindir 不能为空"
fi
if [ -z "$CONFIG_DIR" ]; then
	die "--config-dir 不能为空"
fi
if [ -z "$BINARY_SOURCE" ]; then
	die "--binary 不能为空"
fi
if [ -z "$MODULE_NAME" ]; then
	die "--module-name 不能为空"
fi
case "$MODULE_NAME" in
	*[!A-Za-z0-9_-]*)
		die "--module-name 包含不安全的字符：$MODULE_NAME"
		;;
esac
if [ -n "$RUNC_OVERRIDE" ]; then
	validate_no_newline "$RUNC_OVERRIDE"
fi
case "$BINDIR" in
	/*) ;;
	*) BINDIR=$(abs_path "$BINDIR") ;;
esac
BINDIR=$(strip_trailing_slashes "$BINDIR")
validate_no_newline "$BINDIR"
case "$CONFIG_DIR" in
	/*) ;;
	*) CONFIG_DIR=$(abs_path "$CONFIG_DIR") ;;
esac
CONFIG_DIR=$(strip_trailing_slashes "$CONFIG_DIR")
validate_no_newline "$CONFIG_DIR"
case "$BINARY_SOURCE" in
	/*) ;;
	*) BINARY_SOURCE=$(abs_path "$BINARY_SOURCE") ;;
esac
validate_no_newline "$BINARY_SOURCE"
case "$SELINUX_PKG" in
	"") ;;
	/*) ;;
	*) SELINUX_PKG=$(abs_path "$SELINUX_PKG") ;;
esac
validate_no_newline "$SELINUX_PKG"
case "$MODULE_SOURCE" in
	"") die "--module-source 不能为空" ;;
	/*) ;;
	*) MODULE_SOURCE=$(abs_path "$MODULE_SOURCE") ;;
esac
validate_no_newline "$MODULE_SOURCE"

WRAPPER_PATH="$BINDIR/uinput-dra-runc"
validate_no_newline "$WRAPPER_PATH"

if [ "$(id -u)" -ne 0 ]; then
	die "必须以 root 身份运行"
fi

case "$ACTION" in
	install) do_install ;;
	uninstall) do_uninstall ;;
	*) die "未知操作：$ACTION" ;;
esac
