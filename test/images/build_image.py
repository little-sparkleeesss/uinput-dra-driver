#!/usr/bin/env python3
"""从 rootfs 目录构建最小 docker-archive OCI/docker 镜像。

用法：build_image.py --rootfs DIR --tag NAME:TAG --out FILE.tar
                      [--entrypoint /path] [--cmd JSON] [--env K=V ...]
生成可被 `ctr images import` 导入的单层 scratch 镜像。
"""
import argparse, hashlib, io, json, os, sys, tarfile, tempfile

def main():
    ap = argparse.ArgumentParser(description="从 rootfs 目录构建最小 docker-archive 镜像")
    ap.add_argument("--rootfs", required=True, help="rootfs 目录")
    ap.add_argument("--tag", required=True, help="镜像名:标签")
    ap.add_argument("--out", required=True, help="输出的 tar 文件")
    ap.add_argument("--entrypoint", default=None, help="入口程序路径")
    ap.add_argument("--cmd", default=None, help="JSON 列表或字符串")
    ap.add_argument("--env", action="append", default=[], help="追加环境变量 K=V（可重复）")
    args = ap.parse_args()

    rootfs = os.path.abspath(args.rootfs)
    # Build deterministic layer tar in memory
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w", format=tarfile.PAX_FORMAT) as tf:
        for dirpath, dirnames, filenames in os.walk(rootfs):
            dirnames.sort(); filenames.sort()
            rel_dir = os.path.relpath(dirpath, rootfs)
            if rel_dir != ".":
                ti = tf.gettarinfo(dirpath, arcname=rel_dir)
                ti.uid = ti.gid = 0; ti.uname = ti.gname = ""
                tf.addfile(ti)
            for name in filenames:
                full = os.path.join(dirpath, name)
                rel = os.path.relpath(full, rootfs)
                if os.path.islink(full):
                    ti = tf.gettarinfo(full, arcname=rel)
                else:
                    ti = tf.gettarinfo(full, arcname=rel)
                ti.uid = ti.gid = 0; ti.uname = ti.gname = ""
                if ti.isfile():
                    with open(full, "rb") as f:
                        tf.addfile(ti, f)
                else:
                    tf.addfile(ti)
    layer = buf.getvalue()
    layer_digest = hashlib.sha256(layer).hexdigest()

    cmd = ["sleep", "--ms", "3600000"]
    if args.cmd:
        c = args.cmd
        cmd = json.loads(c) if c.startswith("[") else c.split()
    config = {
        "architecture": "amd64",
        "os": "linux",
        "created": "1970-01-01T00:00:00Z",
        "config": {
            "Env": args.env + ["PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"],
            "Cmd": cmd,
        },
        "rootfs": {"type": "layers", "diff_ids": ["sha256:" + layer_digest]},
        "history": [{"created": "1970-01-01T00:00:00Z", "created_by": "uinput-dra test image"}],
    }
    if args.entrypoint:
        config["config"]["Entrypoint"] = [args.entrypoint]
    cfg_bytes = json.dumps(config, separators=(",", ":")).encode()
    cfg_name = hashlib.sha256(cfg_bytes).hexdigest() + ".json"
    layer_dir = layer_digest
    manifest = [{
        "Config": cfg_name,
        "RepoTags": [args.tag],
        "Layers": [layer_dir + "/layer.tar"],
    }]

    out_dir = os.path.dirname(os.path.abspath(args.out))
    if out_dir:
        os.makedirs(out_dir, exist_ok=True)
    tmp = args.out + ".tmp"
    with tarfile.open(tmp, "w") as tf:
        def add_bytes(name, data):
            ti = tarfile.TarInfo(name)
            ti.size = len(data); ti.mode = 0o644; ti.mtime = 0
            tf.addfile(ti, io.BytesIO(data))
        add_bytes(cfg_name, cfg_bytes)
        add_bytes("manifest.json", json.dumps(manifest).encode())
        add_bytes(layer_dir + "/layer.tar", layer)
        add_bytes(layer_dir + "/VERSION", b"1.0")
    os.replace(tmp, args.out)
    print(f"已写入 {args.out} tag={args.tag} layer_sha256={layer_digest} config={cfg_name}")

if __name__ == "__main__":
    main()
