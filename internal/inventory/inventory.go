// Package inventory gives an overview of all kastl VMs on the host and removes orphaned ones.
package inventory

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/daemon"
	"github.com/kastl-dev/kastl/internal/sshcfg"
	"github.com/kastl-dev/kastl/internal/state"
)

// State describes whether a VM still belongs to an existing project.
type State string

const (
	// StateActive means the bound workspace exists and its config uses this VM name.
	StateActive State = "active"
	// StateOrphaned means the workspace is gone or no longer uses this VM name.
	StateOrphaned State = "orphaned"
	// StateUnknown means the workspace could not be checked (no binding or broken config).
	StateUnknown State = "unknown"
)

// VM is a kastl VM found on the host.
type VM struct {
	Name      string
	Paths     state.Paths
	Workspace string
	State     State
	// Reason explains the state if it is not active.
	Reason string
	// PID of the running daemon, 0 if stopped.
	PID int
	// SetupPending is set for a running VM whose 'kastl start' did not finish (interrupted
	// or failed after the boot): 'kastl start' completes SSH, repository copy and run.onStart.
	SetupPending bool
	// Crashed is set for a stopped VM whose daemon ended without cleaning up its runtime
	// directory (crashed or killed); its daemon log tells why.
	Crashed bool
	// StrayVMMPID is the PID of a cloud-hypervisor of this VM that still runs although its
	// daemon is gone (0 if none). It still holds the disks: such a VM is never pruned.
	StrayVMMPID int
	// DiskBytes is the allocated size of the data directory (disks are sparse).
	DiskBytes int64
	// Images are the container images built for this VM.
	Images []Image
	// Resources are the configured and used CPU and memory.
	Resources Resources
	// Override summarizes the local override of the VM (see config.Override), empty if none.
	Override []string
	// OverridePath is where the local override of the VM is (or would be) stored.
	OverridePath string
	// OverrideErr is set if the local override is invalid.
	OverrideErr error
	// Err is set if the VM could not be scanned completely. Such a VM has StateUnknown
	// (it is never pruned) and its other fields may be incomplete.
	Err error
}

// Running reports whether the VM is running.
func (v VM) Running() bool { return v.PID != 0 }

// Inventory is an overview of all kastl VMs, images and caches.
type Inventory struct {
	// Roots are the state directories the inventory was scanned from.
	Roots state.Roots
	VMs   []VM
	// OrphanImages are kastl images without a VM directory.
	OrphanImages []Image
	// CacheDir holds the extracted embedded assets.
	CacheDir   string
	CacheBytes int64
	// OrphanSSHConfigs are kastl-generated SSH host files without a VM.
	OrphanSSHConfigs []string
	// OrphanOverrides are local override files (see config.Override) without a VM.
	OrphanOverrides []string
}

// Scan collects the inventory.
func Scan(ctx context.Context, roots state.Roots, images ImageStore, cacheDir, sshConfigDir string) (*Inventory, error) {
	names, err := roots.Names()
	if err != nil {
		return nil, err
	}

	all, err := images.List(ctx)
	if err != nil {
		return nil, err
	}

	inv := &Inventory{Roots: roots, CacheDir: cacheDir}
	index := make(map[string]int, len(names))
	for _, name := range names {
		// A single broken VM must not hide all others: keep it with the error as reason.
		// Its images are still assigned below, so they never count as orphaned.
		vm, err := scanVM(roots.Paths(name), name)
		if err != nil {
			vm.Err = err
			vm.State, vm.Reason = StateUnknown, fmt.Sprintf("scan failed: %v", err)
		}
		index[name] = len(inv.VMs)
		inv.VMs = append(inv.VMs, vm)
	}

	for _, img := range all {
		i, ok := index[img.VM]
		if !ok {
			inv.OrphanImages = append(inv.OrphanImages, img)
			continue
		}
		inv.VMs[i].Images = append(inv.VMs[i].Images, img)
	}
	sort.Slice(inv.OrphanImages, func(i, j int) bool { return inv.OrphanImages[i].Ref < inv.OrphanImages[j].Ref })

	inv.CacheBytes, err = allocatedBytes(cacheDir)
	if err != nil {
		return nil, err
	}

	known := make(map[string]bool, len(names))
	for _, name := range names {
		known[name] = true
	}
	inv.OrphanSSHConfigs, err = orphanSSHConfigs(sshConfigDir, known)
	if err != nil {
		return nil, err
	}
	overrideDir, err := config.OverrideDir()
	if err != nil {
		return nil, err
	}
	inv.OrphanOverrides, err = orphanOverrides(overrideDir, known)
	if err != nil {
		return nil, err
	}
	return inv, nil
}

