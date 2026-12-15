package state

import (
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

func TestNewPaths(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", "/data")
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/1")

	p, err := NewPaths("proj")
	require.NoError(t, err)
	assert.Equal(t, "/data/kastl/vms/proj", p.Data)
	assert.Equal(t, "/run/user/1/kastl/proj", p.Runtime)
	assert.Equal(t, "/run/user/1/kastl/proj/vsock.sock", p.VsockSocket())
}

func TestEnsureKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "id_ed25519")

	first, err := EnsureKey(path, "kastl@test")
	require.NoError(t, err)
	assert.Contains(t, first, "ssh-ed25519 ")
	assert.Contains(t, first, " kastl@test")

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	second, err := EnsureKey(path, "kastl@test")
	require.NoError(t, err)
	assert.Equal(t, first, second, "existing key must be reused")

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	_, err = ssh.ParsePrivateKey(data)
	require.NoError(t, err)
}

func TestEnsureKeyInvalid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "broken")
	require.NoError(t, os.WriteFile(path, []byte("nope"), 0o600))

	_, err := EnsureKey(path, "")
	assert.Error(t, err)
}

func TestJSONRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "image.json")
	in := ImageInfo{Image: "kastl-proj", User: "dev", Env: []string{"A=1"}}
	require.NoError(t, WriteJSON(path, in))

	var out ImageInfo
	require.NoError(t, ReadJSON(path, &out))
	assert.Equal(t, in, out)

	assert.Error(t, ReadJSON(filepath.Join(t.TempDir(), "missing.json"), &out))
}

func TestBindWorkspace(t *testing.T) {
	p := Paths{Data: t.TempDir()}

	require.NoError(t, p.CheckWorkspace("/ws/a"), "unbound VM accepts any workspace")
	require.NoError(t, p.BindWorkspace("/ws/a"))
	require.NoError(t, p.BindWorkspace("/ws/a/"), "rebinding the same workspace is fine")
	require.NoError(t, p.CheckWorkspace("/ws/a"))

	err := p.CheckWorkspace("/ws/b")
	require.Error(t, err)
	assert.Contains(t, err.Error(), `belongs to workspace "/ws/a"`)
	assert.Error(t, p.BindWorkspace("/ws/b"))
}

func TestRootsNames(t *testing.T) {
	roots := Roots{Data: filepath.Join(t.TempDir(), "vms"), Runtime: filepath.Join(t.TempDir(), "run")}

	names, err := roots.Names()
	require.NoError(t, err)
	assert.Empty(t, names, "missing roots are not an error")

	require.NoError(t, roots.Paths("b").Ensure())
	require.NoError(t, os.MkdirAll(roots.Paths("a").Data, 0o700))
	require.NoError(t, os.MkdirAll(roots.Paths("c").Runtime, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(roots.Data, "stray-file"), nil, 0o600))

	names, err = roots.Names()
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b", "c"}, names)

	ws, err := roots.Paths("a").Workspace()
	require.NoError(t, err)
	assert.Empty(t, ws)
	require.NoError(t, roots.Paths("a").BindWorkspace("/ws/a"))
	ws, err = roots.Paths("a").Workspace()
	require.NoError(t, err)
	assert.Equal(t, "/ws/a", ws)
}

func TestResolveID(t *testing.T) {
	roots := Roots{Data: filepath.Join(t.TempDir(), "vms"), Runtime: filepath.Join(t.TempDir(), "run")}

	tests := []struct {
		name      string
		workspace string
		want      string
		bind      bool
	}{
		{name: "kastl", workspace: "/a/kastl", want: "kastl", bind: true},
		{name: "kastl", workspace: "/b/kastl", want: "kastl-2", bind: true},
		{name: "kastl", workspace: "/c/kastl", want: "kastl-3", bind: false},
		{name: "kastl", workspace: "/a/kastl/", want: "kastl", bind: false},
		// A renamed config keeps its VM; it never takes over "other".
		{name: "other", workspace: "/b/kastl", want: "kastl-2", bind: false},
	}
	for _, tt := range tests {
		t.Run(tt.workspace+"/"+tt.name, func(t *testing.T) {
			id, err := roots.ResolveID(tt.name, tt.workspace)
			require.NoError(t, err)
			assert.Equal(t, tt.want, id)
			if tt.bind {
				require.NoError(t, roots.Paths(id).Ensure())
				require.NoError(t, roots.Paths(id).BindWorkspace(tt.workspace))
			}
		})
	}

	// An unbound leftover directory (e.g. interrupted first up) can be used.
	require.NoError(t, os.MkdirAll(roots.Paths("tool").Data, 0o700))
	id, err := roots.ResolveID("tool", "/x/tool")
	require.NoError(t, err)
	assert.Equal(t, "tool", id)
}

