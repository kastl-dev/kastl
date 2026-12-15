package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnsureSubordinateIDs(t *testing.T) {
	tests := []struct {
		name    string
		content *string // nil: the file does not exist.
		want    string
	}{
		{name: "missing file", want: "dev:100000:65536\n"},
		{name: "empty file", content: ptr(""), want: "dev:100000:65536\n"},
		{name: "entry by name kept", content: ptr("dev:200000:1000\n"), want: "dev:200000:1000\n"},
		{name: "entry by UID kept", content: ptr("1000:300000:65536\n"), want: "1000:300000:65536\n"},
		{
			name:    "behind other users",
			content: ptr("# comment\nother:100000:65536\nthird:300000:10"),
			want:    "# comment\nother:100000:65536\nthird:300000:10\ndev:300010:65536\n",
		},
		{
			name:    "malformed lines ignored",
			content: ptr("garbage\nother:x:65536\n"),
			want:    "garbage\nother:x:65536\ndev:100000:65536\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "subuid")
			if tt.content != nil {
				require.NoError(t, os.WriteFile(path, []byte(*tt.content), 0o644))
			}
			require.NoError(t, ensureSubordinateIDs(path, "dev", 1000))
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, tt.want, string(data))

			// Idempotent: the next boot finds the entry.
			require.NoError(t, ensureSubordinateIDs(path, "dev", 1000))
			again, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, string(data), string(again))
		})
	}
}

func TestEnsureSubordinateIDsUnreadable(t *testing.T) {
	err := ensureSubordinateIDs(t.TempDir(), "dev", 1000) // A directory.
	assert.Error(t, err)
}

func TestSetupSubordinateIDsSkipsRoot(t *testing.T) {
	assert.Nil(t, setupSubordinateIDs(&guestUser{Name: "root"}))
}

// ptr returns a pointer to s.
func ptr(s string) *string { return &s }

func TestContainerRestartSettle(t *testing.T) {
	// A step is running when the shutdown comes: no further step starts, and settle waits
	// for the running one.
	firstStarted := make(chan struct{})
	release := make(chan struct{})
	var steps []string
	restart := startContainerRestart(func(stopping func() bool) {
		for _, step := range []string{"root", "dev"} {
			if stopping() {
				return
			}
			steps = append(steps, step)
			if step == "root" {
				close(firstStarted)
				<-release
			}
		}
	})
	<-firstStarted
	assert.False(t, restart.settle(20*time.Millisecond), "the running step has not ended")
	close(release)
	assert.True(t, restart.settle(5*time.Second))
	assert.Equal(t, []string{"root"}, steps, "nothing is started after the shutdown began")

	// Long done at the shutdown: settle returns at once.
	done := startContainerRestart(func(func() bool) {})
	assert.True(t, done.settle(5*time.Second))
}
