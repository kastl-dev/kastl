package version

import (
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFromBuildSettings(t *testing.T) {
	tests := []struct {
		name     string
		settings []debug.BuildSetting
		want     string
	}{
		{name: "no vcs info", settings: nil, want: Unknown},
		{name: "empty revision", settings: []debug.BuildSetting{{Key: "vcs.revision", Value: ""}}, want: Unknown},
		{
			name:     "clean",
			settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "0123456789abcdef0123"}, {Key: "vcs.modified", Value: "false"}},
			want:     "0123456789ab",
		},
		{
			name:     "modified",
			settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "0123456789abcdef0123"}, {Key: "vcs.modified", Value: "true"}},
			want:     "0123456789ab-dirty",
		},
		{name: "short revision", settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "abc"}}, want: "abc"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, fromBuildSettings(tt.settings))
		})
	}
}

func TestStringPrefersBuildVersion(t *testing.T) {
	t.Cleanup(func() { version = "" })
	version = "v1.2.3"
	assert.Equal(t, "v1.2.3", String())
}
