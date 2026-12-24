#!/usr/bin/env python3
"""full 模式（可选内核模块）验证。

在已部署的 k3s 节点上以 root 运行，前提：
  - agent DaemonSet（uinput-dra-agent）的 handlerIsolation=auto
  - 宿主已安装 dkms、匹配内核的 kernel-devel 与编译器
  - 事先已手动安装并加载可选模块：
      sudo sh deploy/host/install.sh --kernel-module
  - 存在 /tmp/uinput-dra-testctl（bin/uinput-dra-testctl 的副本）
  - ResourceClaimTemplate default/uinput-input 与镜像 uinput-test:v1

检查项：
  1. DKMS 源码/包/模块已安装，模块已加载/就绪并完成绑定。
  2. Agent 报告 full 模式；baseline 风险已消除。
  3. Pod uinput/uhid 虚拟键盘/鼠标只附着 evdev（无 kbd/sysrq/mousedev/
     joydev/leds/legacy 节点）。
  4. 宿主创建的虚拟键盘/鼠标仍附着 kbd/sysrq/mousedev。
  5. 卸载模块后回到 baseline，BPF LSM 仍工作；在已有 Pod 设备存在时手动
     重新加载模块，会等待旧的 Pod 输入设备注销后才报告 full。
全部通过才返回 0。
"""
import json, os, socket, subprocess, sys, time, re, http.client

NS = "default"
PODS = ["g8-pod-a", "g8-pod-b", "g8-pod-c"]
FAILS, PASSES = [], []

def run(cmd, timeout=60):
    return subprocess.run(cmd, capture_output=True, text=True, timeout=timeout)

def kc(*args, timeout=60, input=None):
    return subprocess.run(["kubectl", *args], capture_output=True, text=True, timeout=timeout, input=input)

def ok(name, cond, detail=""):
    if cond:
        PASSES.append(name); print(f"通过 {name}：{detail}", flush=True)
    else:
        FAILS.append(name); print(f"失败 {name}：{detail}", flush=True)
    return cond

class UnixHTTPConnection(http.client.HTTPConnection):
    def __init__(self, path):
        super().__init__("localhost", timeout=3)
        self.path = path
    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.settimeout(3)
        self.sock.connect(self.path)

def agent_status():
    c = UnixHTTPConnection("/var/lib/uinput-dra/agent.sock")
    try:
        c.request("GET", "/v1/status")
        r = c.getresponse()
        return json.loads(r.read())
    finally:
        c.close()

def wait_status(pred, timeout=45):
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        try:
            last = agent_status()
            if pred(last):
                return last
        except Exception as e:
            last = {"_error": str(e)}
        time.sleep(1)
    return last

def pod_yaml(name, uid):
    return f"""apiVersion: v1
kind: Pod
metadata:
  name: {name}
  namespace: {NS}
spec:
  securityContext:
    runAsNonRoot: true
    runAsUser: {uid}
    runAsGroup: {uid}
  resourceClaims:
  - name: uinput
    resourceClaimTemplateName: uinput-input
  containers:
  - name: app
    image: docker.io/library/uinput-test:v1
    imagePullPolicy: Never
    args: ["sleep", "--ms", "3600000"]
    resources:
      claims:
      - name: uinput
"""

def wait_pod(name, timeout=90):
    deadline = time.time() + timeout
    while time.time() < deadline:
        r = kc("get", "pod", name, "-n", NS, "-o", "json")
        if r.returncode == 0:
            p = json.loads(r.stdout)
            if p.get("status", {}).get("phase") == "Running":
                if any(c.get("type") == "Ready" and c.get("status") == "True"
                       for c in p.get("status", {}).get("conditions", [])):
                    return True
            if p.get("status", {}).get("phase") == "Failed":
                return False
        time.sleep(1)
    return False

def dev_handlers(syspath):
    # syspath e.g. /sys/devices/virtual/input/input5
    key = os.path.basename(syspath)
    try:
        b = open("/proc/bus/input/devices").read()
    except Exception:
        return None
    for block in b.strip().split("\n\n"):
        if f"/{key}" in block and ("Sysfs=" in block):
            m = re.search(r"^H: Handlers=(.*)$", block, re.M)
            if m:
                return m.group(1).split()
    return None

def wait_handlers(syspath, timeout=10):
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        last = dev_handlers(syspath)
        if last is not None:
            return last
        time.sleep(0.2)
    return last

