package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/desertbit/grumble"

	"github.com/kastl-dev/kastl/internal/gpu"
	"github.com/kastl-dev/kastl/internal/inventory"
	"github.com/kastl-dev/kastl/internal/state"
)

const (
	flagDryRun = "dry-run"
	// scanTimeout bounds listing images.
	scanTimeout = 30 * time.Second
)

// registerList adds the list command. It works outside a workspace.
func registerList(app *grumble.App) {
	app.AddCommand(&grumble.Command{
		Name:      "list",
		Aliases:   []string{"ls"},
		HelpGroup: groupOverview,
		Help:      "list all kastl VMs on this host with state, disk usage and project",
		Run: func(c *grumble.Context) error {
			inv, err := scanInventory()
			if err != nil {
				return err
			}
			printInventory(inv)
			return nil
		},
	})
}

// registerPrune adds the prune command. It works outside a workspace.
func registerPrune(app *grumble.App) {
	app.AddCommand(&grumble.Command{
		Name:      "prune",
		HelpGroup: groupLifecycle,
		Help:      "remove VMs whose project is gone or renamed, images without a VM and unneeded GPU bundles",
		Flags: func(f *grumble.Flags) {
			f.Bool("f", flagForce, false, "do not ask for confirmation")
			f.Bool("n", flagDryRun, false, "only show what would be removed")
		},
		Run: func(c *grumble.Context) error {
			return prune(c.Flags.Bool(flagForce), c.Flags.Bool(flagDryRun))
		},
	})
}

// scanInventory collects all VMs, images and the asset cache.
func scanInventory() (*inventory.Inventory, error) {
	roots, err := state.NewRoots()
	if err != nil {
		return nil, err
	}
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return nil, fmt.Errorf("resolve cache directory: %w", err)
	}

	sshDir, err := sshConfigDir()
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), scanTimeout)
	defer cancel()
	return inventory.Scan(ctx, roots, inventory.PodmanImages{}, filepath.Join(cacheDir, "kastl"), sshDir)
}

// printInventory prints the overview table.
func printInventory(inv *inventory.Inventory) {
	if len(inv.VMs) == 0 {
		fmt.Println("No kastl VMs.")
	} else {
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "NAME\tSTATUS\tCPU/RAM\tPROJECT\tDISK\tIMAGES\tOVERRIDE\tWORKSPACE")
		for _, vm := range inv.VMs {
			project := string(vm.State)
			if vm.Reason != "" {
				project += " (" + vm.Reason + ")"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				vm.Name, statusColumn(vm), formatResources(vm.Resources), project,
				humanBytes(vm.DiskBytes), humanBytes(imagesSize(vm.Images)), overrideColumn(vm), orDash(vm.Workspace))
		}
		_ = w.Flush() // Writing to stdout.
	}

	printLeftovers(inv.VMs)
	if len(inv.OrphanImages) > 0 {
		fmt.Printf("\nImages without VM: %d\n", len(inv.OrphanImages))
		for _, img := range inv.OrphanImages {
			fmt.Printf("  %s (%s)\n", img.Ref, humanBytes(img.Size))
		}
	}
	if len(inv.OrphanOverrides) > 0 {
		fmt.Printf("\nLocal overrides without VM: %d\n", len(inv.OrphanOverrides))
		for _, path := range inv.OrphanOverrides {
			fmt.Println("  " + path)
		}
	}
	if len(inv.OrphanSSHConfigs) > 0 {
		fmt.Printf("\nSSH host entries without VM: %d\n", len(inv.OrphanSSHConfigs))
		for _, path := range inv.OrphanSSHConfigs {
			fmt.Println("  " + path)
		}
	}
	fmt.Printf("\nAsset cache: %s (%s)\n", inv.CacheDir, humanBytes(inv.CacheBytes))

	plan := inv.PlanPrune()
	if !plan.Empty() {
		fmt.Println("Run 'kastl prune' to remove orphaned VMs, images and local overrides.")
	}
}

// statusColumn describes whether a VM runs, and for a stopped VM whether its daemon
// ended without cleaning up.
func statusColumn(vm inventory.VM) string {
	switch {
	case vm.Running():
		return "running"
	case vm.StrayVMMPID != 0:
		return "stopped (stray cloud-hypervisor)"
	case vm.Crashed:
		return "stopped (daemon died)"
	default:
		return "stopped"
	}
}

