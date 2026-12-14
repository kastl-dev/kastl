package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/state"
)

func TestConfirmDataDiskGrowth(t *testing.T) {
	const (
		gib     = int64(1) << 30
		current = 1 * gib
	)
	tests := []struct {
		name string
		// repo is vm.dataDisk of the effective config, override that of the local override.
		repo, override string
		// noDisk leaves the data disk missing (created on this start).
		noDisk    bool
		confirmed string
		keep      bool
		terminal  bool
		input     string
		want      int64
		wantOut   []string
		wantErr   string
	}{
		{name: "not larger", repo: "1G", wantOut: nil},
		{name: "smaller", repo: "512M", wantOut: nil},
		{name: "no disk yet", repo: "10G", noDisk: true},
		{name: "override decides", repo: "10G", override: "10G", terminal: true},
		{name: "confirmed by flag", repo: "10G", confirmed: "10G", want: 10 * gib},
		{name: "flag in other notation", repo: "10G", confirmed: "10240M", want: 10 * gib},
		{
			name: "flag for another size", repo: "20G", confirmed: "10G",
			wantOut: []string{"--grow-data-disk 10G does not match vm.dataDisk 20G", "with --grow-data-disk 20G"},
		},
		{name: "invalid flag", repo: "10G", confirmed: "lots", wantErr: "--grow-data-disk"},
		{name: "both flags", repo: "10G", confirmed: "10G", keep: true, wantErr: "exclude each other"},
		{name: "kept without a note", repo: "10G", keep: true},
		{name: "kept on a terminal without asking", repo: "10G", keep: true, terminal: true, input: "y\n"},
		{
			name: "no terminal", repo: "10G",
			wantOut: []string{"keeping the data disk at 1.0 GiB; vm.dataDisk 10G of .kastl/config.yaml", "with --grow-data-disk 10G"},
		},
		{name: "yes on the terminal", repo: "10G", terminal: true, input: "y\n", want: 10 * gib, wantOut: []string{"the data disk has 1.0 GiB", "[y/N]"}},
		{name: "no on the terminal", repo: "10G", terminal: true, input: "n\n", wantOut: []string{"Keeping the data disk at 1.0 GiB"}},
		{name: "empty answer keeps", repo: "10G", terminal: true, input: "\n", wantOut: []string{"Keeping the data disk"}},
		{name: "closed input", repo: "10G", terminal: true, input: "", wantErr: "read confirmation"},
		{name: "unaligned size is rounded down", repo: "10000000001", confirmed: "10000000001", want: state.AlignDiskSize(10000000001)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			roots := state.Roots{Data: t.TempDir(), Runtime: t.TempDir()}
			ws := &workspace{Cfg: &config.Config{}, Paths: roots.Paths("proj")}
			ws.Cfg.VM.DataDisk = tt.repo
			if tt.override != "" {
				ws.Override = &config.Override{VM: config.OverrideVM{DataDisk: tt.override}}
			}
			if !tt.noDisk {
				require.NoError(t, os.MkdirAll(ws.Paths.Data, 0o700))
				require.NoError(t, os.WriteFile(ws.Paths.DataDisk(), nil, 0o600))
				require.NoError(t, os.Truncate(ws.Paths.DataDisk(), current))
			}

			var out bytes.Buffer
			opts := startOptions{GrowDataDisk: tt.confirmed, KeepDataDisk: tt.keep}
			got, err := ws.confirmDataDiskGrowth(context.Background(), opts, strings.NewReader(tt.input), &out, tt.terminal)
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			for _, want := range tt.wantOut {
				assert.Contains(t, out.String(), want)
			}
			if tt.wantOut == nil && (tt.keep || !tt.terminal && tt.confirmed == "") {
				assert.Empty(t, out.String(), "nothing to say")
			}
		})
	}
}

func TestConfirmDataDiskGrowthCancelled(t *testing.T) {
	roots := state.Roots{Data: t.TempDir(), Runtime: t.TempDir()}
	ws := &workspace{Cfg: &config.Config{}, Paths: roots.Paths("proj")}
	ws.Cfg.VM.DataDisk = "10G"
	require.NoError(t, os.MkdirAll(ws.Paths.Data, 0o700))
	require.NoError(t, os.WriteFile(ws.Paths.DataDisk(), nil, 0o600))

	// Ctrl-C while the question waits: the read cannot be interrupted, the start ends anyway.
	reader, writer := io.Pipe()
	defer func() { _ = writer.Close() }() // Ends the reading goroutine.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, err := ws.confirmDataDiskGrowth(ctx, startOptions{}, reader, io.Discard, true)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, got)
}

func TestGrowDataDiskConfirmed(t *testing.T) {
	roots := state.Roots{Data: t.TempDir(), Runtime: t.TempDir()}
	ws := &workspace{Cfg: &config.Config{}, Paths: roots.Paths("proj")}
	ws.Cfg.VM.DataDisk = "2G"
	require.NoError(t, os.MkdirAll(ws.Paths.Data, 0o700))
	require.NoError(t, os.WriteFile(ws.Paths.DataDisk(), nil, 0o600))
	require.NoError(t, os.Truncate(ws.Paths.DataDisk(), 1<<30))

	require.NoError(t, ws.growDataDisk(2<<30, 0))
	size, err := ws.Paths.DataDiskSize()
	require.NoError(t, err)
	assert.Equal(t, int64(1<<30), size, "the repository config alone never grows the disk")

	require.NoError(t, ws.growDataDisk(2<<30, 2<<30))
	size, err = ws.Paths.DataDiskSize()
	require.NoError(t, err)
	assert.Equal(t, int64(2<<30), size, "grown after the confirmation")
}
