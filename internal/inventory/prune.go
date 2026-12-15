package inventory

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/sshcfg"
	"github.com/kastl-dev/kastl/internal/state"
)

// Plan lists what a prune removes.
type Plan struct {
	// VMs are orphaned, stopped VMs to delete with their images.
	VMs []VM
	// Images are orphaned images without a VM.
	Images []Image
	// Skipped are orphaned VMs that are still running (daemon or a stray cloud-hypervisor).
	Skipped []VM
	// SSHConfigs are kastl-generated SSH host files without a VM.
	SSHConfigs []string
	// Overrides are local override files without a VM, including those of the VMs above.
	Overrides []string
}

// Empty reports whether there is nothing to remove.
func (p Plan) Empty() bool {
	return len(p.VMs) == 0 && len(p.Images) == 0 && len(p.SSHConfigs) == 0 && len(p.Overrides) == 0
}

// PlanPrune selects orphaned VMs (stopped only) and orphaned images for removal.
// VMs in state unknown are never removed.
func (inv *Inventory) PlanPrune() Plan {
	var plan Plan
	for _, vm := range inv.VMs {
		if vm.State != StateOrphaned {
			continue
		}
		if vm.Running() || vm.StrayVMMPID != 0 {
			plan.Skipped = append(plan.Skipped, vm)
			continue
		}
		plan.VMs = append(plan.VMs, vm)
		if vm.OverridePath != "" && fileExists(vm.OverridePath) {
			plan.Overrides = append(plan.Overrides, vm.OverridePath)
		}
	}
	plan.Images = inv.OrphanImages
	plan.SSHConfigs = inv.OrphanSSHConfigs
	plan.Overrides = append(plan.Overrides, inv.OrphanOverrides...)
	return plan
}

// fileExists reports whether path exists. Errors other than "not found" count as existing,
// so the removal reports them.
func fileExists(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, os.ErrNotExist)
}

// RemoveVM deletes all host state of a stopped VM: data and runtime directories,
// the SSH host entry in sshConfigDir and its images.
func RemoveVM(ctx context.Context, vm VM, images ImageStore, sshConfigDir string) error {
	if vm.Running() {
		return fmt.Errorf("VM %s is running", vm.Name)
	}
	if vm.StrayVMMPID != 0 {
		return fmt.Errorf("VM %s: cloud-hypervisor (pid %d) still runs without its daemon", vm.Name, vm.StrayVMMPID)
	}

	refs := make([]string, 0, len(vm.Images))
	for _, img := range vm.Images {
		refs = append(refs, img.Ref)
	}
	err := images.Remove(ctx, refs)
	if err != nil {
		return err
	}

	for _, dir := range []string{vm.Paths.Data, vm.Paths.Runtime} {
		err = os.RemoveAll(dir)
		if err != nil {
			return fmt.Errorf("remove %s: %w", dir, err)
		}
	}

	// A user file of the same name (without the kastl header) is left alone.
	return sshcfg.RemoveGenerated(filepath.Join(sshConfigDir, sshcfg.Alias(vm.Name)+".conf"))
}

// Execute removes everything in the plan.
// Each VM is checked again with its VM lock and the allocation lock of roots held: a VM
// that is busy (another kastl command holds its lock) or changed since the plan (started,
// bound to a project, its workspace back) is skipped with its local override, and
// returned with the reason. Overrides are checked again too (see removeOverrides).
func (p Plan) Execute(ctx context.Context, roots state.Roots, images ImageStore, sshConfigDir string) ([]Skipped, error) {
	var skipped []Skipped
	keepOverrides := make(map[string]bool)
	for _, vm := range p.VMs {
		reason, err := removeVMLocked(ctx, roots, vm, images, sshConfigDir)
		if err != nil {
			return skipped, fmt.Errorf("remove VM %s: %w", vm.Name, err)
		}
		if reason != "" {
			skipped = append(skipped, Skipped{Name: vm.Name, Reason: reason})
			keepOverrides[vm.OverridePath] = true
		}
	}

	// The SSH configs were checked by Scan; check again in case the user replaced one since.
	for _, path := range p.SSHConfigs {
		err := sshcfg.RemoveGenerated(path)
		if err != nil {
			return skipped, err
		}
	}
	skipped, err := removeOverrides(roots, p.Overrides, keepOverrides, skipped)
	if err != nil {
		return skipped, err
	}

	refs := make([]string, 0, len(p.Images))
	for _, img := range p.Images {
		refs = append(refs, img.Ref)
	}
	return skipped, images.Remove(ctx, refs)
}

