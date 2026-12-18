package vm

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSpecArgs(t *testing.T) {
	base := Spec{
		Kernel: "/k", CPUs: 4, MemoryBytes: 8 << 30,
		RootDisk: "/r.img", DataDisk: "/d.img", SeedDisk: "/s.img",
		APISocket: "/ch.sock", VsockSocket: "/v.sock", ConsoleSocket: "/c.sock",
	}

	tests := []struct {
		name     string
		passt    string
		fs       []FS
		nested   bool
		contains []string
		excludes []string
	}{
		{
			name: "without network",
			contains: []string{
				"--cpus boot=4",
				"--memory size=8192M,shared=on",
				"--disk path=/r.img,serial=kastl-root,image_type=raw,sparse=on path=/d.img,serial=kastl-data,image_type=raw,sparse=on path=/s.img,readonly=on,serial=kastl-seed,image_type=raw,sparse=off",
				"--guest-shutdown-action exit-vmm",
				"--guest-reset-action exit-vmm",
				"--vsock cid=3,socket=/v.sock",
				"--serial socket=/c.sock",
				"panic=-1 init=/usr/local/sbin/kastl-agent",
				"--balloon size=0,free_page_reporting=on",
				"root=/dev/vda ro rootfstype=ext4",
			},
			excludes: []string{"--net", "--fs", "nested"},
		},
		{
			name:     "with nested virtualization",
			nested:   true,
			contains: []string{"--cpus boot=4,nested=on"},
		},
		{
			name:     "with virtiofs",
			fs:       []FS{{Tag: "t0", Socket: "/f0.sock"}, {Tag: "t1", Socket: "/f1.sock"}},
			contains: []string{"--fs tag=t0,socket=/f0.sock tag=t1,socket=/f1.sock"},
		},
		{
			name:     "with passt",
			passt:    "/p.sock",
			contains: []string{"--net vhost_user=true,socket=/p.sock"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := base
			spec.PasstSocket = tt.passt
			spec.FS = tt.fs
			spec.Nested = tt.nested
			joined := strings.Join(spec.Args(), " ")
			for _, c := range tt.contains {
				assert.Contains(t, joined, c)
			}
			for _, e := range tt.excludes {
				assert.NotContains(t, joined, e)
			}
		})
	}
}