// orphanOverrides returns the local override files in dir whose VM no longer exists.
// Files whose name is not a valid VM ID were not written for a VM and are left alone.
func orphanOverrides(dir string, known map[string]bool) ([]string, error) {
	var orphans []string
	for _, ext := range []string{config.OverrideExt, config.OverrideOwnerExt} {
		matches, err := filepath.Glob(filepath.Join(dir, "*"+ext))
		if err != nil {
			return nil, fmt.Errorf("list local overrides: %w", err)
		}
		for _, path := range matches {
			name := strings.TrimSuffix(filepath.Base(path), ext)
			if known[name] || config.ValidateName(name) != nil {
				continue
			}
			if ext == config.OverrideOwnerExt && fileExists(filepath.Join(dir, name+config.OverrideExt)) {
				continue // Listed with its override.
			}
			orphans = append(orphans, path)
		}
	}
	return orphans, nil
}

// scanVM collects the information of a single VM.
func scanVM(paths state.Paths, name string) (VM, error) {
	vm := VM{Name: name, Paths: paths}

	var err error
	vm.PID, err = daemon.RunningPID(paths.PIDFile())
	if err != nil {
		return vm, err
	}
	if vm.PID == 0 {
		vm.PID, vm.Crashed, vm.StrayVMMPID, err = scanLeftovers(paths)
		if err != nil {
			return vm, err
		}
	}
	vm.SetupPending = vm.PID != 0 && !paths.SetupDone(vm.PID)

	vm.DiskBytes, err = allocatedBytes(paths.Data)
	if err != nil {
		return vm, err
	}

	vm.Workspace, err = paths.Workspace()
	if err != nil {
		return vm, err
	}
	vm.State, vm.Reason = classify(paths, vm.Workspace)
	if vm.Workspace == "" && !hasDisks(paths) {
		// Leftover without workspace binding and disks (e.g. only an allocated SSH port,
		// or a runtime directory): build/up bind before creating disks, so this is never a
		// real VM.
		vm.State, vm.Reason = StateOrphaned, "incomplete (never built or started)"
		if !dirExists(paths.Data) {
			vm.Reason = "only runtime files left (no data directory)"
		}
	}
	vm.Resources = ReadResources(paths, name, vm.Workspace, vm.Running())
	vm.Override, vm.OverridePath, vm.OverrideErr = scanOverride(name, vm.Workspace, vm.State)
	return vm, nil
}

// scanOverride returns the summary, path and error of the local override of a VM. With an
// active workspace the override is also checked against the repository config (e.g. port
// conflicts), as 'kastl start' would do.
func scanOverride(name, workspace string, st State) ([]string, string, error) {
	if workspace != "" && st == StateActive {
		_, override, path, err := config.LoadEffective(workspace, name)
		if err != nil || override == nil {
			return nil, path, err
		}
		return override.Summary(), path, nil
	}
	override, path, err := config.LoadOverride(name)
	if err != nil || override == nil {
		return nil, path, err
	}
	return override.Summary(), path, nil
}

// dirExists reports whether dir exists. Errors other than "not found" count as existing.
func dirExists(dir string) bool {
	_, err := os.Stat(dir)
	return !errors.Is(err, os.ErrNotExist)
}