func TestResolveIDThroughSymlinks(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real", "proj")
	require.NoError(t, os.MkdirAll(realDir, 0o755))
	link := filepath.Join(base, "link-to-proj")
	require.NoError(t, os.Symlink(realDir, link))
	parentLink := filepath.Join(base, "projects")
	require.NoError(t, os.Symlink(filepath.Join(base, "real"), parentLink))
	canonical, err := filepath.EvalSymlinks(realDir)
	require.NoError(t, err)

	tests := []struct {
		name  string
		bound string // Workspace as recorded; it may have become a non-canonical path since.
		cwd   string
	}{
		{name: "bound via real path, started via link", bound: realDir, cwd: link},
		{name: "bound via link, started via real path", bound: link, cwd: realDir},
		{name: "bound via parent link, started via link", bound: filepath.Join(parentLink, "proj"), cwd: link},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			roots := Roots{Data: filepath.Join(t.TempDir(), "vms"), Runtime: filepath.Join(t.TempDir(), "run")}
			paths := roots.Paths("proj")
			require.NoError(t, paths.Ensure())
			// Recorded as given: the canonical path at binding time may not be canonical now.
			require.NoError(t, os.WriteFile(paths.WorkspaceFile(), []byte(tt.bound+"\n"), 0o600))

			id, err := roots.ResolveID("proj", tt.cwd)
			require.NoError(t, err)
			assert.Equal(t, "proj", id, "the same project must not get a second VM")
			require.NoError(t, paths.CheckWorkspace(tt.cwd))

			id, err = roots.ClaimID("proj", tt.cwd)
			require.NoError(t, err)
			assert.Equal(t, "proj", id)
			bound, err := paths.Workspace()
			require.NoError(t, err)
			assert.Equal(t, canonical, bound, "bindings store the canonical path")
		})
	}
}

func TestCanonicalWorkspace(t *testing.T) {
	base := t.TempDir()
	canonicalBase, err := filepath.EvalSymlinks(base)
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(filepath.Join(base, "real"), 0o755))
	require.NoError(t, os.Symlink(filepath.Join(base, "real"), filepath.Join(base, "link")))

	tests := []struct {
		name  string
		input string
		want  string
	}{
		{name: "symlink resolved", input: filepath.Join(base, "link"), want: filepath.Join(canonicalBase, "real")},
		{name: "trailing slash", input: filepath.Join(base, "real") + "/", want: filepath.Join(canonicalBase, "real")},
		{name: "missing path is only cleaned", input: "/does/not/exist/../x/", want: "/does/not/x"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, CanonicalWorkspace(tt.input))
		})
	}
}

