//go:build embedvm

package embedded

import (
	_ "embed" // Required for go:embed.
)

// The packed assets are written by cmd/pack-assets (task build).

//go:embed packed/cloud-hypervisor.gz
var cloudHypervisorPacked []byte

//go:embed packed/vmlinux.gz
var kernelPacked []byte

//go:embed packed/kastl-agent.gz
var agentPacked []byte

//go:embed packed/git-lfs-transfer.gz
var lfsTransferPacked []byte

//go:embed packed/e2fsck.gz
var e2fsckPacked []byte

// assets returns the embedded assets.
func assets() map[string]asset {
	return map[string]asset{
		CloudHypervisor: {packed: cloudHypervisorPacked, mode: 0o755},
		Kernel:          {packed: kernelPacked, mode: 0o644},
		Agent:           {packed: agentPacked, mode: 0o755},
		LFSTransfer:     {packed: lfsTransferPacked, mode: 0o755},
		E2fsck:          {packed: e2fsckPacked, mode: 0o755},
	}
}

//go:embed packed/gpu-bundle.json
var gpuBundleData []byte

// gpuBundleJSON returns the description of the GPU bundle written by cmd/gpu-bundle.
func gpuBundleJSON() []byte {
	return gpuBundleData
}