// removeOverrides removes the local overrides (with the records of their projects) that
// are not in keep. It holds the allocation lock of roots and checks each again: an override
// whose VM ID has a data or runtime directory again (a project claimed the ID since the
// plan, see state.Roots.ClaimID) belongs to that VM now and is kept and added to skipped.
func removeOverrides(roots state.Roots, paths []string, keep map[string]bool, skipped []Skipped) (_ []Skipped, err error) {
	if len(paths) == 0 {
		return skipped, nil
	}
	lock, err := roots.LockAllocation()
	if err != nil {
		return skipped, err
	}
	defer func() {
		err = errors.Join(err, lock.Release())
	}()

	for _, path := range paths {
		if keep[path] {
			continue
		}
		// Exactly one extension goes: a VM ID may itself end in one ("demo.workspace", whose
		// override demo.workspace.yaml must not be taken for a file of the VM "demo").
		base, isOverride := strings.CutSuffix(path, config.OverrideExt)
		if !isOverride {
			base = strings.TrimSuffix(path, config.OverrideOwnerExt)
		}
		name := filepath.Base(base)
		vmPaths := roots.Paths(name)
		if dirExists(vmPaths.Data) || dirExists(vmPaths.Runtime) {
			skipped = append(skipped, Skipped{Name: name, Reason: "its local override belongs to a VM of that ID again"})
			continue
		}
		// The override and the record of its project (config.OverrideOwnerPath).
		for _, file := range []string{base + config.OverrideExt, base + config.OverrideOwnerExt} {
			err := os.Remove(file)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return skipped, fmt.Errorf("remove %s: %w", file, err)
			}
		}
	}
	return skipped, nil
}

// Skipped is a VM of a plan that Execute left alone.
type Skipped struct {
	Name   string
	Reason string
}

// removeVMLocked removes vm with its VM lock and the allocation lock held, if it is still
// in the state it was planned in. Otherwise it returns why it was skipped.
func removeVMLocked(ctx context.Context, roots state.Roots, vm VM, images ImageStore, sshConfigDir string) (skip string, err error) {
	// Same order as 'kastl start': the VM lock first, the allocation lock inside it.
	vmLock, err := state.TryLock(vm.Paths.CLILock())
	if errors.Is(err, state.ErrLocked) {
		return "another kastl command is operating on it", nil
	}
	if err != nil {
		return "", err
	}
	defer func() {
		err = errors.Join(err, vmLock.Release())
	}()
	allocLock, err := roots.LockAllocation()
	if err != nil {
		return "", err
	}
	defer func() {
		err = errors.Join(err, allocLock.Release())
	}()

	current, err := scanVM(vm.Paths, vm.Name)
	switch {
	case err != nil:
		return fmt.Sprintf("check again: %v", err), nil
	case current.Running():
		return "it is running", nil
	case current.StrayVMMPID != 0:
		return fmt.Sprintf("cloud-hypervisor (pid %d) still runs without its daemon", current.StrayVMMPID), nil
	case current.State != vm.State || current.Workspace != vm.Workspace:
		return fmt.Sprintf("it changed meanwhile (now %s)", current.State), nil
	}
	return "", RemoveVM(ctx, vm, images, sshConfigDir)
}

// CheckDestroyWithoutProject returns an error unless vm may be destroyed by name, without
// its project: its project folder is gone, has no config, is unreadable (e.g. on an
// unmounted drive) or not recorded. VMs of a reachable project are destroyed through it,
// which backs up their commits first; VMs that could not be scanned are never touched.
func CheckDestroyWithoutProject(vm VM) error {
	switch {
	case vm.Err != nil:
		return fmt.Errorf("VM %s could not be checked: %w", vm.Name, vm.Err)
	case vm.State == StateActive:
		return fmt.Errorf("VM %s belongs to project %s: destroy it there (that backs up its commits)", vm.Name, vm.Workspace)
	}
	return nil
}

// PlanDestroy plans the removal of the stopped VM name without its project (see
// CheckDestroyWithoutProject): its directories, images, SSH host entry and local override.
func (inv *Inventory) PlanDestroy(name string) (Plan, error) {
	index := slices.IndexFunc(inv.VMs, func(vm VM) bool { return vm.Name == name })
	if index < 0 {
		return Plan{}, fmt.Errorf("VM %q not found (see 'kastl list')", name)
	}
	vm := inv.VMs[index]
	err := CheckDestroyWithoutProject(vm)
	if err != nil {
		return Plan{}, err
	}
	if vm.Running() {
		return Plan{}, fmt.Errorf("VM %s is running", vm.Name)
	}
	if vm.StrayVMMPID != 0 {
		return Plan{}, fmt.Errorf("VM %s: cloud-hypervisor (pid %d) still runs without its daemon ('kill %d' first)",
			vm.Name, vm.StrayVMMPID, vm.StrayVMMPID)
	}

	plan := Plan{VMs: []VM{vm}}
	if vm.OverridePath != "" && fileExists(vm.OverridePath) {
		plan.Overrides = append(plan.Overrides, vm.OverridePath)
	}
	return plan, nil
}
