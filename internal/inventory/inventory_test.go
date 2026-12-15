package inventory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/daemon"
	"github.com/kastl-dev/kastl/internal/egress"
	"github.com/kastl-dev/kastl/internal/sshcfg"
	"github.com/kastl-dev/kastl/internal/state"
	"github.com/kastl-dev/kastl/internal/vm"
)

// fakeImages is an in-memory ImageStore.
type fakeImages struct {
	images  []Image
	removed []string
}

// List implements ImageStore.
func (f *fakeImages) List(context.Context) ([]Image, error) { return f.images, nil }

// Remove implements ImageStore.
func (f *fakeImages) Remove(_ context.Context, refs []string) error {
	f.removed = append(f.removed, refs...)
	return nil
}

// newWorkspace creates a project folder with a config using the given VM name.
func newWorkspace(t *testing.T, name string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, config.Dir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, config.File), []byte("name: "+name+"\n"), 0o644))
	return dir
}

// newVM creates the data directory of a VM bound to workspace (if not empty).
func newVM(t *testing.T, roots state.Roots, name, workspace string) {
	t.Helper()
	paths := roots.Paths(name)
	require.NoError(t, paths.Ensure())
	require.NoError(t, os.WriteFile(paths.RootDisk(), make([]byte, 8192), 0o600))
	if workspace != "" {
		require.NoError(t, paths.BindWorkspace(workspace))
	}
}

func TestScanAndPrune(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	roots := state.Roots{Data: filepath.Join(t.TempDir(), "vms"), Runtime: filepath.Join(t.TempDir(), "run")}

	active := newWorkspace(t, "active")
	renamed := newWorkspace(t, "new-name")
	noConfig := t.TempDir()
	broken := newWorkspace(t, "broken")
	require.NoError(t, os.WriteFile(filepath.Join(broken, config.File), []byte("name: [\n"), 0o644))

	newVM(t, roots, "active", active)
	newVM(t, roots, "gone", filepath.Join(t.TempDir(), "deleted-project"))
	newVM(t, roots, "renamed", renamed)
	newVM(t, roots, "noconfig", noConfig)
	newVM(t, roots, "broken", broken)
	newVM(t, roots, "unbound", "")
	// Only an allocated SSH port, no binding and no disks (e.g. 'kastl ssh-config' before 'kastl start').
	require.NoError(t, roots.Paths("incomplete").Ensure())
	require.NoError(t, os.WriteFile(roots.Paths("incomplete").SSHPortFile(), []byte("2300\n"), 0o600))

	images := &fakeImages{images: []Image{
		{Ref: "localhost/kastl-active:latest", Size: 10, VM: "active"},
		{Ref: "localhost/kastl-gone:latest", Size: 20, VM: "gone"},
		{Ref: "localhost/kastl-gone:base", Size: 30, VM: "gone"},
		{Ref: "localhost/kastl-removed-long-ago:latest", Size: 40, VM: "removed-long-ago"},
	}}

	generated := []byte(sshcfg.GeneratedHeader + "Host x\n")
	sshDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(sshDir, "kastl-gone.conf"), generated, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(sshDir, "kastl-active.conf"), generated, 0o600))
	// Leftover of a VM directory deleted by hand.
	require.NoError(t, os.WriteFile(filepath.Join(sshDir, "kastl-ghost.conf"), generated, 0o600))
	// A user file with a matching name but without the kastl header must never be touched.
	require.NoError(t, os.WriteFile(filepath.Join(sshDir, "kastl-mine.conf"), []byte("Host mine\n"), 0o600))
	// The entry of 'kastl remote add' belongs to no VM and is never an orphan.
	require.NoError(t, os.WriteFile(filepath.Join(sshDir, "kastl-remote@desktop.conf"), generated, 0o600))

	overrideDir := filepath.Join(configHome, "kastl/vms")
	require.NoError(t, os.MkdirAll(overrideDir, 0o700))
	override := func(name string) string { return filepath.Join(overrideDir, name) }
	for _, name := range []string{"active.yaml", "gone.yaml", "ghost.yaml", "ghost.workspace", "lonely.workspace", "not a vm.yaml", "notes.txt"} {
		require.NoError(t, os.WriteFile(override(name), []byte("vm:\n  cpus: 4\n"), 0o600))
	}

	inv, err := Scan(context.Background(), roots, images, filepath.Join(t.TempDir(), "cache"), sshDir)
	require.NoError(t, err)
	assert.Equal(t, []string{filepath.Join(sshDir, "kastl-ghost.conf")}, inv.OrphanSSHConfigs)
	assert.Equal(t, []string{override("ghost.yaml"), override("lonely.workspace")}, inv.OrphanOverrides, "only valid VM IDs without a VM")

	states := make(map[string]State)
	for _, vm := range inv.VMs {
		states[vm.Name] = vm.State
		assert.Positive(t, vm.DiskBytes, vm.Name)
	}
	assert.Equal(t, map[string]State{
		"active":     StateActive,
		"gone":       StateOrphaned,
		"renamed":    StateActive, // Bound to its workspace path; a new config name keeps the VM.
		"noconfig":   StateOrphaned,
		"broken":     StateUnknown,
		"unbound":    StateUnknown, // Has disks: never pruned without a binding.
		"incomplete": StateOrphaned,
	}, states)

	require.Len(t, inv.OrphanImages, 1)
	assert.Equal(t, "localhost/kastl-removed-long-ago:latest", inv.OrphanImages[0].Ref)
	for _, vm := range inv.VMs {
		if vm.Name == "active" {
			require.Len(t, vm.Images, 1)
			assert.Equal(t, "localhost/kastl-active:latest", vm.Images[0].Ref)
		}
	}

	plan := inv.PlanPrune()
	var pruned []string
	for _, vm := range plan.VMs {
		pruned = append(pruned, vm.Name)
	}
	sort.Strings(pruned)
	assert.Equal(t, []string{"gone", "incomplete", "noconfig"}, pruned)
	assert.Empty(t, plan.Skipped)
	assert.ElementsMatch(t, []string{override("gone.yaml"), override("ghost.yaml"), override("lonely.workspace")}, plan.Overrides,
		"overrides of pruned VMs and of VMs that no longer exist")

	skipped, err := plan.Execute(context.Background(), roots, images, sshDir)
	require.NoError(t, err)
	assert.Empty(t, skipped)

	assert.NoDirExists(t, roots.Paths("gone").Data)
	assert.DirExists(t, roots.Paths("active").Data, "active VMs must survive")
	assert.DirExists(t, roots.Paths("broken").Data, "unknown VMs must survive")
	assert.DirExists(t, roots.Paths("unbound").Data, "VMs with disks must survive")
	assert.NoDirExists(t, roots.Paths("incomplete").Data, "incomplete leftovers are removed")
	assert.NoFileExists(t, filepath.Join(sshDir, "kastl-gone.conf"))
	assert.NoFileExists(t, filepath.Join(sshDir, "kastl-ghost.conf"))
	assert.FileExists(t, filepath.Join(sshDir, "kastl-active.conf"))
	assert.FileExists(t, filepath.Join(sshDir, "kastl-mine.conf"), "user files are never removed")
	assert.NoFileExists(t, override("gone.yaml"))
	assert.NoFileExists(t, override("ghost.yaml"))
	assert.NoFileExists(t, override("ghost.workspace"), "with the record of its project")
	assert.NoFileExists(t, override("lonely.workspace"), "a record without override")
	assert.FileExists(t, override("active.yaml"), "overrides of active VMs survive")
	assert.FileExists(t, override("not a vm.yaml"), "files that are not overrides of a VM are left alone")
	assert.FileExists(t, override("notes.txt"))
	assert.ElementsMatch(t, []string{
		"localhost/kastl-gone:latest",
		"localhost/kastl-gone:base",
		"localhost/kastl-removed-long-ago:latest",
	}, images.removed)
}