func TestAbandonedIDs(t *testing.T) {
	roots := Roots{Data: filepath.Join(t.TempDir(), "vms"), Runtime: filepath.Join(t.TempDir(), "run")}
	existing := t.TempDir()
	gone := filepath.Join(t.TempDir(), "moved-away")

	bind := func(id, workspace string) {
		require.NoError(t, roots.Paths(id).Ensure())
		require.NoError(t, roots.Paths(id).BindWorkspace(workspace))
	}

	abandoned, err := roots.AbandonedIDs("kastl")
	require.NoError(t, err)
	assert.Empty(t, abandoned, "no VMs")

	bind("kastl", existing)
	bind("kastl-2", gone)
	bind("kastl-4", gone+"-too")  // Behind the destroyed kastl-3: found anyway.
	bind("kastl-10", gone+"-ten") // Ordered by suffix, not by name.
	bind("other", gone)
	bind("kastl-x", gone)                               // Not an ID ResolveID hands out for "kastl".
	bind("kastl-02", gone)                              // Neither.
	bind("kastl-tool", gone)                            // Another project's name.
	bind("kastl-1001", gone)                            // Beyond maxIDSuffix.
	require.NoError(t, roots.Paths("kastl-5").Ensure()) // Unbound leftover.

	abandoned, err = roots.AbandonedIDs("kastl")
	require.NoError(t, err)
	assert.Equal(t, []AbandonedVM{
		{ID: "kastl-2", Workspace: gone},
		{ID: "kastl-4", Workspace: gone + "-too"},
		{ID: "kastl-10", Workspace: gone + "-ten"},
	}, abandoned)

	// An unreadable binding is an error, not a silent skip.
	require.NoError(t, os.Remove(roots.Paths("kastl").WorkspaceFile()))
	require.NoError(t, os.Mkdir(roots.Paths("kastl").WorkspaceFile(), 0o700))
	_, err = roots.AbandonedIDs("kastl")
	require.Error(t, err)
}

func TestAllocatePort(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	roots := Roots{Data: filepath.Join(t.TempDir(), "vms"), Runtime: filepath.Join(t.TempDir(), "run")}

	// Occupy the preferred port of b so allocation must move on.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	busy := ln.Addr().(*net.TCPAddr).Port
	first, end := busy, busy+20

	a, err := roots.AllocatePort("a", busy+1, first, end, nil)
	require.NoError(t, err)
	assert.Equal(t, busy+1, a)

	// b prefers a's stored port and the busy one: both are skipped.
	b, err := roots.AllocatePort("b", busy, first, end, nil)
	require.NoError(t, err)
	assert.NotEqual(t, busy, b, "port in use")
	assert.NotEqual(t, a, b, "port stored by another VM")

	// Allocation is stable.
	again, err := roots.AllocatePort("a", busy+5, first, end, nil)
	require.NoError(t, err)
	assert.Equal(t, a, again)
}

func TestAllocatePortReservations(t *testing.T) {
	// A port range that is most likely free: right after a port the kernel handed out.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	base := ln.Addr().(*net.TCPAddr).Port + 1
	require.NoError(t, ln.Close())
	first, end := base, base+10
	port := func(offset int) string { return strconv.Itoa(base + offset) }

	tests := []struct {
		name      string
		stored    string            // Own stored port.
		others    map[string]string // Stored ports of other VMs.
		overrides map[string]string // Local overrides by VM ID.
		exclude   []int
		end       int // Overrides end if set.
		want      int
		wantErr   string
	}{
		{name: "preferred port", want: base},
		{name: "own forwarded port", exclude: []int{base}, want: base + 1},
		{name: "stored port of another VM", others: map[string]string{"o": port(0)}, want: base + 1},
		{
			name:      "ssh.port in the override of another VM",
			others:    map[string]string{"o": ""},
			overrides: map[string]string{"o": "ssh:\n  port: " + port(0) + "\n"},
			want:      base + 1,
		},
		{
			name:      "forwarded ports in the override of another VM",
			others:    map[string]string{"o": ""},
			overrides: map[string]string{"o": "network:\n  forwardPorts: [" + port(0) + ", " + port(1) + "]\n"},
			want:      base + 2,
		},
		{
			name:      "invalid override of another VM is ignored",
			others:    map[string]string{"o": ""},
			overrides: map[string]string{"o": "bogus: 1\n"},
			want:      base,
		},
		{
			name:      "own override is not reserved against itself",
			overrides: map[string]string{"self": "ssh:\n  port: " + port(0) + "\n"},
			want:      base,
		},
		{name: "stored port is kept", stored: port(3), want: base + 3},
		{name: "stored port colliding with a forwarded port is replaced", stored: port(0), exclude: []int{base}, want: base + 1},
		{name: "no free port", exclude: []int{base}, end: base + 1, wantErr: "no free SSH port"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configHome := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", configHome)
			roots := Roots{Data: filepath.Join(t.TempDir(), "vms"), Runtime: filepath.Join(t.TempDir(), "run")}

			for id, stored := range tt.others {
				paths := roots.Paths(id)
				require.NoError(t, paths.Ensure())
				if stored != "" {
					require.NoError(t, os.WriteFile(paths.SSHPortFile(), []byte(stored+"\n"), 0o600))
				}
			}
			for id, content := range tt.overrides {
				dir := filepath.Join(configHome, "kastl", "vms")
				require.NoError(t, os.MkdirAll(dir, 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(dir, id+".yaml"), []byte(content), 0o600))
			}
			self := roots.Paths("self")
			if tt.stored != "" {
				require.NoError(t, self.Ensure())
				require.NoError(t, os.WriteFile(self.SSHPortFile(), []byte(tt.stored+"\n"), 0o600))
			}

			rangeEnd := end
			if tt.end != 0 {
				rangeEnd = tt.end
			}
			got, err := roots.AllocatePort("self", base, first, rangeEnd, tt.exclude)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)

			stored, err := self.StoredSSHPort()
			require.NoError(t, err)
			assert.Equal(t, tt.want, stored, "the allocated port is stored")
		})
	}
}

func TestEnsureKeyRestoresPublicKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "id_ed25519")
	line, err := EnsureKey(path, "kastl@test")
	require.NoError(t, err)

	// A crash after writing the private key used to leave the pair without .pub.
	require.NoError(t, os.Remove(path+".pub"))
	again, err := EnsureKey(path, "kastl@test")
	require.NoError(t, err)
	assert.Equal(t, line, again)

	data, err := os.ReadFile(path + ".pub")
	require.NoError(t, err)
	assert.Equal(t, line+"\n", string(data))
}

func TestEnsurePrivateDir(t *testing.T) {
	base := t.TempDir()
	uid := os.Getuid()

	tests := []struct {
		name    string
		setup   func(dir string)
		uid     int
		wantErr string
	}{
		{name: "created", setup: func(string) {}, uid: uid},
		{name: "existing private", setup: func(dir string) { require.NoError(t, os.Mkdir(dir, 0o700)) }, uid: uid},
		{
			name: "world writable",
			setup: func(dir string) {
				require.NoError(t, os.Mkdir(dir, 0o700))
				require.NoError(t, os.Chmod(dir, 0o777))
			},
			uid:     uid,
			wantErr: "mode",
		},
		{
			name:    "symlink",
			setup:   func(dir string) { require.NoError(t, os.Symlink(t.TempDir(), dir)) },
			uid:     uid,
			wantErr: "not a directory",
		},
		{name: "foreign owner", setup: func(string) {}, uid: uid + 1, wantErr: "owned by uid"},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := filepath.Join(base, strconv.Itoa(i))
			tt.setup(dir)

			err := ensurePrivateDir(dir, tt.uid)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			info, err := os.Lstat(dir)
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
		})
	}
}

func TestTryLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "x.lock")

	lock, err := TryLock(path)
	require.NoError(t, err)

	_, err = TryLock(path)
	assert.ErrorIs(t, err, ErrLocked, "flock conflicts between open file descriptions")

	require.NoError(t, lock.Release())
	again, err := TryLock(path)
	require.NoError(t, err)
	require.NoError(t, again.Release())
}

func TestLockVM(t *testing.T) {
	roots := Roots{Data: filepath.Join(t.TempDir(), "vms"), Runtime: filepath.Join(t.TempDir(), "run")}
	paths := roots.Paths("proj")

	lock, err := paths.LockVM()
	require.NoError(t, err)
	defer lock.Release()

	_, err = paths.LockVM()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "another kastl command")

	names, err := roots.Names()
	require.NoError(t, err)
	assert.Equal(t, []string{"proj"}, names, "lock files must not appear as VMs")
}