// hasDisks reports whether the VM has a root or data disk.
func hasDisks(paths state.Paths) bool {
	for _, disk := range []string{paths.RootDisk(), paths.DataDisk()} {
		_, err := os.Stat(disk)
		if err == nil {
			return true
		}
	}
	return false
}

// classify determines whether the workspace still uses the VM. VMs are bound to their
// workspace path (see state.ResolveID), so a changed config name keeps the VM. It is
// conservative: only a missing workspace or a missing config counts as orphaned, and a
// workspace on a filesystem that is not mounted (an unmounted drive) is not missing, also
// if the workspace is the recorded mount point itself and only its empty directory is left.
func classify(paths state.Paths, workspace string) (State, string) {
	if workspace == "" {
		return StateUnknown, "no workspace recorded"
	}

	_, err := os.Stat(workspace)
	if errors.Is(err, os.ErrNotExist) {
		mount, unmounted, err := paths.WorkspaceUnmounted(workspace)
		if err != nil {
			return StateUnknown, fmt.Sprintf("workspace not accessible: %v", err)
		}
		if unmounted {
			return StateUnknown, fmt.Sprintf("workspace not reachable (%s not mounted?)", mount)
		}
		return StateOrphaned, "workspace no longer exists"
	}
	if err != nil {
		return StateUnknown, fmt.Sprintf("workspace not accessible: %v", err)
	}

	_, err = os.Stat(filepath.Join(workspace, config.File))
	if errors.Is(err, os.ErrNotExist) {
		// The workspace itself may be the recorded mount point of an unmounted drive: its
		// empty directory stays behind. Only a record counts here: below /media, /mnt and
		// /run/media an existing workspace without a config would otherwise never be pruned.
		_, err := os.Stat(paths.WorkspaceMountFile())
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return StateUnknown, fmt.Sprintf("workspace not accessible: %v", err)
		}
		if err == nil {
			mount, unmounted, err := paths.WorkspaceUnmounted(workspace)
			if err != nil {
				return StateUnknown, fmt.Sprintf("workspace not accessible: %v", err)
			}
			if unmounted {
				return StateUnknown, fmt.Sprintf("workspace not reachable (%s not mounted?)", mount)
			}
		}
		return StateOrphaned, "workspace has no " + config.File
	}

	_, err = config.Load(workspace)
	if err != nil {
		return StateUnknown, fmt.Sprintf("workspace config invalid: %v", err)
	}
	return StateActive, ""
}

// allocatedBytes returns the disk space allocated by all files below dir (0 if missing).
// Sparse disk images only count their allocated blocks.
func allocatedBytes(dir string) (int64, error) {
	var total int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil // File vanished while walking.
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if ok {
			total += stat.Blocks * 512
		} else {
			total += info.Size()
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("measure %s: %w", dir, err)
	}
	return total, nil
}

// orphanSSHConfigs returns kastl-generated ~/.ssh/config.d/kastl-<name>.conf files whose VM
// no longer exists. Files without the kastl header are never reported.
func orphanSSHConfigs(dir string, known map[string]bool) ([]string, error) {
	matches, err := filepath.Glob(filepath.Join(dir, "kastl-*.conf"))
	if err != nil {
		return nil, fmt.Errorf("list ssh configs: %w", err)
	}

	var orphans []string
	for _, path := range matches {
		name := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), "kastl-"), ".conf")
		if known[name] || config.ValidateName(name) != nil {
			continue // Not the entry of a VM, e.g. one of 'kastl remote add'.
		}
		generated, err := sshcfg.IsGenerated(path)
		if errors.Is(err, os.ErrNotExist) {
			continue // Removed meanwhile.
		}
		if err != nil {
			return nil, err
		}
		if generated {
			orphans = append(orphans, path)
		}
	}
	return orphans, nil
}