func TestPlanSkipsRunningVMs(t *testing.T) {
	inv := &Inventory{VMs: []VM{
		{Name: "busy", State: StateOrphaned, PID: 4242},
		{Name: "idle", State: StateOrphaned},
	}}
	plan := inv.PlanPrune()
	require.Len(t, plan.VMs, 1)
	assert.Equal(t, "idle", plan.VMs[0].Name)
	require.Len(t, plan.Skipped, 1)
	assert.Equal(t, "busy", plan.Skipped[0].Name)

	err := RemoveVM(context.Background(), VM{Name: "busy", PID: 1}, &fakeImages{}, t.TempDir())
	assert.Error(t, err, "running VMs must never be removed")
}

func TestRemoveVMKeepsUserSSHConfig(t *testing.T) {
	tests := []struct {
		name       string
		content    string
		wantExists bool
	}{
		{name: "generated", content: sshcfg.GeneratedHeader + "Host kastl-old\n", wantExists: false},
		{name: "user file", content: "Host kastl-old\n  HostName example.org\n", wantExists: true},
		{name: "empty user file", content: "", wantExists: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			roots := state.Roots{Data: filepath.Join(t.TempDir(), "vms"), Runtime: filepath.Join(t.TempDir(), "run")}
			newVM(t, roots, "old", "")
			sshDir := t.TempDir()
			path := filepath.Join(sshDir, "kastl-old.conf")
			require.NoError(t, os.WriteFile(path, []byte(tt.content), 0o600))

			vm := VM{Name: "old", Paths: roots.Paths("old")}
			require.NoError(t, RemoveVM(context.Background(), vm, &fakeImages{}, sshDir))
			assert.NoDirExists(t, vm.Paths.Data)
			if tt.wantExists {
				assert.FileExists(t, path, "user files are never removed")
				return
			}
			assert.NoFileExists(t, path)
		})
	}
}

func TestExecuteRechecksSSHConfigs(t *testing.T) {
	sshDir := t.TempDir()
	generated := filepath.Join(sshDir, "kastl-a.conf")
	replaced := filepath.Join(sshDir, "kastl-b.conf")
	require.NoError(t, os.WriteFile(generated, []byte(sshcfg.GeneratedHeader), 0o600))
	require.NoError(t, os.WriteFile(replaced, []byte("Host kastl-b\n"), 0o600)) // Replaced after Scan.

	plan := Plan{SSHConfigs: []string{generated, replaced, filepath.Join(sshDir, "kastl-gone.conf")}}
	_, err := plan.Execute(context.Background(), state.Roots{}, &fakeImages{}, sshDir)
	require.NoError(t, err)
	assert.NoFileExists(t, generated)
	assert.FileExists(t, replaced)
}

