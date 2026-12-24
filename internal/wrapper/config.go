package wrapper

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// RealRuncConfig is the schema of /etc/uinput-dra/runc.json.
type RealRuncConfig struct {
	RealRunc string `json:"realRunc"`
}

// resolveRealRunc locates the real runc binary.
//
// Order:
//  1. realRunc from the config file (if the file exists; any read/parse error
//     or invalid path is fatal rather than silently falling back).
//  2. If the config file does not exist, each candidate path in order.
//  3. "runc" from PATH (resolved via lookPath), excluding the wrapper itself.
func resolveRealRunc(opts resolveOptions) (string, error) {
	self := opts.selfPath
	if self != "" {
		if abs, err := filepath.Abs(self); err == nil {
			self = abs
		}
		if resolved, err := filepath.EvalSymlinks(self); err == nil {
			self = resolved
		}
	}
	lookPath := opts.lookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}

	data, err := os.ReadFile(opts.configPath)
	switch {
	case err == nil:
		var cfg RealRuncConfig
		if err := json.Unmarshal(data, &cfg); err != nil {
			return "", fmt.Errorf("无效的 real runc 配置 %s：%w", opts.configPath, err)
		}
		if cfg.RealRunc == "" {
			return "", fmt.Errorf("无效的 real runc 配置 %s：realRunc 为空", opts.configPath)
		}
		if !filepath.IsAbs(cfg.RealRunc) {
			return "", fmt.Errorf("无效的 real runc 配置 %s：realRunc %q 必须是绝对路径", opts.configPath, cfg.RealRunc)
		}
		if err := checkRealRunc(cfg.RealRunc, self); err != nil {
			return "", fmt.Errorf("已配置的 realRunc %q：%w", cfg.RealRunc, err)
		}
		return cfg.RealRunc, nil
	case errors.Is(err, fs.ErrNotExist):
		// No config: fall back to well-known locations.
	default:
		return "", fmt.Errorf("无法读取 real runc 配置 %s：%w", opts.configPath, err)
	}

	var tried []string
	for _, candidate := range opts.candidates {
		if err := checkRealRunc(candidate, self); err == nil {
			return candidate, nil
		} else {
			tried = append(tried, fmt.Sprintf("%s (%v)", candidate, err))
		}
	}
	if p, err := lookPath("runc"); err == nil && p != "" {
		if err := checkRealRunc(p, self); err == nil {
			return p, nil
		} else {
			tried = append(tried, fmt.Sprintf("PATH 中的 runc %s（%v）", p, err))
		}
	} else if err != nil && !errors.Is(err, exec.ErrNotFound) {
		tried = append(tried, fmt.Sprintf("PATH 中的 runc（%v）", err))
	} else {
		tried = append(tried, "PATH 中的 runc（未找到）")
	}
	return "", fmt.Errorf("找不到可用的真实 runc（配置 %s 不存在）；已尝试：%s", opts.configPath, strings.Join(tried, "; "))
}

// checkRealRunc validates that path is an executable regular file and is not
// the wrapper binary itself.
func checkRealRunc(path, self string) error {
	if path == "" {
		return errors.New("路径为空")
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("路径 %q 不是绝对路径", path)
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%q 不是普通文件", path)
	}
	if info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%q 不可执行", path)
	}
	if self != "" && sameFile(path, info, self) {
		return fmt.Errorf("%q 就是包装器自身", path)
	}
	return nil
}

// sameFile reports whether path refers to the same file as otherInfo, using
// device/inode where available and falling back to cleaned paths.
func sameFile(path string, info os.FileInfo, other string) bool {
	if otherInfo, err := os.Stat(other); err == nil {
		return os.SameFile(info, otherInfo)
	}
	p1, err1 := filepath.EvalSymlinks(path)
	p2, err2 := filepath.EvalSymlinks(other)
	if err1 == nil && err2 == nil {
		return p1 == p2
	}
	return filepath.Clean(path) == filepath.Clean(other)
}

// atomicWriteFile replaces path with data by writing a temporary file in the
// same directory, preserving the original permission bits (and ownership on a
// best-effort basis, e.g. when running as root), fsyncing, and renaming.
// The destination is either the complete old file or the complete new file.
func atomicWriteFile(path string, data []byte) error {
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	base := filepath.Base(path)

	tmp, err := os.CreateTemp(dir, "."+base+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	closed := false
	renamed := false
	defer func() {
		if renamed {
			return
		}
		if !closed {
			_ = tmp.Close()
		}
		_ = os.Remove(tmpName)
	}()

	if err := tmp.Chmod(st.Mode().Perm()); err != nil {
		return err
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok {
		// Best-effort: preserve owner/group when permitted. Ignore failure
		// (e.g. unprivileged tests owning the file already).
		_ = tmp.Chown(int(sys.Uid), int(sys.Gid))
	}
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	closed = true
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	renamed = true

	// Best-effort directory fsync for durability of the rename.
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
