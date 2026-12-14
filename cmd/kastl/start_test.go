package main

import (
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/seed"
	"github.com/kastl-dev/kastl/internal/vmfs"
)

func TestMergeEnv(t *testing.T) {
	tests := []struct {
		name      string
		base      []string
		overrides map[string]string
		want      []string
	}{
		{
			name:      "override keeps position, new keys sorted at the end",
			base:      []string{"PATH=/usr/bin", "HOME=/root"},
			overrides: map[string]string{"PATH": "/opt/bin", "Z": "1", "A": "2"},
			want:      []string{"PATH=/opt/bin", "HOME=/root", "A=2", "Z=1"},
		},
		{
			name: "no overrides",
			base: []string{"A=1"},
			want: []string{"A=1"},
		},
		{
			name:      "empty base",
			overrides: map[string]string{"A": "1"},
			want:      []string{"A=1"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, mergeEnv(tt.base, tt.overrides))
		})
	}
}

func TestSeedMounts(t *testing.T) {
	writable := false
	mounts := []config.Mount{
		{Source: "/a", Target: "/home/dev/a"},
		{Source: "/b", Target: "/srv/b", ReadOnly: &writable},
		{Source: "bin", Target: "bin", ReadOnly: &writable},
		{Source: "c", Target: "build/out"},
	}
	shares := []vmfs.Share{
		{Tag: seed.MountTag(0), ReadOnly: true},
		{Tag: seed.MountTag(1), ReadOnly: false},
		{Tag: seed.MountTag(2), ReadOnly: false},
		{Tag: seed.MountTag(3), ReadOnly: true},
	}

	got := seedMounts(mounts, shares, "proj")
	assert.Equal(t, []seed.Mount{
		{Tag: "kastl-mount0", Target: "/home/dev/a", ReadOnly: true},
		{Tag: "kastl-mount1", Target: "/srv/b", ReadOnly: false},
		{Tag: "kastl-mount2", HomeTarget: "src/proj/bin", ReadOnly: false},
		{Tag: "kastl-mount3", HomeTarget: "src/proj/build/out", ReadOnly: true},
	}, got)
	assert.Empty(t, seedMounts(nil, nil, "proj"))
}

func TestStopUnlessInterrupted(t *testing.T) {
	failed := errors.New("daemon did not exit")
	tests := []struct {
		name    string
		stopErr error
		// signals are sent before the stop, ignore of them are the interrupting one.
		signals, ignore int
		// waiting: the stop never returns by itself.
		waiting bool
		wantErr error
	}{
		{name: "stopped"},
		{name: "stop failed", stopErr: failed, wantErr: failed},
		{name: "interrupted while waiting", signals: 1, waiting: true, wantErr: errStopAbandoned},
		{name: "second signal right after the first", signals: 2, ignore: 1, waiting: true, wantErr: errStopAbandoned},
		{name: "only the interrupting signal: keeps waiting", signals: 1, ignore: 1, stopErr: failed, wantErr: failed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			interrupt := make(chan os.Signal, interruptBuffer)
			release := make(chan struct{})
			defer close(release)
			stopped := make(chan struct{})
			stop := func() error {
				if tt.waiting {
					<-release // Still waiting for the daemon.
				} else {
					<-stopped // Returns only after every signal was received.
				}
				return tt.stopErr
			}
			for range tt.signals {
				interrupt <- os.Interrupt
			}
			if !tt.waiting {
				go func() {
					for len(interrupt) > 0 {
						time.Sleep(time.Millisecond)
					}
					close(stopped)
				}()
			}
			err := stopUnlessInterrupted(stop, interrupt, tt.ignore)
			if tt.wantErr == nil {
				assert.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, tt.wantErr)
		})
	}
}
