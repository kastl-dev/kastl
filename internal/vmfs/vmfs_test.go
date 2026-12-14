package vmfs

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCommand(t *testing.T) {
	tests := []struct {
		name     string
		share    Share
		contains []string
		excludes []string
	}{
		{
			name:  "read-only share for uid 1000",
			share: Share{Socket: "/s.sock", Source: "/src", ReadOnly: true, GuestUID: 1000, GuestGID: 1001},
			contains: []string{
				"unshare --user --map-root-user -- /usr/lib/virtiofsd",
				"--socket-path /s.sock", "--shared-dir /src", "--sandbox chroot",
				"--translate-uid map:1000:0:1", "--translate-gid map:1001:0:1", "--readonly",
			},
		},
		{
			name:     "writable share for root",
			share:    Share{Socket: "/s.sock", Source: "/src"},
			excludes: []string{"--readonly", "--translate-uid", "--translate-gid"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			joined := strings.Join(tt.share.Command("/usr/lib/virtiofsd"), " ")
			for _, c := range tt.contains {
				assert.Contains(t, joined, c)
			}
			for _, e := range tt.excludes {
				assert.NotContains(t, joined, e)
			}
		})
	}
}
