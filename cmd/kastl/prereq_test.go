package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/config"
)

func TestCheckRequirements(t *testing.T) {
	ok := requirement{name: "ok", check: func() error { return nil }}
	bad1 := requirement{name: "passt", check: func() error { return errors.New("not found") }, hint: "install passt"}
	bad2 := requirement{name: "/dev/kvm", check: func() error { return errors.New("permission denied") }, hint: "kvm group"}

	require.NoError(t, checkRequirements([]requirement{ok}))

	err := checkRequirements([]requirement{ok, bad1, bad2})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "passt: not found (install passt)")
	assert.Contains(t, err.Error(), "/dev/kvm: permission denied (kvm group)", "all missing prerequisites are reported at once")
}

func TestStartRequirementsDependOnConfig(t *testing.T) {
	names := func(reqs []requirement) []string {
		out := make([]string, 0, len(reqs))
		for _, r := range reqs {
			out = append(out, r.name)
		}
		return out
	}

	offline := false
	minimal := &workspace{Cfg: &config.Config{Network: config.Network{Internet: &offline}}}
	got := names(minimal.startRequirements())
	assert.Contains(t, got, "podman")
	assert.Contains(t, got, "/dev/kvm")
	assert.NotContains(t, got, "passt")
	assert.NotContains(t, got, "virtiofsd")

	full := &workspace{Cfg: &config.Config{Mounts: []config.Mount{{Source: "a", Target: "/a"}}}}
	got = names(full.startRequirements())
	assert.Contains(t, got, "passt")
	assert.Contains(t, got, "virtiofsd")
	assert.Contains(t, got, "unshare")
}

func TestCheckNestedKVM(t *testing.T) {
	tests := []struct {
		name    string
		modules map[string]string // module → content of parameters/nested
		wantErr string
	}{
		{name: "amd enabled", modules: map[string]string{"kvm_amd": "1\n"}},
		{name: "intel enabled", modules: map[string]string{"kvm_intel": "Y\n"}},
		{name: "amd disabled", modules: map[string]string{"kvm_amd": "0\n"}, wantErr: "options kvm_amd nested=1"},
		{name: "intel disabled", modules: map[string]string{"kvm_intel": "N\n"}, wantErr: "options kvm_intel nested=1"},
		{name: "no module", modules: nil, wantErr: "no KVM vendor module"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for module, value := range tt.modules {
				params := filepath.Join(dir, module, "parameters")
				require.NoError(t, os.MkdirAll(params, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(params, "nested"), []byte(value), 0o644))
			}

			err := checkNestedKVM(dir)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestMissingOptions(t *testing.T) {
	help := "  -D, --dns ADDR\n  --dns-forward ADDR\n  --no-map-gw\n"
	require.NoError(t, missingOptions(help, []string{"--dns-forward", "--no-map-gw"}))
	err := missingOptions(help, []string{"--dns-host", "--dns-forward", "--tcp-ns"})
	require.EqualError(t, err, "too old, lacks --dns-host, --tcp-ns")
}

func TestOptionsRequirement(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\necho '  --config-net  Configure tap interface'\nexit 1\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fake-pasta"), []byte(script), 0o755))
	t.Setenv("PATH", dir)

	require.NoError(t, optionsRequirement("fake-pasta", []string{"--config-net"}, "").check(), "the exit status of --help does not matter")
	require.ErrorContains(t, optionsRequirement("fake-pasta", []string{"--tcp-ns"}, "").check(), "lacks --tcp-ns")
	require.Error(t, optionsRequirement("missing-tool", nil, "").check())
}
