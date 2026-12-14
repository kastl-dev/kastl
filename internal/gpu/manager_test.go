package gpu

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeManager writes /proc/<pid>/status and limits of a user manager with uid, the primary
// group gid, the supplementary groups and the hard locked-memory limit (a number or "unlimited").
func fakeManager(t *testing.T, uid, gid int, groups, memlock string) (string, int) {
	t.Helper()
	proc := t.TempDir()
	const pid = 1234
	dir := filepath.Join(proc, fmt.Sprint(pid))
	require.NoError(t, os.MkdirAll(dir, 0o755))
	status := fmt.Sprintf("Name:\tsystemd\nUid:\t%d\t%d\t%d\t%d\nGid:\t%d\t%d\t%d\t%d\nGroups:\t%s\n", uid, uid, uid, uid, gid, gid, gid, gid, groups)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "status"), []byte(status), 0o644))
	limits := "Limit                     Soft Limit           Hard Limit           Units     \n" +
		"Max locked memory         8388608              " + memlock + "              bytes     \n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "limits"), []byte(limits), 0o644))
	return proc, pid
}

func TestManagerProblems(t *testing.T) {
	gid := os.Getgid()
	// The node belongs to the test's group; the fake manager is another user, so only the
	// group or the mode grants access.
	node := filepath.Join(t.TempDir(), "iommu")
	require.NoError(t, os.WriteFile(node, nil, 0o660))
	require.NoError(t, os.Chmod(node, 0o660))
	other := os.Getuid() + 4242

	tests := []struct {
		name    string
		groups  string
		mode    os.FileMode
		memlock string
		memory  int64
		want    []string
	}{
		{name: "in the group", groups: fmt.Sprint(gid), mode: 0o660, memlock: "unlimited", memory: 16 << 30},
		{name: "world accessible", groups: "", mode: 0o666, memlock: "unlimited"},
		{
			name: "group joined after the manager started", groups: "27 100", mode: 0o660, memlock: "unlimited",
			want: []string{fmt.Sprintf("%s needs the group with ID %d, which the VM's user manager lacks", node, gid)},
		},
		{
			name: "memlock of the manager too small", groups: fmt.Sprint(gid), mode: 0o660, memlock: "8388608", memory: 16 << 30,
			want: []string{"the locked-memory limit of the VM's user manager is 8 MiB, the VM pins 16384 MiB (the systemd user manager"},
		},
		{name: "memlock large enough", groups: fmt.Sprint(gid), mode: 0o660, memlock: fmt.Sprint(32 << 30), memory: 16 << 30},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, os.Chmod(node, tt.mode))
			proc, pid := fakeManager(t, other, other, tt.groups, tt.memlock)
			problems, err := ManagerProblems(proc, pid, []string{node, filepath.Join(t.TempDir(), "missing")}, tt.memory)
			require.NoError(t, err)
			require.Len(t, problems, len(tt.want), "%v", problems)
			for i, want := range tt.want {
				assert.Contains(t, problems[i], want)
			}
		})
	}

	t.Run("the owner", func(t *testing.T) {
		require.NoError(t, os.Chmod(node, 0o600))
		proc, pid := fakeManager(t, os.Getuid(), other, "", "unlimited")
		problems, err := ManagerProblems(proc, pid, []string{node}, 0)
		require.NoError(t, err)
		assert.Empty(t, problems)
	})
	t.Run("unreadable process", func(t *testing.T) {
		_, err := ManagerProblems(t.TempDir(), 1, []string{node}, 0)
		assert.ErrorContains(t, err, "status")
	})
	t.Run("invalid status", func(t *testing.T) {
		proc, pid := fakeManager(t, 1, 1, "x", "unlimited")
		_, err := ManagerProblems(proc, pid, []string{node}, 0)
		assert.ErrorContains(t, err, "invalid Groups line")
	})
	t.Run("no memlock line", func(t *testing.T) {
		proc, pid := fakeManager(t, 1, 1, "", "unlimited")
		require.NoError(t, os.WriteFile(filepath.Join(proc, fmt.Sprint(pid), "limits"), []byte("Limit\n"), 0o644))
		_, err := ManagerProblems(proc, pid, []string{node}, 0)
		assert.ErrorContains(t, err, "no valid 'Max locked memory' line")
	})
}

func TestHostCheckAccess(t *testing.T) {
	sys, dev := fakeSysfs(t,
		fakePCIDevice{address: "0000:02:00.0", vendor: nvidiaVendor, class: "0x030000", driver: "vfio-pci", group: 13, vfio: 1},
		fakePCIDevice{address: "0000:01:00.0", vendor: nvidiaVendor, class: "0x030000", driver: "nvidia", group: 12},
	), t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dev, "vfio", "devices"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dev, "iommu"), nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dev, "vfio", "devices", "vfio0"), nil, 0o600))
	host := Host{Sysfs: sys, Dev: dev}

	nodes, err := host.DeviceNodes([]string{"0000:02:00.0"})
	require.NoError(t, err)
	assert.Equal(t, []string{filepath.Join(dev, "iommu"), filepath.Join(dev, "vfio", "devices", "vfio0")}, nodes)
	assert.NoError(t, host.CheckAccess([]string{"0000:02:00.0"}))

	_, err = host.DeviceNodes([]string{"0000:01:00.0"})
	assert.ErrorContains(t, err, "GPU 0000:01:00.0 has no VFIO device node (bound to nvidia")
	_, err = host.DeviceNodes([]string{"0000:09:00.0"})
	assert.ErrorContains(t, err, "not found")

	require.NoError(t, os.Remove(filepath.Join(dev, "iommu")))
	err = host.CheckAccess([]string{"0000:02:00.0"})
	assert.ErrorContains(t, err, filepath.Join(dev, "iommu")+": no such file or directory")
}
