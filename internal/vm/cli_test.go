package vm

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestArgsAcceptedByCloudHypervisor runs the real binary with the generated arguments.
// Without /dev/kvm it must fail at hypervisor creation, i.e. after the configuration
// was parsed and validated. Opt-in: KASTL_CLOUD_HYPERVISOR=<path to cloud-hypervisor>.
func TestArgsAcceptedByCloudHypervisor(t *testing.T) {
	binary := os.Getenv(BinaryEnv)
	if binary == "" {
		t.Skip("set " + BinaryEnv + "=<cloud-hypervisor binary> to run")
	}

	dir := t.TempDir()
	for _, name := range []string{"root.img", "data.img", "seed.img", "vmlinux"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0o600))
	}

	spec := Spec{
		Kernel: filepath.Join(dir, "vmlinux"), CPUs: 2, MemoryBytes: 1 << 30,
		RootDisk: filepath.Join(dir, "root.img"), DataDisk: filepath.Join(dir, "data.img"), SeedDisk: filepath.Join(dir, "seed.img"),
		APISocket: filepath.Join(dir, "ch.sock"), VsockSocket: filepath.Join(dir, "vsock.sock"),
		ConsoleSocket: filepath.Join(dir, "console.sock"), PasstSocket: filepath.Join(dir, "passt.sock"),
		FS: []FS{{Tag: "kastl-mount0", Socket: filepath.Join(dir, "fs0.sock")}},
	}

	for _, gpus := range [][]string{nil, {"0000:01:00.0"}} {
		spec.GPUs = gpus
		spec.GPUBundle = ""
		if len(gpus) > 0 {
			spec.GPUBundle = filepath.Join(dir, "gpu.img")
			require.NoError(t, os.WriteFile(spec.GPUBundle, nil, 0o600))
		}
		require.NoError(t, spec.Validate())
		out, _ := exec.Command(binary, spec.Args()...).CombinedOutput() // Fails by design without a VM environment.
		output := string(out)
		t.Logf("cloud-hypervisor output (GPUs %v):\n%s", gpus, output)
		assert.NotContains(t, output, "Error parsing config", "arguments must be accepted")
		assert.NotContains(t, strings.ToLower(output), "unexpected argument")
	}
}