func TestSpecValidate(t *testing.T) {
	base := Spec{
		Kernel: "/k", RootDisk: "/r.img", DataDisk: "/d.img", SeedDisk: "/s.img",
		APISocket: "/ch.sock", VsockSocket: "/v.sock", ConsoleSocket: "/c.sock",
	}

	tests := []struct {
		name    string
		modify  func(s *Spec)
		wantErr bool
	}{
		{name: "valid", modify: func(*Spec) {}},
		{name: "comma in root disk", modify: func(s *Spec) { s.RootDisk = "/a,b/r.img" }, wantErr: true},
		{name: "comma in passt socket", modify: func(s *Spec) { s.PasstSocket = "/p,x.sock" }, wantErr: true},
		{
			name:    "comma in virtiofs socket",
			modify:  func(s *Spec) { s.FS = []FS{{Tag: "t0", Socket: "/f,0.sock"}} },
			wantErr: true,
		},
		{name: "spaces are fine", modify: func(s *Spec) { s.DataDisk = "/my dir/d.img" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := base
			tt.modify(&spec)
			err := spec.Validate()
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestParseState(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		want    string
		wantErr bool
	}{
		{name: "running", body: `{"config":{"cpus":{"state":"nested"}},"state":"Running"}`, want: "Running"},
		{name: "whitespace", body: "{\n  \"state\" : \"Shutdown\"\n}", want: "Shutdown"},
		{name: "missing", body: `{"config":{}}`, wantErr: true},
		{name: "malformed", body: `{"state":`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseState(tt.body)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestCmdline(t *testing.T) {
	locked := Cmdline(false)
	assert.Contains(t, locked, "sysctl.kernel.modules_disabled=1")
	assert.Contains(t, locked, "init=/usr/local/sbin/kastl-agent")

	withBundle := Cmdline(true)
	assert.NotContains(t, withBundle, "modules_disabled")
	assert.Contains(t, withBundle, "init=/usr/local/sbin/kastl-agent")
}

func TestSpecArgsGPU(t *testing.T) {
	base := Spec{
		Kernel: "/k", CPUs: 4, MemoryBytes: 8 << 30,
		RootDisk: "/r.img", DataDisk: "/d.img", SeedDisk: "/s.img",
		APISocket: "/ch.sock", VsockSocket: "/v.sock", ConsoleSocket: "/c.sock",
	}
	const bundleDisk = "path=/gpu/kastl-gpu-620.73.04-0123456789ab.img,readonly=on,serial=kastl-gpu,image_type=raw,sparse=off"

	tests := []struct {
		name     string
		gpus     []string
		bundle   string
		contains []string
		excludes []string
	}{
		{
			name:     "without GPU",
			contains: []string{"--balloon size=0,free_page_reporting=on", "sysctl.kernel.modules_disabled=1"},
			excludes: []string{"--platform", "--device", "serial=kastl-gpu", "iommufd"},
		},
		{
			name:   "with GPUs",
			gpus:   []string{"0000:01:00.0", "0000:02:00.0"},
			bundle: "/gpu/kastl-gpu-620.73.04-0123456789ab.img",
			contains: []string{
				"--platform iommufd=on,vfio_p2p_dma=off",
				"--device path=/sys/bus/pci/devices/0000:01:00.0/ path=/sys/bus/pci/devices/0000:02:00.0/",
				"path=/s.img,readonly=on,serial=kastl-seed,image_type=raw,sparse=off " + bundleDisk,
			},
			excludes: []string{"--balloon", "free_page_reporting", "modules_disabled"},
		},
		{
			name:     "bundle without GPU",
			bundle:   "/gpu/kastl-gpu-620.73.04-0123456789ab.img",
			contains: []string{bundleDisk, "--balloon size=0,free_page_reporting=on"},
			excludes: []string{"--platform", "--device", "modules_disabled"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := base
			spec.GPUs = tt.gpus
			spec.GPUBundle = tt.bundle
			args := spec.Args()
			joined := strings.Join(args, " ")
			for _, c := range tt.contains {
				assert.Contains(t, joined, c)
			}
			for _, e := range tt.excludes {
				assert.NotContains(t, joined, e)
			}
		})
	}
}

func TestSpecValidateGPU(t *testing.T) {
	base := Spec{
		Kernel: "/k", RootDisk: "/r.img", DataDisk: "/d.img", SeedDisk: "/s.img",
		APISocket: "/ch.sock", VsockSocket: "/v.sock", ConsoleSocket: "/c.sock",
	}

	tests := []struct {
		name    string
		gpus    []string
		bundle  string
		wantErr string
	}{
		{name: "GPU with bundle", gpus: []string{"0000:01:00.0"}, bundle: "/gpu/b.img"},
		{name: "bundle only", bundle: "/gpu/b.img"},
		{name: "GPU without bundle", gpus: []string{"0000:01:00.0"}, wantErr: "GPUs need the GPU bundle"},
		{name: "short address", gpus: []string{"01:00.0"}, bundle: "/gpu/b.img", wantErr: "not a normalized PCI address"},
		{name: "upper case address", gpus: []string{"0000:0A:00.0"}, bundle: "/gpu/b.img", wantErr: "not a normalized PCI address"},
		{name: "option injection", gpus: []string{"0000:01:00.0/,iommu=on"}, bundle: "/gpu/b.img", wantErr: "not a normalized PCI address"},
		{name: "path traversal", gpus: []string{"../../../kastl/x"}, bundle: "/gpu/b.img", wantErr: "not a normalized PCI address"},
		{name: "comma in bundle path", bundle: "/gpu/a,b.img", wantErr: "commas"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := base
			spec.GPUs = tt.gpus
			spec.GPUBundle = tt.bundle
			err := spec.Validate()
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			assert.NoError(t, err)
		})
	}
}
