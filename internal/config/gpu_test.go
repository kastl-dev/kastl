package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParsePCIAddress(t *testing.T) {
	tests := []struct {
		input   string
		want    string
		wantErr bool
	}{
		{input: "01:00.0", want: "0000:01:00.0"},
		{input: "0000:01:00.0", want: "0000:01:00.0"},
		{input: "0001:C1:1F.7", want: "0001:c1:1f.7"},
		{input: " 0a:00.1\n", want: "0000:0a:00.1"},
		{input: "", wantErr: true},
		{input: "1:00.0", wantErr: true},
		{input: "01:00.8", wantErr: true},
		{input: "0000:01:20.0", wantErr: true},
		{input: "000:01:00.0", wantErr: true},
		{input: "0000:01:00", wantErr: true},
		{input: "0000:01:00.0/", wantErr: true},
		{input: "../x", wantErr: true},
		{input: "0000:01:00.0,x=y", wantErr: true},
		{input: "g0:00.0", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got, err := ParsePCIAddress(tt.input)
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "invalid PCI address")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestParseOverrideGPUs(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    []string
		wantErr string
	}{
		{name: "none", input: "vm:\n  cpus: 2\n"},
		{name: "normalized", input: "vm:\n  gpus: [\"01:00.0\", \"0000:02:00.0\", \"0000:C1:00.0\"]\n", want: []string{"0000:01:00.0", "0000:02:00.0", "0000:c1:00.0"}},
		{name: "duplicate after normalization", input: "vm:\n  gpus: [\"01:00.0\", \"0000:01:00.0\"]\n", wantErr: "vm.gpus[1]: 0000:01:00.0 listed twice"},
		{name: "invalid", input: "vm:\n  gpus: [\"01:00.0\", \"../../x\"]\n", wantErr: `vm.gpus[1]: invalid PCI address "../../x"`},
		{name: "not a list", input: "vm:\n  gpus: \"01:00.0\"\n", wantErr: "into []string"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseOverride([]byte(tt.input))
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got.VM.GPUs)
		})
	}
}

func TestOverrideApplyGPUs(t *testing.T) {
	repo, err := Parse([]byte("name: proj\nvm:\n  gpu: true\n"))
	require.NoError(t, err)
	override, err := ParseOverride([]byte("vm:\n  gpus: [\"01:00.0\", \"02:00.0\"]\n"))
	require.NoError(t, err)

	got, err := override.Apply(repo)
	require.NoError(t, err)
	assert.Equal(t, []string{"0000:01:00.0", "0000:02:00.0"}, got.VM.GPUs)
	assert.True(t, got.VM.GPU)
	assert.Empty(t, repo.VM.GPUs, "the repository config is never modified")

	// The result does not share the override's slice.
	got.VM.GPUs[0] = "changed"
	assert.Equal(t, "0000:01:00.0", override.VM.GPUs[0])

	assert.Equal(t, []string{"gpus 0000:01:00.0, 0000:02:00.0"}, override.Summary())

	without, err := (&Override{}).Apply(repo)
	require.NoError(t, err)
	assert.Empty(t, without.VM.GPUs)
}

func TestParseGPU(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		want    bool
		wantErr string
	}{
		{name: "default off", yaml: "name: p\n", want: false},
		{name: "enabled", yaml: "name: p\nvm:\n  gpu: true\n", want: true},
		{name: "not a bool", yaml: "name: p\nvm:\n  gpu: \"01:00.0\"\n", wantErr: "into bool"},
		{name: "repo config cannot assign devices", yaml: "name: p\nvm:\n  gpus: [\"01:00.0\"]\n", wantErr: "field gpus not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Parse([]byte(tt.yaml))
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, cfg.VM.GPU)
			assert.Empty(t, cfg.VM.GPUs)
		})
	}
}