func TestClaimID(t *testing.T) {
	roots := Roots{Data: filepath.Join(t.TempDir(), "vms"), Runtime: filepath.Join(t.TempDir(), "run")}

	// Concurrent claims of the same name from different workspaces get distinct IDs.
	workspaces := []string{"/a/kastl", "/b/kastl", "/c/kastl", "/d/kastl"}
	var (
		wg  sync.WaitGroup
		ids = make([]string, len(workspaces))
	)
	for i, ws := range workspaces {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, err := roots.ClaimID("kastl", ws)
			assert.NoError(t, err)
			ids[i] = id
		}()
	}
	wg.Wait()

	seen := make(map[string]bool)
	for i, id := range ids {
		assert.False(t, seen[id], "ID %q claimed twice", id)
		seen[id] = true
		bound, err := roots.Paths(id).Workspace()
		require.NoError(t, err)
		assert.Equal(t, workspaces[i], bound)
	}

	// Claiming again is stable.
	id, err := roots.ClaimID("kastl", "/b/kastl")
	require.NoError(t, err)
	assert.Equal(t, ids[1], id)
}

func TestSetupDone(t *testing.T) {
	p := Paths{Data: t.TempDir(), Runtime: t.TempDir()}
	assert.False(t, p.SetupDone(4242), "nothing recorded")

	require.NoError(t, p.RecordSetupDone(4242))
	assert.True(t, p.SetupDone(4242))
	assert.False(t, p.SetupDone(4243), "another boot of the VM")

	require.NoError(t, os.WriteFile(p.SetupDoneFile(), []byte("garbage"), 0o600))
	assert.False(t, p.SetupDone(4242))

	missing := Paths{Runtime: filepath.Join(t.TempDir(), "gone")}
	assert.Error(t, missing.RecordSetupDone(1))
}

func TestResolveIDWithSeveralVMs(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	require.NoError(t, os.MkdirAll(realDir, 0o755))
	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(realDir, link))

	// Two VMs bound to the same folder: one through a path that became a symlink to it later.
	roots := Roots{Data: filepath.Join(t.TempDir(), "vms"), Runtime: filepath.Join(t.TempDir(), "run")}
	for id, bound := range map[string]string{"proj": link, "proj-2": realDir} {
		paths := roots.Paths(id)
		require.NoError(t, paths.Ensure())
		require.NoError(t, os.WriteFile(paths.WorkspaceFile(), []byte(bound+"\n"), 0o600))
	}

	for _, dir := range []string{link, realDir} {
		_, err := roots.ResolveID("proj", dir)
		require.ErrorIs(t, err, ErrSeveralVMs, "never silently one of them")
		assert.Contains(t, err.Error(), "proj, proj-2")
	}
	ids, err := roots.BoundIDs(link)
	require.NoError(t, err)
	assert.Equal(t, []string{"proj", "proj-2"}, ids)
}

func TestImageHomeChanged(t *testing.T) {
	tests := []struct {
		name     string
		recorded *string // nil: no record (no data disk yet).
		current  string
		want     bool
	}{
		{name: "no record", current: "abc"},
		{name: "unchanged", recorded: strPtr("abc"), current: "abc"},
		{name: "changed", recorded: strPtr("abc"), current: "def", want: true},
		{name: "home added", recorded: strPtr("none"), current: "abc", want: true},
		{name: "home removed", recorded: strPtr("abc"), current: "none", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			paths := Paths{Data: t.TempDir()}
			if tt.recorded != nil {
				require.NoError(t, os.WriteFile(paths.HomeHashFile(), []byte(*tt.recorded+"\n"), 0o600))
			}
			changed, err := paths.ImageHomeChanged(tt.current)
			require.NoError(t, err)
			assert.Equal(t, tt.want, changed)
		})
	}

	_, err := Paths{Data: filepath.Join(t.TempDir(), "home-hash-dir")}.ImageHomeChanged("abc")
	require.NoError(t, err, "missing data directory: no record")
	dir := Paths{Data: t.TempDir()}
	require.NoError(t, os.Mkdir(dir.HomeHashFile(), 0o700))
	_, err = dir.ImageHomeChanged("abc")
	assert.Error(t, err)
}