// printLeftovers explains the VMs whose daemon ended without cleaning up.
func printLeftovers(vms []inventory.VM) {
	var crashed []inventory.VM
	for _, vm := range vms {
		if vm.Crashed {
			crashed = append(crashed, vm)
		}
	}
	if len(crashed) == 0 {
		return
	}
	fmt.Printf("\nDaemons that ended without cleaning up (crashed or killed): %d\n", len(crashed))
	for _, vm := range crashed {
		fmt.Printf("  %s: see %s\n", vm.Name, vm.Paths.DaemonLog())
		if vm.StrayVMMPID != 0 {
			fmt.Printf("    cloud-hypervisor (pid %d) still runs and holds the disks; stop it with 'kill %d'\n",
				vm.StrayVMMPID, vm.StrayVMMPID)
		}
	}
	fmt.Println("  'kastl start' or 'kastl destroy' (orphaned VMs: 'kastl prune') clean up the runtime directory.")
}

// overrideColumn describes the local override of a VM for the list.
func overrideColumn(vm inventory.VM) string {
	switch {
	case vm.OverrideErr != nil:
		return "INVALID (kastl config edit)"
	case len(vm.Override) > 0:
		return strings.Join(vm.Override, ", ")
	default:
		return "-"
	}
}

// prune removes orphaned VMs and images after confirmation.
func prune(force, dryRun bool) error {
	inv, err := scanInventory()
	if err != nil {
		return err
	}

	plan := inv.PlanPrune()
	for _, vm := range plan.Skipped {
		if !vm.Running() {
			fmt.Printf("Skipping %s: orphaned, but cloud-hypervisor (pid %d) still runs without its daemon ('kill %d' first)\n",
				vm.Name, vm.StrayVMMPID, vm.StrayVMMPID)
			continue
		}
		fmt.Printf("Skipping %s: orphaned but running (run 'kastl stop' in %s or stop it first)\n", vm.Name, orDash(vm.Workspace))
	}
	bundles, err := prunableGPUBundles()
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: GPU bundles: %v\n", err)
	}
	if plan.Empty() && len(bundles) == 0 {
		fmt.Println("Nothing to prune.")
		return nil
	}

	fmt.Println("The following will be removed:")
	for _, vm := range plan.VMs {
		fmt.Printf("  VM %s (%s, %s disk, %d images) – %s\n",
			vm.Name, orDash(vm.Workspace), humanBytes(vm.DiskBytes), len(vm.Images), vm.Reason)
	}
	for _, img := range plan.Images {
		fmt.Printf("  image %s (%s)\n", img.Ref, humanBytes(img.Size))
	}
	for _, path := range plan.SSHConfigs {
		fmt.Printf("  ssh host entry %s\n", path)
	}
	for _, path := range plan.Overrides {
		fmt.Printf("  local override %s\n", path)
	}
	for _, bundle := range bundles {
		fmt.Printf("  GPU bundle %s (%s) – %s\n", bundle.Path, humanBytes(bundle.Size), bundle.Reason)
	}
	if dryRun {
		return nil
	}

	if !force {
		prompt := "Continue?"
		if len(plan.VMs) > 0 {
			prompt = "Data disks of these VMs are deleted. Continue?"
		}
		err := confirm(prompt)
		if err != nil {
			return err
		}
	}

	if !plan.Empty() {
		sshDir, err := sshConfigDir()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		skipped, err := plan.Execute(ctx, inv.Roots, inventory.PodmanImages{}, sshDir)
		for _, skip := range skipped {
			fmt.Printf("Skipped %s: %s\n", skip.Name, skip.Reason)
		}
		if err != nil {
			return err
		}
	}
	_, err = gpu.RemoveBundles(bundles)
	if err != nil {
		return err
	}
	fmt.Println("Pruned.")
	return nil
}

// sshConfigDir returns ~/.ssh/config.d.
func sshConfigDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".ssh", "config.d"), nil
}

// imagesSize returns the size of the largest image. The images of a VM share their
// layers (the final image is the base image plus the agent), so summing would double count.
func imagesSize(images []inventory.Image) int64 {
	var largest int64
	for _, img := range images {
		largest = max(largest, img.Size)
	}
	return largest
}

// humanBytes formats a byte count with binary units.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// orDash returns s or "-" if empty.
func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// formatResources formats the configured CPUs, memory and GPUs, e.g. "4 vCPU · 8.0 GiB · GPU".
func formatResources(res inventory.Resources) string {
	if res.CPUs == 0 {
		return "-"
	}
	s := fmt.Sprintf("%d vCPU · %s", res.CPUs, humanBytes(res.MemoryBytes))
	switch {
	case len(res.GPUs) == 1:
		s += " · GPU"
	case len(res.GPUs) > 1:
		s += fmt.Sprintf(" · %d GPUs", len(res.GPUs))
	case res.GPUNeeded:
		s += " · GPU (auto)"
	}
	return s
}