func TestParseImageList(t *testing.T) {
	data := []byte(`[
		{"Names": ["localhost/kastl-a:latest"], "Size": 5, "Labels": {"kastl.vm": "a"}},
		{"Names": ["localhost/kastl-a:base", "localhost/other:1"], "Size": 6, "Labels": {"kastl.vm": "a"}},
		{"Names": ["docker.io/library/alpine:3"], "Size": 7, "Labels": null},
		{"Names": null, "Size": 9},
		{"Names": ["localhost/kastl-host:latest"], "Size": 13, "ReadOnly": true, "Labels": {"kastl.vm": "host"}},
		{"Names": ["localhost/kastl-tools:latest"], "Size": 15},
		{"Names": ["localhost/kastl-b:latest"], "Size": 17, "Labels": {"kastl.vm": "a"}},
		{"Names": ["localhost/app-on-kastl:1"], "Size": ` + strconv.Itoa(19) + `, "Labels": {"kastl.vm": "a"}},
		{"Names": ["localhost/kastl-a:mine", "localhost/kastl-a"], "Size": 21, "Labels": {"kastl.vm": "a"}}
	]`)
	images, err := parseImageList(data)
	require.NoError(t, err)
	// Not kastl's: alpine, kastl-tools (no label), kastl-b and app-on-kastl (label of another
	// repository: built on a VM image or tagged by the user), kastl-a:mine (another tag of
	// the repository, e.g. derived from the VM image) and read-only stores.
	assert.Equal(t, []Image{
		{Ref: "localhost/kastl-a:latest", Size: 5, VM: "a"},
		{Ref: "localhost/kastl-a:base", Size: 6, VM: "a"},
	}, images)

	_, err = parseImageList([]byte("{"))
	assert.Error(t, err)
}

func TestParseProc(t *testing.T) {
	status := "Name:\tcloud-hyperviso\nVmPeak:\t 9000000 kB\nVmRSS:\t  1048576 kB\nThreads:\t12\n"
	assert.Equal(t, int64(1<<30), parseRSS(status))
	assert.Zero(t, parseRSS("Name: x\n"))

	// The command name may contain spaces and parentheses.
	stat := "4242 (cloud hyper(visor)) S 1 4242 4242 0 -1 4194560 100 0 0 0 250 50 0 0 20 0 12 0 1000 0 0"
	assert.Equal(t, uint64(300), parseCPUTicks(stat))
	assert.Zero(t, parseCPUTicks("garbage"))
}

func TestCPUPercent(t *testing.T) {
	t0 := time.Unix(1000, 0)
	prev := Resources{CPUs: 4, CPUTicks: 1000, SampledAt: t0}

	tests := []struct {
		name string
		cur  Resources
		want float64
	}{
		{name: "one of four vCPUs busy", cur: Resources{CPUs: 4, CPUTicks: 1200, SampledAt: t0.Add(2 * time.Second)}, want: 25},
		{name: "idle", cur: Resources{CPUs: 4, CPUTicks: 1000, SampledAt: t0.Add(time.Second)}, want: 0},
		{name: "capped", cur: Resources{CPUs: 1, CPUTicks: 2000, SampledAt: t0.Add(time.Second)}, want: 100},
		{name: "no sample", cur: Resources{CPUs: 4}, want: -1},
		{name: "process restarted", cur: Resources{CPUs: 4, CPUTicks: 10, SampledAt: t0.Add(time.Second)}, want: -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.InDelta(t, tt.want, CPUPercent(prev, tt.cur), 0.01)
		})
	}
}