def start_dev(pod, name, kind, subcmd="create-uinput", hold_ms=15000):
    cmd = ["kubectl", "exec", pod, "-n", NS, "--", "/bin/uinput-dra-testctl",
           subcmd, "--name", name, "--kind", kind, "--hold-ms", str(hold_ms)]
    p = subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    line = p.stdout.readline()
    info = json.loads(line) if line.strip().startswith("{") else None
    return p, info

def start_host_dev(name, kind, hold_ms=30000):
    cmd = ["/tmp/uinput-dra-testctl", "create-uinput", "--name", name,
           "--kind", kind, "--hold-ms", str(hold_ms)]
    p = subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    line = p.stdout.readline()
    info = json.loads(line) if line.strip().startswith("{") else None
    return p, info

def read_param(name):
    try:
        return open(f"/sys/module/uinput_dra_handler/parameters/{name}").read().strip()
    except Exception:
        return ""

def stats():
    out = {}
    for kv in read_param("stats").split():
        if "=" in kv:
            k, v = kv.split("=", 1)
            try: out[k] = int(v)
            except Exception: pass
    return out

def resolve_attach_symbol():
    best = None
    try:
        f = open("/proc/kallsyms")
    except Exception:
        return None
    with f:
        for line in f:
            parts = line.split()
            if len(parts) < 3:
                continue
            addr_s, typ, name = parts[0], parts[1], parts[2]
            if typ not in ("t", "T") or ".cold" in name:
                continue
            if name == "input_attach_handler":
                prio = 0
            elif name.startswith("input_attach_handler."):
                prio = 1
            else:
                continue
            try:
                addr = int(addr_s, 16)
            except ValueError:
                continue
            if addr == 0:
                continue
            cand = (prio, name, addr)
            if best is None or cand[:2] < best[:2]:
                best = cand
    return best

def find_module_file(release, name="uinput_dra_handler"):
    dirs = [
        f"/lib/modules/{release}/updates/dkms",
        f"/lib/modules/{release}/extra",
        f"/lib/modules/{release}/extra/uinput-dra",
        f"/usr/lib/modules/{release}/updates/dkms",
        f"/usr/lib/modules/{release}/extra",
        f"/usr/lib/modules/{release}/extra/uinput-dra",
    ]
    for d in dirs:
        for ext in (".ko", ".ko.xz", ".ko.gz", ".ko.zst"):
            p = os.path.join(d, name + ext)
            if os.path.isfile(p):
                return p
    return ""

def load_module():
    sym = resolve_attach_symbol()
    if not sym:
        return False, "在 /proc/kallsyms 中找不到 input_attach_handler 符号"
    _, name, addr = sym
    release = run(["uname", "-r"]).stdout.strip()
    mod = find_module_file(release)
    if not mod:
        return False, f"在 /lib/modules/{release} 下找不到模块文件"
    insmod = next((p for p in ("/usr/sbin/insmod", "/usr/bin/insmod", "/sbin/insmod", "/bin/insmod")
                   if os.path.exists(p)), "insmod")
    r = run([insmod, mod, f"target_addr=0x{addr:x}", f"target_name={name}"])
    if r.returncode != 0:
        return False, (r.stderr.strip() or r.stdout.strip())
    return True, f"{mod} target={name} addr=0x{addr:x}"

def cleanup_pods():
    kc("delete", "pod", *PODS, "-n", NS, "--ignore-not-found=true", "--grace-period=2", "--timeout=30s")
    time.sleep(2)
    r = kc("get", "resourceclaims", "-n", NS, "-o", "json")
    if r.returncode == 0:
        try:
            for it in json.loads(r.stdout).get("items", []):
                nm = it.get("metadata", {}).get("name", "")
                if nm.startswith("g8-pod-"):
                    kc("delete", "resourceclaim", nm, "-n", NS, "--ignore-not-found=true", "--timeout=10s")
        except Exception:
            pass

def apply_pod(name, uid):
    r = kc("apply", "-f", "-", input=pod_yaml(name, uid))
    if r.returncode != 0:
        return False
    return wait_pod(name)

