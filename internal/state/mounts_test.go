package state

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseMountPoints(t *testing.T) {
	mountinfo := []byte(`22 1 0:21 / / rw,relatime - ext4 /dev/vda rw
23 22 0:22 / /home rw - ext4 /dev/vdb rw
24 22 0:23 / /run/media/me/My\040Drive rw - vfat /dev/sda1 rw
25 22 0:24 / /odd\134name rw - tmpfs tmpfs rw
26 22 0:25 / /run/media/me/No Break Drive rw - vfat /dev/sdb1 rw
broken line

`)
	assert.Equal(t, []string{"/", "/home", "/run/media/me/My Drive", `/odd\name`, "/run/media/me/No\u00a0Break\u2003Drive"},
		parseMountPoints(mountinfo), "only spaces separate fields: other white space is part of the path")
}

func TestUnescapeMountPath(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{in: "/plain", want: "/plain"},
		{in: `/a\040b`, want: "/a b"},
		{in: `/tab\011x`, want: "/tab\tx"},
		{in: `/trailing\04`, want: `/trailing\04`},
		{in: `/notoctal\999`, want: `/notoctal\999`},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, unescapeMountPath(tt.in), tt.in)
	}
}

func TestMountPointOf(t *testing.T) {
	mounts := []string{"/", "/home", "/home/me/drive", "/homework"}
	tests := []struct {
		path string
		want string
	}{
		{path: "/home/me/src/proj", want: "/home"},
		{path: "/home/me/drive/proj", want: "/home/me/drive"},
		{path: "/home/me/drive", want: "/home/me/drive"},
		{path: "/homework/proj", want: "/homework"},
		{path: "/srv/proj", want: "/"},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, mountPointOf(mounts, tt.path), tt.path)
	}
	assert.Empty(t, mountPointOf(nil, "/srv"))
}

func TestWorkspaceUnmounted(t *testing.T) {
	tests := []struct {
		name          string
		record        string // "" for no record.
		workspace     string
		wantUnmounted bool
		wantMount     string
	}{
		{name: "recorded mount missing", record: "/kastl-e2e-not-mounted", workspace: "/kastl-e2e-not-mounted/proj", wantUnmounted: true, wantMount: "/kastl-e2e-not-mounted"},
		{name: "recorded mount present", record: "/", workspace: "/gone/proj"},
		{name: "record of another workspace", record: "/kastl-e2e-not-mounted", workspace: "/srv/proj"},
		{name: "recorded mount is the workspace", record: "/kastl-e2e-not-mounted", workspace: "/kastl-e2e-not-mounted", wantUnmounted: true, wantMount: "/kastl-e2e-not-mounted"},
		{name: "recorded mount ends in a space", record: "/kastl-e2e-not-mounted ", workspace: "/kastl-e2e-not-mounted /proj", wantUnmounted: true, wantMount: "/kastl-e2e-not-mounted "},
		{name: "no record, removable drive", workspace: "/run/media/me/drive/proj", wantUnmounted: true, wantMount: "/run/media"},
		{name: "no record, media lookalike", workspace: "/mediaserver/proj"},
		{name: "no record, elsewhere", workspace: "/home/me/proj"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			paths := Paths{Data: t.TempDir()}
			if tt.record != "" {
				require.NoError(t, os.WriteFile(paths.WorkspaceMountFile(), []byte(tt.record+"\n"), 0o600))
			}
			mount, unmounted, err := paths.WorkspaceUnmounted(tt.workspace)
			require.NoError(t, err)
			assert.Equal(t, tt.wantUnmounted, unmounted)
			assert.Equal(t, tt.wantMount, mount)
		})
	}
}

func TestBindWorkspaceRecordsMount(t *testing.T) {
	paths := Paths{Data: t.TempDir()}
	workspace := t.TempDir()
	require.NoError(t, paths.BindWorkspace(workspace))

	data, err := os.ReadFile(paths.WorkspaceMountFile())
	require.NoError(t, err)
	mount := string(data[:len(data)-1])
	assert.True(t, isBelow(CanonicalWorkspace(workspace), mount), "%s holds %s", mount, workspace)

	// The filesystem is still mounted: a deleted workspace on it is gone, not unreachable.
	_, unmounted, err := paths.WorkspaceUnmounted(filepath.Join(CanonicalWorkspace(workspace), "deleted"))
	require.NoError(t, err)
	assert.False(t, unmounted)
}
