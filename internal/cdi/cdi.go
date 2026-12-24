// Package cdi generates and manages the static node-level CDI spec which
// injects the input device capability (uinput, uhid, /dev/input, /run/udev and
// the host input group) into containers which were allocated a claim by the
// uinput DRA driver.
package cdi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	specs "tags.cncf.io/container-device-interface/specs-go"
)

const (
	// DriverName is the DRA driver name.
	DriverName = "uinput-dra"
	// Kind is the CDI kind (<vendor>/<class>) for the input device.
	Kind = "uinput-dra/input"
	// DeviceName is the CDI device name inside the static spec.
	DeviceName = "input"
	// DeviceID is the fully qualified CDI device ID returned by Prepare.
	DeviceID = Kind + "=" + DeviceName
	// SpecFileName is the name of the CDI spec file in the CDI directory.
	SpecFileName = "uinput-dra-input.json"
	// CDIVersion is the CDI spec version emitted in the spec.
	CDIVersion = "1.1.0"

	// HostInputPath is the host directory bind mounted into containers so
	// dynamic eventN nodes become visible without restarting pods.
	HostInputPath = "/dev/input"
	// HostUdevPath is the host udev database directory mounted read-only.
	HostUdevPath = "/run/udev"

	// Device node numbers for the requested kernel devices.
	UinputMajor = 10
	UinputMinor = 223
	UhidMajor   = 10
	UhidMinor   = 239
)

// BuildSpec constructs the static CDI spec. All fields are deterministic for a
// given host input GID so the file can be compared byte-for-byte to avoid
// needless rewrites.
func BuildSpec(inputGID uint32) *specs.Spec {
	return &specs.Spec{
		Version: CDIVersion,
		Kind:    Kind,
		Devices: []specs.Device{
			{
				Name: DeviceName,
				ContainerEdits: specs.ContainerEdits{
					Env: []string{"UINPUT_DRA_INPUT=1"},
					DeviceNodes: []*specs.DeviceNode{
						deviceNode("/dev/uinput", UinputMajor, UinputMinor, inputGID),
						deviceNode("/dev/uhid", UhidMajor, UhidMinor, inputGID),
					},
					Mounts: []*specs.Mount{
						{
							HostPath:      HostInputPath,
							ContainerPath: HostInputPath,
							Options:       []string{"rbind", "rw"},
						},
						{
							HostPath:      HostUdevPath,
							ContainerPath: HostUdevPath,
							Options:       []string{"rbind", "ro"},
						},
					},
					AdditionalGIDs: []uint32{inputGID},
				},
			},
		},
	}
}

func deviceNode(containerPath string, major, minor int64, inputGID uint32) *specs.DeviceNode {
	mode := os.FileMode(0o660)
	uid := uint32(0)
	gid := inputGID
	return &specs.DeviceNode{
		Path:        containerPath,
		Type:        "c",
		Major:       major,
		Minor:       minor,
		FileMode:    &mode,
		Permissions: "rwm",
		UID:         &uid,
		GID:         &gid,
	}
}

// Marshal returns the canonical JSON encoding of the static spec.
func Marshal(inputGID uint32) ([]byte, error) {
	data, err := json.MarshalIndent(BuildSpec(inputGID), "", "  ")
	if err != nil {
		return nil, fmt.Errorf("序列化 CDI spec 失败：%w", err)
	}
	return append(data, '\n'), nil
}

// SpecPath returns the path of the CDI spec file inside dir.
func SpecPath(dir string) string {
	return filepath.Join(dir, SpecFileName)
}

// Write atomically writes the CDI spec for inputGID into dir.
func Write(dir string, inputGID uint32) error {
	data, err := Marshal(inputGID)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(SpecPath(dir), data, 0o644); err != nil {
		return fmt.Errorf("写入 CDI spec 失败：%w", err)
	}
	return nil
}

// Ensure makes sure the CDI spec in dir exists and matches the spec for
// inputGID. It only rewrites the file when the content differs. changed reports
// whether the file was written.
func Ensure(dir string, inputGID uint32) (changed bool, err error) {
	desired, err := Marshal(inputGID)
	if err != nil {
		return false, err
	}
	path := SpecPath(dir)
	existing, err := os.ReadFile(path)
	if err == nil && bytes.Equal(existing, desired) {
		return false, nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("读取 CDI spec %s 失败：%w", path, err)
	}
	if err := writeFileAtomic(path, desired, 0o644); err != nil {
		return false, fmt.Errorf("写入 CDI spec %s 失败：%w", path, err)
	}
	return true, nil
}

// Remove removes the CDI spec from dir. A missing file is not an error.
func Remove(dir string) error {
	err := os.Remove(SpecPath(dir))
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return fmt.Errorf("删除 CDI spec %s 失败：%w", SpecPath(dir), err)
}

// CheckWritable verifies that dir exists (creating it if necessary) and that a
// temporary file can be created inside it. The probe file is removed again.
func CheckWritable(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("创建 CDI 目录 %s 失败：%w", dir, err)
	}
	f, err := os.CreateTemp(dir, ".uinput-dra-write-check-*")
	if err != nil {
		return fmt.Errorf("CDI 目录 %s 不可写：%w", dir, err)
	}
	name := f.Name()
	closeErr := f.Close()
	removeErr := os.Remove(name)
	if closeErr != nil {
		return fmt.Errorf("关闭 CDI 目录 %s 中的写入探测文件失败：%w", dir, closeErr)
	}
	if removeErr != nil {
		return fmt.Errorf("删除 CDI 目录 %s 中的写入探测文件失败：%w", dir, removeErr)
	}
	return nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	if err := syncDir(dir); err != nil {
		return err
	}
	return nil
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