// strPtr returns a pointer to s.
func strPtr(s string) *string { return &s }

func TestGrowDataDisk(t *testing.T) {
	tests := []struct {
		name      string
		size      int64
		wantSize  int64
		wantGrown bool
	}{
		{name: "larger", size: 2 << 20, wantSize: 2 << 20, wantGrown: true},
		{name: "rounded down to blocks", size: 2<<20 + 100, wantSize: 2 << 20, wantGrown: true},
		{name: "same", size: 1 << 20, wantSize: 1 << 20},
		{name: "less than a block more", size: 1<<20 + 100, wantSize: 1 << 20},
		{name: "never shrinks", size: 1 << 19, wantSize: 1 << 20},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			paths := Paths{Data: t.TempDir()}
			require.NoError(t, os.WriteFile(paths.DataDisk(), nil, 0o600))
			require.NoError(t, os.Truncate(paths.DataDisk(), 1<<20))

			previous, grown, err := paths.GrowDataDisk(tt.size)
			require.NoError(t, err)
			assert.Equal(t, int64(1<<20), previous)
			assert.Equal(t, tt.wantGrown, grown)
			size, err := paths.DataDiskSize()
			require.NoError(t, err)
			assert.Equal(t, tt.wantSize, size)
		})
	}

	_, _, err := Paths{Data: t.TempDir()}.GrowDataDisk(1 << 20)
	require.ErrorContains(t, err, "stat data disk")
}

func TestBindWorkspaceKeepsWhitespace(t *testing.T) {
	p := Paths{Data: t.TempDir()}
	workspace := "/ws/a "
	require.NoError(t, p.BindWorkspace(workspace))

	got, err := p.Workspace()
	require.NoError(t, err)
	assert.Equal(t, workspace, got, "only the newline written is stripped")
	require.NoError(t, p.CheckWorkspace(workspace))
	err = p.CheckWorkspace("/ws/a")
	require.ErrorContains(t, err, `belongs to workspace "/ws/a "`, "a path without the space is another workspace")
}

func TestOtherVMPorts(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	roots := Roots{Data: filepath.Join(t.TempDir(), "vms"), Runtime: filepath.Join(t.TempDir(), "run")}
	for _, id := range []string{"self", "other", "stopped"} {
		require.NoError(t, roots.Paths(id).Ensure())
	}
	require.NoError(t, os.WriteFile(roots.Paths("other").SSHPortFile(), []byte("2201\n"), 0o600))
	require.NoError(t, os.WriteFile(roots.Paths("self").SSHPortFile(), []byte("2200\n"), 0o600))
	dir := filepath.Join(configHome, "kastl", "vms")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "stopped.yaml"), []byte("network:\n  forwardPorts: [3000]\n"), 0o600))
	// A running VM: its daemon spec has the forwards of its repository config too.
	require.NoError(t, WriteJSON(roots.Paths("other").DaemonSpec(),
		map[string]any{"forwards": []map[string]int{{"hostPort": 2201, "guestPort": 22}, {"hostPort": 8080, "guestPort": 8080}}}))
	require.NoError(t, WriteJSON(roots.Paths("self").DaemonSpec(),
		map[string]any{"forwards": []map[string]int{{"hostPort": 9999, "guestPort": 9999}}}))
	// A stopped VM: its spec stays, but the forwards of its repository config are free.
	require.NoError(t, WriteJSON(roots.Paths("stopped").DaemonSpec(),
		map[string]any{"forwards": []map[string]int{{"hostPort": 7070, "guestPort": 7070}}}))
	require.NoError(t, roots.Paths("broken").Ensure())
	require.NoError(t, os.WriteFile(roots.Paths("broken").DaemonSpec(), []byte("{"), 0o600)) // unreadable: skipped
	running := func(paths Paths) bool { return filepath.Base(paths.Data) != "stopped" }

	ports, err := roots.OtherVMPorts("self", running)
	require.NoError(t, err)
	assert.Equal(t, map[int]bool{2201: true, 3000: true, 8080: true}, ports,
		"not the own ports 2200 and 9999, nor 7070 of the stopped VM's spec")
}