def main():
    if os.geteuid() != 0:
        print("请以 root 身份运行（sudo）", file=sys.stderr); sys.exit(2)
    if not os.path.exists("/tmp/uinput-dra-testctl"):
        print("缺少 /tmp/uinput-dra-testctl（请将 bin/uinput-dra-testctl 拷贝到宿主 /tmp）", file=sys.stderr)
        sys.exit(2)
    cleanup_pods()

    # 1. Module / DKMS state
    krel = run(["uname", "-r"]).stdout.strip()
    modparams = "/sys/module/uinput_dra_handler/parameters"
    ok("module-loaded-params", os.path.isdir(modparams), modparams)
    ok("module-version", read_param("version") == "0.1.0", read_param("version"))
    ok("module-ready", read_param("ready") == "Y", read_param("reason"))
    ok("module-reason", "hook 已安装" in read_param("reason"), read_param("reason"))
    ok("dkms-source", os.path.isfile("/usr/src/uinput_dra_handler-0.1.0/dkms.conf"), "/usr/src/uinput_dra_handler-0.1.0")
    st = run(["dkms", "status"]).stdout
    ok("dkms-installed", "uinput_dra_handler/0.1.0" in st and "installed" in st, st.strip().splitlines()[-1] if st.strip() else "")
    mods = []
    for root, _, files in os.walk(f"/lib/modules/{krel}"):
        for f in files:
            if f.startswith("uinput_dra_handler.ko"):
                mods.append(os.path.join(root, f))
    ok("module-file-installed", len(mods) > 0, mods[0] if mods else "未找到")

    st = wait_status(lambda s: s.get("handlerIsolation", {}).get("active") == "full", 15) or {}
    hi = st.get("handlerIsolation", {})
    ok("agent-ready-full", bool(st and st.get("ready") and st.get("mode") == "full" and hi.get("active") == "full"), f"ready={st and st.get('ready')} mode={st and st.get('mode')} iso={hi.get('active')}")
    ok("agent-module-status", hi.get("moduleLoaded") is True and hi.get("moduleReady") is True and hi.get("moduleVersion") == "0.1.0", str({k: hi.get(k) for k in ("moduleLoaded", "moduleReady", "moduleVersion")}))
    ok("agent-full-risk-cleared", not hi.get("risk"), str(hi.get("risk", ""))[:80])

    # 2. Pod uinput devices: handlers only evdev
    ok("apply-pod-a", apply_pod("g8-pod-a", 6201), "uid 6201")
    ok("apply-pod-b", apply_pod("g8-pod-b", 6202), "uid 6202")
    before_stats = stats()
    before_nodes = set(os.listdir("/dev/input"))

    pk, dk = start_dev("g8-pod-a", "g8-pod-kbd", "keyboard")
    pm, dm = start_dev("g8-pod-a", "g8-pod-mouse", "mouse")
    ok("pod-kbd-created", bool(dk and dk.get("ok")), str(dk))
    ok("pod-mouse-created", bool(dm and dm.get("ok")), str(dm))
    time.sleep(0.5)
    hk = wait_handlers(dk["syspath"]) if dk else None
    hm = wait_handlers(dm["syspath"]) if dm else None
    ok("pod-kbd-handlers-evdev-only", hk is not None and len(hk) == 1 and hk[0].startswith("event"), str(hk))
    ok("pod-mouse-handlers-evdev-only", hm is not None and len(hm) == 1 and hm[0].startswith("event"), str(hm))
    after_nodes = set(os.listdir("/dev/input"))
    new_legacy = sorted(n for n in (after_nodes - before_nodes) if n.startswith(("mouse", "js")))
    ok("pod-devices-no-legacy-nodes", not new_legacy, f"new={sorted(after_nodes - before_nodes)}")

    # 3. Pod uhid keyboard (async hid path) also evdev-only
    pu, du = start_dev("g8-pod-b", "g8-pod-uhid-kbd", "keyboard", subcmd="create-uhid")
    ok("pod-uhid-created", bool(du and du.get("ok")), str(du))
    if du:
        hu = wait_handlers(du["syspath"])
        ok("pod-uhid-handlers-evdev-only", hu is not None and len(hu) == 1 and hu[0].startswith("event"), str(hu))
    else:
        ok("pod-uhid-handlers-evdev-only", False, "未创建")
    pk.terminate(); pm.terminate(); pu.terminate()

    # 4. Host-created virtual devices keep all handlers
    hostk, hdk = start_host_dev("g8-host-kbd", "keyboard")
    hostm, hdm = start_host_dev("g8-host-mouse", "mouse")
    ok("host-kbd-created", bool(hdk and hdk.get("ok")), str(hdk))
    ok("host-mouse-created", bool(hdm and hdm.get("ok")), str(hdm))
    time.sleep(0.5)
    hhk = wait_handlers(hdk["syspath"]) if hdk else None
    hhm = wait_handlers(hdm["syspath"]) if hdm else None
    ok("host-kbd-keeps-kbd-sysrq", hhk is not None and "kbd" in hhk and "sysrq" in hhk and any(x.startswith("event") for x in hhk), str(hhk))
    ok("host-mouse-keeps-mousedev", hhm is not None and any(x.startswith("mouse") for x in hhm) and any(x.startswith("event") for x in hhm), str(hhm))
    hostk.terminate(); hostm.terminate()

    # 5. Module counters and no degraded ownership
    time.sleep(0.5)
    after_stats = stats()
    ok("module-pod-denied-counted", after_stats.get("pod_denied", 0) - before_stats.get("pod_denied", 0) >= 2, f"{before_stats.get('pod_denied')} -> {after_stats.get('pod_denied')}")
    ok("module-host-allowed-counted", after_stats.get("host_allowed", 0) - before_stats.get("host_allowed", 0) >= 2, f"{before_stats.get('host_allowed')} -> {after_stats.get('host_allowed')}")
    ok("module-no-unknown-missing", after_stats.get("unknown", 0) == 0 and after_stats.get("missing", 0) == 0 and after_stats.get("lookup_err", 0) == 0, str(after_stats))

    # 6. Unload -> baseline; hold a Pod device, reload the module manually ->
    #    full must wait until pre-existing Pod input devices unregister.
    ok("apply-pod-c", apply_pod("g8-pod-c", 6203), "uid 6203")
    pk2, dk2 = start_dev("g8-pod-c", "g8-pod-olddev", "keyboard", hold_ms=180000)
    ok("olddev-created", bool(dk2 and dk2.get("ok")), str(dk2))
    r = run(["rmmod", "uinput_dra_handler"])
    ok("module-unload", r.returncode == 0, r.stderr.strip())
    st = wait_status(lambda s: s.get("handlerIsolation", {}).get("active") == "baseline" and s.get("handlerIsolation", {}).get("moduleLoaded") is False, 15)
    hi = (st or {}).get("handlerIsolation", {})
    ok("unload-returns-baseline", bool(st and st.get("ready") and hi.get("active") == "baseline" and not hi.get("moduleLoaded")), f"ready={st and st.get('ready')} active={hi.get('active')}")
    if dk2:
        opened = kc("exec", "g8-pod-c", "-n", NS, "--", "/bin/uinput-dra-testctl", "open", "--path", dk2["node"], "--flags", "rw").stdout.strip()
        try:
            oj = json.loads(opened.splitlines()[-1])
        except Exception:
            oj = {"raw": opened}
        ok("lsm-still-works-baseline", oj.get("opened") is True, str(oj))

    # Reload the module manually with the resolved input_attach_handler symbol
    # while olddev is still alive; the agent binds the owner map automatically.
    loaded, detail = load_module()
    ok("module-reload", loaded, detail)
    deadline = time.time() + 60
    waiting_seen = None
    while time.time() < deadline:
        try:
            st = agent_status()
        except Exception:
            time.sleep(2); continue
        hi = st.get("handlerIsolation", {})
        if hi.get("active") == "full" and not waiting_seen:
            # If this happens before olddev gone, the readiness rule failed.
            break
        if hi.get("moduleReady") and hi.get("active") == "baseline" and hi.get("waitingForExistingPodDevices", 0) >= 1:
            waiting_seen = st
            break
        time.sleep(1)
    ok("runtime-upgrade-waits-for-old-pod-devices", waiting_seen is not None, str((waiting_seen or {}).get("handlerIsolation", {}).get("reason", ""))[:180])

    # Killing the old Pod unregisters its device -> full becomes active.
    if pk2:
        pk2.terminate()
    kc("delete", "pod", *PODS, "-n", NS, "--ignore-not-found=true", "--grace-period=2", "--timeout=30s")
    st = wait_status(lambda s: s.get("handlerIsolation", {}).get("active") == "full" and s.get("ready") is True, 30)
    hi = (st or {}).get("handlerIsolation", {})
    ok("full-after-old-devices-gone", bool(st and hi.get("active") == "full"), f"ready={st and st.get('ready')} active={hi.get('active')} reason={hi.get('reason')}")

    cleanup_pods()
    print(f"\n汇总：{len(PASSES)} 项通过，{len(FAILS)} 项失败")
    if FAILS:
        print("失败项：" + ", ".join(FAILS))
        return 1
    return 0

if __name__ == "__main__":
    sys.exit(main())
