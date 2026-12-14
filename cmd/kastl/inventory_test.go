package main

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/kastl-dev/kastl/internal/inventory"
)

func TestHumanBytes(t *testing.T) {
	tests := []struct {
		input int64
		want  string
	}{
		{input: 0, want: "0 B"},
		{input: 1023, want: "1023 B"},
		{input: 1024, want: "1.0 KiB"},
		{input: 1536, want: "1.5 KiB"},
		{input: 50 << 30, want: "50.0 GiB"},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, humanBytes(tt.input))
	}
}

func TestFormatResources(t *testing.T) {
	assert.Equal(t, "-", formatResources(inventory.Resources{}))
	assert.Equal(t, "4 vCPU · 8.0 GiB", formatResources(inventory.Resources{CPUs: 4, MemoryBytes: 8 << 30}))
	assert.Equal(t, "4 vCPU · 8.0 GiB · GPU", formatResources(inventory.Resources{CPUs: 4, MemoryBytes: 8 << 30, GPUs: []string{"0000:02:00.0"}}))
	assert.Equal(t, "4 vCPU · 8.0 GiB · 2 GPUs", formatResources(inventory.Resources{CPUs: 4, MemoryBytes: 8 << 30, GPUs: []string{"0000:01:00.0", "0000:02:00.0"}}))
	assert.Equal(t, "4 vCPU · 8.0 GiB · GPU (auto)", formatResources(inventory.Resources{CPUs: 4, MemoryBytes: 8 << 30, GPUNeeded: true}))
}

func TestStatusColumn(t *testing.T) {
	tests := []struct {
		name string
		vm   inventory.VM
		want string
	}{
		{name: "running", vm: inventory.VM{PID: 42, Crashed: true}, want: "running"},
		{name: "stopped", vm: inventory.VM{}, want: "stopped"},
		{name: "daemon died", vm: inventory.VM{Crashed: true}, want: "stopped (daemon died)"},
		{name: "stray vmm", vm: inventory.VM{Crashed: true, StrayVMMPID: 7}, want: "stopped (stray cloud-hypervisor)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, statusColumn(tt.vm))
		})
	}
}