func TestReadResourcesFromConfig(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	ws := newWorkspace(t, "proj")
	require.NoError(t, os.WriteFile(filepath.Join(ws, config.File), []byte("name: proj\nvm:\n  cpus: 6\n  memory: 12G\n"), 0o644))
	paths := state.Paths{Data: t.TempDir(), Runtime: t.TempDir()}

	res := ReadResources(paths, "proj", ws, false)
	assert.Equal(t, 6, res.CPUs)
	assert.Equal(t, int64(12<<30), res.MemoryBytes)
	assert.Zero(t, res.RSSBytes, "stopped VM has no usage")

	// The local override of the VM wins over the repository config.
	overridePath := filepath.Join(configHome, "kastl/vms/proj.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(overridePath), 0o700))
	require.NoError(t, os.WriteFile(overridePath, []byte("vm:\n  cpus: 12\n"), 0o600))
	res = ReadResources(paths, "proj", ws, false)
	assert.Equal(t, 12, res.CPUs)
	assert.Equal(t, int64(12<<30), res.MemoryBytes, "memory is not overridden")
}

func TestPendingChanges(t *testing.T) {
	tests := []struct {
		name string
		res  Resources
		want []string
	}{
		{name: "unchanged", res: Resources{CPUs: 2, MemoryBytes: 4 << 30, ConfiguredCPUs: 2, ConfiguredMemoryBytes: 4 << 30}},
		{
			name: "changed",
			res:  Resources{CPUs: 2, MemoryBytes: 4 << 30, ConfiguredCPUs: 8, ConfiguredMemoryBytes: 1536 << 20},
			want: []string{"cpus 2 → 8", "memory 4G → 1536M"},
		},
		{
			name: "nested enabled",
			res:  Resources{CPUs: 2, ConfiguredCPUs: 2, ConfiguredNested: true},
			want: []string{"nested off → on"},
		},
		{name: "config unknown", res: Resources{CPUs: 2, MemoryBytes: 4 << 30, Nested: true}},
		{name: "running values unknown", res: Resources{ConfiguredCPUs: 8, ConfiguredMemoryBytes: 1 << 30}},
		{
			name: "mounts and data disk",
			res: Resources{
				CPUs: 2, ConfiguredCPUs: 2, MountsKnown: true, Mounts: []string{"bin -> bin (rw)"}, ConfiguredMounts: []string{"bin -> bin (rw)", "/srv -> /srv (ro)"},
				DataDiskBytes: 4 << 30, ConfiguredDataDiskBytes: 5 << 30,
			},
			want: []string{"mounts", "dataDisk 4G → 5G"},
		},
		{name: "mounts unknown", res: Resources{CPUs: 2, ConfiguredCPUs: 2, ConfiguredMounts: []string{"bin -> bin (rw)"}}},
		{name: "data disk never shrinks", res: Resources{CPUs: 2, ConfiguredCPUs: 2, DataDiskBytes: 5 << 30, ConfiguredDataDiskBytes: 4 << 30}},
		{
			name: "allowPrivate changed",
			res:  Resources{AllowPrivateKnown: true, ConfiguredAllowPrivate: []netip.Prefix{netip.MustParsePrefix("100.64.12.34/32")}},
			want: []string{"allowPrivate"},
		},
		{name: "allowPrivate unchanged", res: Resources{AllowPrivateKnown: true, AllowPrivate: []netip.Prefix{}}},
		{
			name: "allowPrivate host added",
			res:  Resources{AllowPrivateKnown: true, ConfiguredAllowHosts: []string{"git.intern"}},
			want: []string{"allowPrivate"},
		},
		{
			name: "allowPrivate hosts unchanged, also unresolved ones",
			res: Resources{AllowPrivateKnown: true, ConfiguredAllowHosts: []string{"b.intern", "a.intern"},
				AllowHosts: map[string][]netip.Addr{"a.intern": {netip.MustParseAddr("100.92.1.5")}, "b.intern": {}}},
		},
		{
			name: "gpu assigned",
			res:  Resources{GPUsKnown: true, ConfiguredGPUs: []string{"0000:02:00.0"}},
			want: []string{"gpus none → 0000:02:00.0"},
		},
		{
			name: "gpu removed",
			res:  Resources{GPUsKnown: true, GPUs: []string{"0000:02:00.0"}},
			want: []string{"gpus 0000:02:00.0 → none"},
		},
		{name: "gpus unchanged", res: Resources{GPUsKnown: true, GPUs: []string{"0000:02:00.0"}, ConfiguredGPUs: []string{"0000:02:00.0"}}},
		{name: "gpus unknown", res: Resources{ConfiguredGPUs: []string{"0000:02:00.0"}}},
		{
			name: "automatic gpu picked",
			res:  Resources{GPUsKnown: true, GPUNeeded: true, GPUs: []string{"0000:02:00.0"}},
		},
		{
			name: "automatic gpu, running without",
			res:  Resources{GPUsKnown: true, GPUNeeded: true},
			want: []string{"gpus none → automatic"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.res.PendingChanges())
		})
	}
	assert.Equal(t, "1000", sizeString(1000))
}

