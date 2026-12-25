//go:build e2e

package tests

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/kastl-dev/kastl/internal/gpu"
)

// TestVMGPUBundle boots a VM with the GPU bundle of the build but without a GPU (none exists in
// the test environment): the agent mounts the bundle and the kernel accepts the signature of the
// NVIDIA modules, which then fail only for lack of a GPU. Module loading is locked afterwards.
func TestVMGPUBundle(t *testing.T) {
	t.Parallel()
	p := newProject(t, "e2e-gpu", minimalContainerfile, `
vm:
  cpus: 1
  memory: 1G
  rootDisk: 4G
  dataDisk: 2G
network:
  internet: false
`)
	p.Env = []string{gpu.BundleWithoutGPUEnv + "=1"}

	out := p.Start()

	// The bundle is the squashfs mounted read-only where CUDA images expect the driver.
	mounts := p.Exec("grep ' /usr/local/nvidia ' /proc/mounts")
	assert.Contains(t, mounts, " squashfs ro,")
	assert.Regexp(t, `^libcuda\.so\.[0-9.]+$`, p.Exec("readlink /usr/local/nvidia/lib64/libcuda.so.1"))
	assert.Equal(t, "/usr/local/nvidia/firmware", p.Exec("cat /sys/module/firmware_class/parameters/path"))
	assert.Regexp(t, `^libGLX_nvidia\.so\.[0-9.]+$`, p.Exec("readlink /usr/local/nvidia/lib64/libGLX_nvidia.so.0"))
	assert.Equal(t, "nvidia-modeset.ko", p.Exec("ls /usr/local/nvidia/modules | grep modeset"))

	// The bundle's Vulkan and EGL loader files name the driver by its absolute path in it. They
	// are linked into /etc only when the driver loaded (unit tests): without a GPU the loaders
	// go straight to Mesa.
	assert.Contains(t, p.Exec("cat /usr/local/nvidia/share/vulkan/icd.d/nvidia_icd.json"), `"/usr/local/nvidia/lib64/libGLX_nvidia.so.0"`)
	assert.Contains(t, p.Exec("cat /usr/local/nvidia/share/glvnd/egl_vendor.d/10_nvidia.json"), `"/usr/local/nvidia/lib64/libEGL_nvidia.so.0"`)
	assert.Equal(t, "none", p.Exec("ls /etc/vulkan/icd.d/kastl-nvidia.json /etc/glvnd/egl_vendor.d/10_kastl-nvidia.json 2>/dev/null || echo none"))
	assert.Equal(t, "/usr/local/nvidia/bin/nvidia-smi", p.Exec("readlink /usr/local/bin/nvidia-smi"))

	// The signature was accepted: loading fails because there is no GPU, not with
	// EKEYREJECTED/ENOKEY (another kernel's key) or EPERM (locked too early).
	assert.Contains(t, out, "warning: GPU: load module nvidia.ko: no such device (the driver took no NVIDIA GPU")
	assert.NotContains(t, out, "signature does not match the kernel")
	assert.NotContains(t, out, "module loading is locked")
	// The libraries are set up anyway; the Alpine test image has musl, so the agent says why
	// they cannot work there.
	assert.Contains(t, out, "need a glibc image")
	kernelLog := p.Exec("dmesg")
	assert.Contains(t, kernelLog, "NVRM: No NVIDIA GPU found.")
	assert.NotContains(t, kernelLog, "module verification failed")

	// Locked by the agent after the GPU setup: not even root loads a module now.
	assert.Equal(t, "1", p.Exec("cat /proc/sys/kernel/modules_disabled"))
	assert.NotContains(t, p.Exec("cat /proc/cmdline"), "modules_disabled")
}