func TestScanReportsOverride(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	write := func(name, content string) {
		path := filepath.Join(configHome, "kastl/vms", name+".yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}

	tests := []struct {
		name        string
		override    string
		wantSummary []string
		wantErr     bool
	}{
		{name: "none"},
		{name: "resources", override: "vm:\n  cpus: 8\n  memory: 16G\n", wantSummary: []string{"cpus 8", "memory 16G"}},
		{name: "unknown key", override: "build:\n  context: ..\n", wantErr: true},
		{name: "conflicts with the project", override: "network:\n  forwardPorts: [22]\n", wantErr: true},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name := fmt.Sprintf("vm%d", i)
			if tt.override != "" {
				write(name, tt.override)
			}
			summary, path, err := scanOverride(name, newWorkspace(t, name), StateActive)
			assert.Equal(t, filepath.Join(configHome, "kastl/vms", name+".yaml"), path)
			assert.Equal(t, tt.wantSummary, summary)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestScanKeepsBrokenVM(t *testing.T) {
	roots := state.Roots{Data: filepath.Join(t.TempDir(), "vms"), Runtime: filepath.Join(t.TempDir(), "run")}
	newVM(t, roots, "ok", newWorkspace(t, "ok"))
	newVM(t, roots, "broken", filepath.Join(t.TempDir(), "deleted-project"))
	// An unreadable PID file (here: a directory) makes the scan of this VM fail.
	require.NoError(t, os.MkdirAll(roots.Paths("broken").PIDFile(), 0o755))

	images := &fakeImages{images: []Image{{Ref: "localhost/kastl-broken:latest", Size: 1, VM: "broken"}}}
	inv, err := Scan(context.Background(), roots, images, filepath.Join(t.TempDir(), "cache"), t.TempDir())
	require.NoError(t, err)
	require.Len(t, inv.VMs, 2)
	assert.Empty(t, inv.OrphanImages, "images of a broken VM are not orphaned")

	byName := make(map[string]VM)
	for _, vm := range inv.VMs {
		byName[vm.Name] = vm
	}
	assert.NoError(t, byName["ok"].Err)
	assert.Equal(t, StateActive, byName["ok"].State)
	assert.Error(t, byName["broken"].Err)
	assert.Equal(t, StateUnknown, byName["broken"].State, "a broken VM must never be pruned")
	assert.Contains(t, byName["broken"].Reason, "scan failed")
	assert.Empty(t, inv.PlanPrune().VMs)
}

func TestImagesOf(t *testing.T) {
	images := []Image{
		{Ref: "localhost/kastl-proj:latest", VM: "proj"},
		{Ref: "localhost/kastl-proj:base", VM: "proj"},
		{Ref: "localhost/kastl-proj-base:latest", VM: "proj-base"},
		{Ref: "localhost/kastl-other:latest", VM: "other"},
	}
	assert.Equal(t, []string{"localhost/kastl-proj:latest", "localhost/kastl-proj:base"}, ImagesOf(images, "proj"))
	assert.Equal(t, []string{"localhost/kastl-proj-base:latest"}, ImagesOf(images, "proj-base"))
	assert.Empty(t, ImagesOf(images, "missing"))
}

func TestPlanDestroy(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	overrideDir := filepath.Join(configHome, "kastl/vms")
	require.NoError(t, os.MkdirAll(overrideDir, 0o700))
	goneOverride := filepath.Join(overrideDir, "gone.yaml")
	require.NoError(t, os.WriteFile(goneOverride, []byte("vm:\n  cpus: 4\n"), 0o600))

	inv := &Inventory{VMs: []VM{
		{Name: "active", State: StateActive, Workspace: "/src/active"},
		{Name: "gone", State: StateOrphaned, OverridePath: goneOverride},
		{Name: "unbound", State: StateUnknown},
		{Name: "busy", State: StateOrphaned, PID: 4242},
		{Name: "stray", State: StateOrphaned, StrayVMMPID: 4343},
		{Name: "broken", State: StateUnknown, Err: fmt.Errorf("permission denied")},
	}}
	tests := []struct {
		name          string
		vm            string
		wantErr       string
		wantOverrides []string
	}{
		{name: "orphaned", vm: "gone", wantOverrides: []string{goneOverride}},
		{name: "without binding", vm: "unbound"},
		{name: "active project", vm: "active", wantErr: "belongs to project /src/active"},
		{name: "running", vm: "busy", wantErr: "is running"},
		{name: "stray cloud-hypervisor", vm: "stray", wantErr: "pid 4343"},
		{name: "scan failed", vm: "broken", wantErr: "could not be checked"},
		{name: "unknown", vm: "nope", wantErr: "not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan, err := inv.PlanDestroy(tt.vm)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.True(t, plan.Empty())
				return
			}
			require.NoError(t, err)
			require.Len(t, plan.VMs, 1)
			assert.Equal(t, tt.vm, plan.VMs[0].Name)
			assert.Equal(t, tt.wantOverrides, plan.Overrides)
			assert.Empty(t, plan.Images, "only the images of the VM (in plan.VMs)")
		})
	}
}

func TestScanUnmountedWorkspaceIsNotOrphaned(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	roots := state.Roots{Data: filepath.Join(t.TempDir(), "vms"), Runtime: filepath.Join(t.TempDir(), "run")}
	newVM(t, roots, "usb", "")
	paths := roots.Paths("usb")
	// Bound to a project on a drive that is not mounted now.
	require.NoError(t, os.WriteFile(paths.WorkspaceFile(), []byte("/kastl-e2e-usb/proj\n"), 0o600))
	require.NoError(t, os.WriteFile(paths.WorkspaceMountFile(), []byte("/kastl-e2e-usb\n"), 0o600))

	inv, err := Scan(context.Background(), roots, &fakeImages{}, filepath.Join(t.TempDir(), "cache"), t.TempDir())
	require.NoError(t, err)
	require.Len(t, inv.VMs, 1)
	assert.Equal(t, StateUnknown, inv.VMs[0].State)
	assert.Equal(t, "workspace not reachable (/kastl-e2e-usb not mounted?)", inv.VMs[0].Reason)
	assert.True(t, inv.PlanPrune().Empty(), "never pruned")
	_, err = inv.PlanDestroy("usb")
	assert.NoError(t, err, "destroyed by ID")
}

// TestScanExistingWorkspaceWithoutConfigBelowRemovableRoot covers a workspace below /mnt
// (a usual mount root for drives) that exists but has no config: without a recorded mount
// point it is orphaned, the guess by mount root only applies to a missing workspace.
func TestScanExistingWorkspaceWithoutConfigBelowRemovableRoot(t *testing.T) {
	_, err := os.Stat(filepath.Join("/mnt", config.File))
	if !errors.Is(err, os.ErrNotExist) {
		t.Skipf("/mnt must exist without %s: %v", config.File, err)
	}
	info, err := os.Stat("/mnt")
	if err != nil || !info.IsDir() {
		t.Skip("no /mnt directory")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	roots := state.Roots{Data: filepath.Join(t.TempDir(), "vms"), Runtime: filepath.Join(t.TempDir(), "run")}
	newVM(t, roots, "stick", "")
	paths := roots.Paths("stick")
	require.NoError(t, os.WriteFile(paths.WorkspaceFile(), []byte("/mnt\n"), 0o600))

	inv, err := Scan(context.Background(), roots, &fakeImages{}, filepath.Join(t.TempDir(), "cache"), t.TempDir())
	require.NoError(t, err)
	require.Len(t, inv.VMs, 1)
	assert.Equal(t, StateOrphaned, inv.VMs[0].State)
	assert.Equal(t, "workspace has no "+config.File, inv.VMs[0].Reason)
}

func TestExecuteSkipsBusyAndChangedVMs(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	roots := state.Roots{Data: filepath.Join(t.TempDir(), "vms"), Runtime: filepath.Join(t.TempDir(), "run")}
	for _, name := range []string{"busy", "back", "gone"} {
		newVM(t, roots, name, filepath.Join(t.TempDir(), "deleted-"+name))
	}
	overrideDir := filepath.Join(configHome, "kastl/vms")
	require.NoError(t, os.MkdirAll(overrideDir, 0o700))
	for _, name := range []string{"busy", "back", "gone"} {
		require.NoError(t, os.WriteFile(filepath.Join(overrideDir, name+".yaml"), []byte("vm:\n  cpus: 4\n"), 0o600))
	}

	inv, err := Scan(context.Background(), roots, &fakeImages{}, filepath.Join(t.TempDir(), "cache"), t.TempDir())
	require.NoError(t, err)
	plan := inv.PlanPrune()
	require.Len(t, plan.VMs, 3)

	// Another kastl command operates on busy; the project of back is there again.
	lock, err := roots.Paths("busy").LockVM()
	require.NoError(t, err)
	defer func() { require.NoError(t, lock.Release()) }()
	back, err := roots.Paths("back").Workspace()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(back, config.Dir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(back, config.File), []byte("name: back\n"), 0o644))

	skipped, err := plan.Execute(context.Background(), roots, &fakeImages{}, t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, []Skipped{
		{Name: "back", Reason: "it changed meanwhile (now active)"},
		{Name: "busy", Reason: "another kastl command is operating on it"},
	}, skipped)
	assert.DirExists(t, roots.Paths("busy").Data)
	assert.DirExists(t, roots.Paths("back").Data)
	assert.NoDirExists(t, roots.Paths("gone").Data)
	assert.FileExists(t, filepath.Join(overrideDir, "busy.yaml"), "kept with its VM")
	assert.FileExists(t, filepath.Join(overrideDir, "back.yaml"), "kept with its VM")
	assert.NoFileExists(t, filepath.Join(overrideDir, "gone.yaml"))
}

func TestReadResourcesPendingMountsAndDataDisk(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	ws := newWorkspace(t, "proj")
	require.NoError(t, os.WriteFile(filepath.Join(ws, config.File), []byte("name: proj\nmounts:\n  - {source: bin, target: bin}\n"), 0o644))
	paths := state.Paths{Data: t.TempDir(), Runtime: t.TempDir()}
	require.NoError(t, os.WriteFile(paths.DataDisk(), nil, 0o600))
	require.NoError(t, os.Truncate(paths.DataDisk(), 4<<30))
	writeSpec := func(mounts []string) {
		require.NoError(t, state.WriteJSON(paths.DaemonSpec(), daemon.Spec{VM: vm.Spec{CPUs: 2, PasstSocket: "/p.sock"}, Mounts: mounts}))
	}

	// Started with the configured mounts: nothing pending.
	writeSpec([]string{"bin -> bin (ro)"})
	assert.Empty(t, ReadResources(paths, "proj", ws, true).PendingChanges())

	// The local override adds a mount and grows the data disk.
	overridePath := filepath.Join(configHome, "kastl/vms/proj.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(overridePath), 0o700))
	require.NoError(t, os.WriteFile(overridePath, []byte("vm:\n  cpus: 2\n  dataDisk: 5G\nmounts:\n  - {source: /srv, target: /srv}\n"), 0o600))
	assert.Equal(t, []string{"mounts", "dataDisk 4G → 5G"}, ReadResources(paths, "proj", ws, true).PendingChanges())
	assert.Empty(t, ReadResources(paths, "proj", ws, false).PendingChanges(), "a stopped VM has nothing pending")
}

func TestReadResourcesDataDiskGrowth(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	ws := newWorkspace(t, "proj")
	writeConfig := func(dataDisk string) {
		require.NoError(t, os.WriteFile(filepath.Join(ws, config.File), []byte("name: proj\nvm:\n  dataDisk: "+dataDisk+"\n"), 0o644))
	}
	paths := state.Paths{Data: t.TempDir(), Runtime: t.TempDir()}

	writeConfig("10G")
	res := ReadResources(paths, "proj", ws, false)
	assert.Zero(t, res.DataDiskGrowTo, "no data disk yet: created with vm.dataDisk")

	require.NoError(t, os.WriteFile(paths.DataDisk(), nil, 0o600))
	require.NoError(t, os.Truncate(paths.DataDisk(), 1<<30))
	for _, running := range []bool{false, true} {
		res = ReadResources(paths, "proj", ws, running)
		assert.Equal(t, int64(1<<30), res.DataDiskGrowFrom)
		assert.Equal(t, int64(10<<30), res.DataDiskGrowTo)
		assert.Empty(t, res.PendingChanges(), "not applied by a restart on its own")
	}

	writeConfig("1G")
	assert.Zero(t, ReadResources(paths, "proj", ws, false).DataDiskGrowTo, "not larger")

	// vm.dataDisk of the local override decides without a confirmation.
	writeConfig("10G")
	overridePath := filepath.Join(configHome, "kastl/vms/proj.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(overridePath), 0o700))
	require.NoError(t, os.WriteFile(overridePath, []byte("vm:\n  dataDisk: 2G\n"), 0o600))
	require.NoError(t, config.BindOverride("proj", ws))
	assert.Zero(t, ReadResources(paths, "proj", ws, false).DataDiskGrowTo)
}

func TestReadResourcesPendingNetworkFilter(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	ws := newWorkspace(t, "proj")
	paths := state.Paths{Data: t.TempDir(), Runtime: t.TempDir()}
	writeSpec := func(spec daemon.Spec) {
		spec.VM.CPUs = 2
		require.NoError(t, state.WriteJSON(paths.DaemonSpec(), spec))
	}
	allowed := []netip.Prefix{netip.MustParsePrefix("100.64.12.34/32")}

	writeSpec(daemon.Spec{VM: vm.Spec{PasstSocket: "/p.sock"}})
	assert.Empty(t, ReadResources(paths, "proj", ws, true).PendingChanges())

	// The local override allows a private address.
	overridePath := filepath.Join(configHome, "kastl/vms/proj.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(overridePath), 0o700))
	require.NoError(t, os.WriteFile(overridePath, []byte("network:\n  allowPrivate: [100.64.12.34]\n"), 0o600))
	assert.Equal(t, []string{"allowPrivate"}, ReadResources(paths, "proj", ws, true).PendingChanges())
	writeSpec(daemon.Spec{VM: vm.Spec{PasstSocket: "/p.sock"}, AllowPrivate: allowed})
	assert.Empty(t, ReadResources(paths, "proj", ws, true).PendingChanges())

	// A host name is added: the running VM does not know it yet.
	require.NoError(t, os.WriteFile(overridePath, []byte("network:\n  allowPrivate: [100.64.12.34, git.intern]\n"), 0o600))
	assert.Equal(t, []string{"allowPrivate"}, ReadResources(paths, "proj", ws, true).PendingChanges())
	writeSpec(daemon.Spec{VM: vm.Spec{PasstSocket: "/p.sock"}, AllowPrivate: allowed,
		AllowHosts: map[string][]netip.Addr{"git.intern": {netip.MustParseAddr("100.92.1.5")}}})
	res := ReadResources(paths, "proj", ws, true)
	assert.Empty(t, res.PendingChanges())
	assert.Equal(t, map[string][]netip.Addr{"git.intern": {netip.MustParseAddr("100.92.1.5")}}, res.AllowHosts)

	// Without internet there is nothing to filter; the config turns it on with a restart.
	writeSpec(daemon.Spec{})
	assert.Equal(t, []string{"internet"}, ReadResources(paths, "proj", ws, true).PendingChanges())
}

func TestReadResourcesGPUs(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	ws := newWorkspace(t, "proj")
	require.NoError(t, os.WriteFile(filepath.Join(ws, config.File), []byte("name: proj\nvm:\n  gpu: true\n"), 0o644))
	paths := state.Paths{Data: t.TempDir(), Runtime: t.TempDir()}

	// Needed, none assigned.
	res := ReadResources(paths, "proj", ws, false)
	assert.True(t, res.GPUNeeded)
	assert.Empty(t, res.GPUs)

	overridePath := filepath.Join(configHome, "kastl/vms/proj.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(overridePath), 0o700))
	require.NoError(t, os.WriteFile(overridePath, []byte("vm:\n  gpus: [\"02:00.0\"]\n"), 0o600))
	res = ReadResources(paths, "proj", ws, false)
	assert.Equal(t, []string{"0000:02:00.0"}, res.GPUs, "a stopped VM shows the assigned GPU")
	assert.Empty(t, res.PendingChanges())

	// Running without a GPU (started before the assignment): restart pending.
	require.NoError(t, state.WriteJSON(paths.DaemonSpec(), daemon.Spec{VM: vm.Spec{CPUs: 2, PasstSocket: "/run/passt.sock"}}))
	res = ReadResources(paths, "proj", ws, true)
	assert.Empty(t, res.GPUs, "the running VM has none")
	assert.Equal(t, []string{"gpus none → 0000:02:00.0"}, res.PendingChanges())

	require.NoError(t, state.WriteJSON(paths.DaemonSpec(), daemon.Spec{VM: vm.Spec{CPUs: 2, GPUs: []string{"0000:02:00.0"}, PasstSocket: "/run/passt.sock"}}))
	res = ReadResources(paths, "proj", ws, true)
	assert.Equal(t, []string{"0000:02:00.0"}, res.GPUs)
	assert.Empty(t, res.PendingChanges())
}

// TestScanUnmountedWorkspaceMountPoint covers a workspace that is the mount point of a drive
// itself: unmounted, its empty directory is left, without the config.
func TestScanUnmountedWorkspaceMountPoint(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	roots := state.Roots{Data: filepath.Join(t.TempDir(), "vms"), Runtime: filepath.Join(t.TempDir(), "run")}
	workspace := t.TempDir() // Not a mount point.
	newVM(t, roots, "drive", workspace)
	require.NoError(t, os.WriteFile(roots.Paths("drive").WorkspaceMountFile(), []byte(workspace+"\n"), 0o600))

	inv, err := Scan(context.Background(), roots, &fakeImages{}, filepath.Join(t.TempDir(), "cache"), t.TempDir())
	require.NoError(t, err)
	require.Len(t, inv.VMs, 1)
	assert.Equal(t, StateUnknown, inv.VMs[0].State)
	assert.Equal(t, "workspace not reachable ("+workspace+" not mounted?)", inv.VMs[0].Reason)
	assert.True(t, inv.PlanPrune().Empty(), "never pruned")

	// Recorded on the filesystem that is still mounted: the config is really gone.
	require.NoError(t, os.WriteFile(roots.Paths("drive").WorkspaceMountFile(), []byte("/\n"), 0o600))
	inv, err = Scan(context.Background(), roots, &fakeImages{}, filepath.Join(t.TempDir(), "cache"), t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, StateOrphaned, inv.VMs[0].State)
}

func TestExecuteRechecksOrphanOverrides(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	roots := state.Roots{Data: filepath.Join(t.TempDir(), "vms"), Runtime: filepath.Join(t.TempDir(), "run")}
	overrideDir := filepath.Join(configHome, "kastl/vms")
	require.NoError(t, os.MkdirAll(overrideDir, 0o700))
	for _, file := range []string{"claimed.yaml", "claimed.workspace", "ghost.yaml", "ghost.workspace", "lonely.workspace"} {
		require.NoError(t, os.WriteFile(filepath.Join(overrideDir, file), []byte("vm:\n  cpus: 4\n"), 0o600))
	}

	inv, err := Scan(context.Background(), roots, &fakeImages{}, filepath.Join(t.TempDir(), "cache"), t.TempDir())
	require.NoError(t, err)
	plan := inv.PlanPrune()
	require.Len(t, plan.Overrides, 3)

	// A project claims the ID claimed after the plan.
	_, err = roots.ClaimID("claimed", t.TempDir())
	require.NoError(t, err)

	skipped, err := plan.Execute(context.Background(), roots, &fakeImages{}, t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, []Skipped{{Name: "claimed", Reason: "its local override belongs to a VM of that ID again"}}, skipped)
	assert.FileExists(t, filepath.Join(overrideDir, "claimed.yaml"))
	assert.FileExists(t, filepath.Join(overrideDir, "claimed.workspace"))
	assert.NoFileExists(t, filepath.Join(overrideDir, "ghost.yaml"))
	assert.NoFileExists(t, filepath.Join(overrideDir, "ghost.workspace"))
	assert.NoFileExists(t, filepath.Join(overrideDir, "lonely.workspace"))
}

// A VM ID may end in the extension of the owner record: the files of "demo.workspace" are
// not those of the VM "demo".
func TestExecuteOrphanOverrideOfIDWithExtension(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	roots := state.Roots{Data: filepath.Join(t.TempDir(), "vms"), Runtime: filepath.Join(t.TempDir(), "run")}
	overrideDir := filepath.Join(configHome, "kastl/vms")
	require.NoError(t, os.MkdirAll(overrideDir, 0o700))
	files := []string{"demo.yaml", "demo.workspace", "demo.workspace.yaml", "demo.workspace.workspace"}
	for _, file := range files {
		require.NoError(t, os.WriteFile(filepath.Join(overrideDir, file), []byte("vm:\n  cpus: 4\n"), 0o600))
	}
	require.NoError(t, config.ValidateName("demo.workspace"))

	// Only the VM "demo.workspace" is gone: its override pair is planned.
	plan := Plan{Overrides: []string{filepath.Join(overrideDir, "demo.workspace.yaml")}}
	skipped, err := plan.Execute(context.Background(), roots, &fakeImages{}, t.TempDir())
	require.NoError(t, err)
	assert.Empty(t, skipped)
	assert.NoFileExists(t, filepath.Join(overrideDir, "demo.workspace.yaml"))
	assert.NoFileExists(t, filepath.Join(overrideDir, "demo.workspace.workspace"))
	assert.FileExists(t, filepath.Join(overrideDir, "demo.yaml"), "the override of the VM demo stays")
	assert.FileExists(t, filepath.Join(overrideDir, "demo.workspace"), "and the record of its project")
}

func TestEgressSettingsPending(t *testing.T) {
	effective := func(override string) *config.Config {
		cfg, err := config.Parse([]byte("name: demo\n"))
		require.NoError(t, err)
		parsed, err := config.ParseOverride([]byte(override))
		require.NoError(t, err)
		cfg, err = parsed.Apply(cfg)
		require.NoError(t, err)
		return cfg
	}
	// The daemon spec as kastl start writes it and kastl status reads it back.
	started := func(cfg *config.Config) daemon.Spec {
		spec := daemon.Spec{HostPorts: cfg.Network.HostPorts}
		if cfg.ProxyMode() {
			spec.Egress = &egress.Spec{Hosts: cfg.Network.InternetHosts}
			for _, credential := range cfg.Credentials {
				spec.Egress.Credentials = append(spec.Egress.Credentials, egress.CredentialFromConfig(credential))
				source, ok := daemon.CredentialSourceFromConfig(credential)
				if ok {
					spec.Credentials = append(spec.Credentials, source)
				}
			}
		} else if cfg.Network.InternetEnabled() {
			spec.VM.PasstSocket = "/run/passt.sock"
		}
		data, err := json.Marshal(spec)
		require.NoError(t, err)
		var read daemon.Spec
		require.NoError(t, json.Unmarshal(data, &read))
		return read
	}
	pending := func(running, configured *config.Config) []string {
		return Resources{
			Egress: runningEgress(started(running)), ConfiguredEgress: configuredEgress(configured), EgressKnown: true,
		}.PendingChanges()
	}

	plain := effective("vm:\n  cpus: 2\n")
	full := effective("network:\n  internet: [github.com]\n  hostPorts: [11434]\n" +
		"credentials:\n  gh:\n    service: github\n  claude:\n    service: claude\n")
	assert.Empty(t, pending(plain, plain))
	assert.Empty(t, pending(full, full))
	assert.Equal(t, []string{"internet", "credentials", "hostPorts"}, pending(plain, full))
	assert.Equal(t, []string{"credentials"}, pending(full, effective(
		"network:\n  internet: [github.com]\n  hostPorts: [11434]\n"+
			"credentials:\n  gh:\n    service: github\n    refresh: 5m\n  claude:\n    service: claude\n")))
	assert.Equal(t, []string{"internet"}, pending(plain, effective("network:\n  internet: false\n")))
}
