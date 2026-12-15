package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/desertbit/grumble"
	"golang.org/x/sys/unix"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/daemon"
	"github.com/kastl-dev/kastl/internal/embedded"
	"github.com/kastl-dev/kastl/internal/gpu"
	"github.com/kastl-dev/kastl/internal/inventory"
	"github.com/kastl-dev/kastl/internal/state"
)

// registerGPU adds the gpu command: host GPUs for passthrough and the GPU bundle.
func registerGPU(app *grumble.App) {
	cmd := &grumble.Command{
		Name:      "gpu",
		Help:      "NVIDIA GPUs of this host for passthrough and the GPU bundle",
		HelpGroup: groupSetup,
	}
	cmd.AddCommand(&grumble.Command{
		Name: "list",
		Help: "list the NVIDIA GPUs of this host, whether they are ready for passthrough and which VM uses them",
		Run: func(c *grumble.Context) error {
			return listGPUs(gpu.RealHost())
		},
	})
	cmd.AddCommand(&grumble.Command{
		Name: "fetch",
		Help: "download the GPU bundle of this kastl build (driver modules and libraries), if it is not installed",
		Run: func(c *grumble.Context) error {
			ctx, stop := signalContext()
			defer stop()
			path, err := ensureGPUBundle(ctx)
			if err != nil {
				return err
			}
			fmt.Printf("GPU bundle: %s\n", path)
			return nil
		},
	})
	cmd.AddCommand(&grumble.Command{
		Name: "setup",
		Help: "as root: bind a GPU with its IOMMU group to vfio-pci (also from boot on), access for the group kvm, memlock",
		Flags: func(f *grumble.Flags) {
			f.Bool("u", "undo", false, "give the GPU back to its host driver and remove the boot rule")
		},
		Args: func(a *grumble.Args) {
			a.String("address", "PCI address of the GPU (see 'kastl gpu list')")
		},
		Run: func(c *grumble.Context) error {
			return setupGPU(gpu.RealHost(), gpu.SetupFiles{Etc: "/etc"}, c.Args.String("address"), c.Flags.Bool("undo"))
		},
	})
	app.AddCommand(cmd)
}

// listGPUs prints the NVIDIA GPUs of host with their readiness for passthrough.
func listGPUs(host gpu.Host) error {
	devices, err := host.List()
	if err != nil {
		return err
	}
	if len(devices) == 0 {
		fmt.Println("No NVIDIA GPU found on this host.")
		return nil
	}

	inUse := map[string]string{}
	roots, err := state.NewRoots()
	if err == nil {
		inUse, err = inventory.GPUsInUse(roots)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: running VMs: %v\n", err)
	}

	for i, device := range devices {
		if i > 0 {
			fmt.Println()
		}
		group := "no IOMMU"
		if device.IOMMUGroup >= 0 {
			group = fmt.Sprintf("IOMMU group %d", device.IOMMUGroup)
		}
		driver := device.Driver
		if driver == "" {
			driver = "no driver"
		}
		fmt.Printf("%s  %s  (%s, %s)\n", device.Address, device.Model, driver, group)
		for _, member := range device.Group {
			memberDriver := member.Driver
			if memberDriver == "" {
				memberDriver = "no driver"
			}
			fmt.Printf("    also in the group: %s (class %s, %s)\n", member.Address, member.Class, memberDriver)
		}
		problems := host.Problems(device, 0)
		switch {
		case inUse[device.Address] != "":
			fmt.Printf("    in use by VM %s\n", inUse[device.Address])
		case len(problems) == 0:
			fmt.Printf("    ready: projects with vm.gpu get it when free; pin it with vm.gpus: [\"%s\"] ('kastl config edit')\n", device.Address)
		default:
			fmt.Println("    not ready:")
			for _, problem := range problems {
				fmt.Printf("    - %s\n", problem)
			}
		}
	}
	return nil
}

// gpuRequirements checks the GPUs assigned to the VM before it starts: each must exist, be
// ready for passthrough (vfio-pci, access, memlock) and not be used by another VM.
func (w *workspace) gpuRequirements(memory int64) []requirement {
	var reqs []requirement
	host := gpu.RealHost()
	for _, address := range w.Cfg.VM.GPUs {
		reqs = append(reqs, requirement{
			name: "GPU " + address,
			check: func() error {
				return w.checkGPU(host, address, memory)
			},
			hint: "see 'kastl gpu list'",
		})
	}
	if len(w.Cfg.VM.GPUs) > 0 && daemon.SystemdAvailable() {
		reqs = append(reqs, requirement{
			name: "GPU access of the VM daemon",
			check: func() error {
				return checkUserManagerGPUAccess(host, w.Cfg.VM.GPUs, memory)
			},
			hint: "systemd restarts your user manager only when all your sessions have ended",
		})
	}
	return reqs
}

// checkUserManagerGPUAccess reports what the systemd user manager, in which the VM daemon will
// run, lacks for the GPUs at addresses (see gpu.ManagerProblems). The other checks run in this
// process, whose groups and limits can be newer. Without the manager's PID nothing is checked.
func checkUserManagerGPUAccess(host gpu.Host, addresses []string, memory int64) error {
	out, err := exec.Command("systemctl", "show", "--property=MainPID", "--value",
		fmt.Sprintf("user@%d.service", os.Getuid())).Output()
	if err != nil {
		return nil // Best effort: the daemon checks again before it starts the VM.
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid <= 0 {
		return nil
	}
	nodes, err := host.DeviceNodes(addresses)
	if err != nil {
		return nil // Reported by the GPU checks.
	}
	problems, err := gpu.ManagerProblems("/proc", pid, nodes, memory)
	if err != nil {
		return nil
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// assignGPU picks the GPU of a VM that needs one (vm.gpu) but has none pinned in its local
// override (vm.gpus): the first host GPU, by address, that is ready for passthrough and not
// used by another VM. Only GPUs that root bound to vfio-pci ('kastl gpu setup') can be ready,
// so the repository config still cannot reach any other device. The choice holds for this
// start only (w.Cfg.VM.GPUs), it is not written to the override.
//
// The VM's GPUs, picked or pinned, are claimed (inventory.ClaimGPUs) under the host-wide GPU
// lock, so a concurrent start of another VM sees them as in use long before the daemon spec
// names them. Pinned GPUs another VM holds are not claimed; gpuRequirements reports them.
// The caller must hold the VM lock and remove the claim when the start ends
// (releaseGPUClaim). A VM without GPUs takes neither the GPU lock nor looks at other VMs.
func (w *workspace) assignGPU(host gpu.Host) (err error) {
	if !w.Cfg.VM.GPU && len(w.Cfg.VM.GPUs) == 0 {
		// A claim left behind by a killed start of this VM.
		return inventory.ClaimGPUs(w.Paths, nil)
	}
	lock, err := inventory.LockGPUs(w.Roots)
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, lock.Release())
	}()
	inUse, err := inventory.GPUsInUse(w.Roots)
	if err != nil {
		return err
	}
	if len(w.Cfg.VM.GPUs) > 0 {
		var claim []string
		for _, address := range w.Cfg.VM.GPUs {
			vm := inUse[address]
			if vm == "" || vm == w.ID {
				claim = append(claim, address)
			}
		}
		return inventory.ClaimGPUs(w.Paths, claim)
	}

	// Memory is validated by the config; an unparsable value only skips the memlock check.
	memory, _ := config.ParseSize(w.Cfg.VM.Memory)
	devices, err := host.List()
	if err != nil {
		return err
	}
	var unavailable []string
	for _, device := range devices {
		vm := inUse[device.Address]
		if vm != "" && vm != w.ID {
			unavailable = append(unavailable, fmt.Sprintf("%s: in use by VM %s", device.Address, vm))
			continue
		}
		problems := host.Problems(device, memory)
		if len(problems) > 0 {
			unavailable = append(unavailable, device.Address+": "+strings.Join(problems, "; "))
			continue
		}
		err = inventory.ClaimGPUs(w.Paths, []string{device.Address})
		if err != nil {
			return err
		}
		w.Cfg.VM.GPUs = []string{device.Address}
		fmt.Printf("GPU: %s %s (picked automatically; pin one with vm.gpus in 'kastl config edit')\n",
			device.Address, device.Model)
		return nil
	}
	if len(devices) == 0 {
		return errors.New("the project needs a GPU (vm.gpu), but this host has no NVIDIA GPU")
	}
	return fmt.Errorf("the project needs a GPU (vm.gpu), but none is free and ready for passthrough:\n  %s\n"+
		"set one up with 'sudo kastl gpu setup <address>' (see 'kastl gpu list')", strings.Join(unavailable, "\n  "))
}

// releaseGPUClaim removes the GPU claim of assignGPU when the start ends: a booted VM's
// daemon spec names its GPUs by then, a failed start holds none. A failure is a warning
// only; the claim counts no more once this process is gone anyway.
func (w *workspace) releaseGPUClaim() {
	err := inventory.ClaimGPUs(w.Paths, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: %v\n", err)
	}
}

// checkGPU reports why the GPU at address cannot be passed through to this VM.
func (w *workspace) checkGPU(host gpu.Host, address string, memory int64) error {
	device, err := host.Get(address)
	if err != nil {
		return err
	}
	problems := host.Problems(device, memory)
	inUse, err := inventory.GPUsInUse(w.Roots)
	if err != nil {
		return err
	}
	if vm := inUse[address]; vm != "" && vm != w.ID {
		problems = append(problems, "in use by VM "+vm)
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// gpuSpec returns the GPUs and the verified GPU bundle for the VM spec, downloading the
// bundle if needed. Both are empty for a VM without GPUs (unless gpu.BundleWithoutGPUEnv is set).
func (w *workspace) gpuSpec(ctx context.Context) ([]string, string, error) {
	bundleOnly := len(w.Cfg.VM.GPUs) == 0 && os.Getenv(gpu.BundleWithoutGPUEnv) == "1"
	if len(w.Cfg.VM.GPUs) == 0 && !bundleOnly {
		return nil, "", nil
	}
	if w.Cfg.VM.Kernel != "" {
		// The modules of the bundle are signed for the embedded kernel only.
		return nil, "", errors.New("GPU passthrough needs the embedded kernel: remove vm.kernel or the GPUs")
	}
	bundle, err := ensureGPUBundle(ctx)
	if err != nil {
		return nil, "", err
	}
	return w.Cfg.VM.GPUs, bundle, nil
}

// ensureGPUBundle returns the path of the verified GPU bundle of this kastl build. If none is
// installed, it is copied from next to the kastl binary (task build) or downloaded into the
// user's data directory. Old temporary files of interrupted downloads are removed
// (removeInterruptedDownloads); bundles of other builds only by 'kastl prune'.
func ensureGPUBundle(ctx context.Context) (string, error) {
	bundle, err := embedded.Bundle()
	if err != nil {
		return "", err
	}
	path, findErr := gpu.FindBundle(bundle, gpu.BundleDirs())
	if findErr == nil {
		removeInterruptedDownloads()
		return path, nil
	}
	if !errors.Is(findErr, gpu.ErrBundleMissing) {
		return "", findErr
	}
	dir, err := gpu.UserBundleDir()
	if err != nil {
		return "", err
	}

	path, err = copyBuildBundle(bundle, dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: %v\n", err)
	}
	if path == "" {
		url := gpu.BundleURL(bundle)
		if url == "" {
			return "", fmt.Errorf("%w; this kastl build has no download URL: install %s into %s or set %s",
				findErr, bundle.Name, gpu.SystemBundleDir, gpu.BundleURLEnv)
		}
		fmt.Printf("Downloading the GPU bundle %s (%d MiB) from %s\n", bundle.Name, bundle.Size>>20, url)
		path, err = gpu.DownloadBundle(ctx, url, dir, bundle, os.Stdout)
		if err != nil {
			return "", err
		}
	}
	removeInterruptedDownloads()
	return path, nil
}

// removeInterruptedDownloads deletes temporary files of GPU bundle downloads interrupted long
// ago from the user's bundle directory (gpu.InterruptedDownloads); problems are warnings.
// Bundles of other kastl builds stay: one may be in use or verified for a start right now (a
// release and a self-built kastl share the directory); 'kastl prune' removes them.
func removeInterruptedDownloads() {
	dir, err := gpu.UserBundleDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: remove interrupted GPU bundle downloads: %v\n", err)
		return
	}
	stale, err := gpu.InterruptedDownloads(dir)
	if err == nil {
		stale, err = gpu.RemoveBundles(stale)
	}
	for _, s := range stale {
		fmt.Printf("Removed %s (%s)\n", s.Path, s.Reason)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: remove interrupted GPU bundle downloads: %v\n", err)
	}
}

// staleGPUBundles returns the files of the user's bundle directory that this kastl build does not
// need, given that it uses the bundle at path.
func staleGPUBundles(bundle embedded.GPUBundle, path string) ([]gpu.StaleBundle, error) {
	dir, err := gpu.UserBundleDir()
	if err != nil {
		return nil, err
	}
	return gpu.StaleBundles(dir, bundle, path)
}

// prunableGPUBundles returns the GPU bundles 'kastl prune' removes: in the user's bundle
// directory everything but the bundle of this kastl build, and that one too if the host OS
// installed it (a copy). Nothing without a bundle description (kastl built without assets).
func prunableGPUBundles() ([]gpu.StaleBundle, error) {
	bundle, err := embedded.Bundle()
	if errors.Is(err, embedded.ErrNoGPUBundle) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	used := ""
	system, err := gpu.FindBundle(bundle, []string{gpu.SystemBundleDir})
	if err == nil {
		used = system
	}
	return staleGPUBundles(bundle, used)
}

// copyBuildBundle copies the bundle from next to the kastl binary (task build) into dir and
// returns the path of the copy, or "" if there is none. It is never used in place (see
// gpu.BuildBundleDir).
func copyBuildBundle(bundle embedded.GPUBundle, dir string) (string, error) {
	buildDir, err := gpu.BuildBundleDir()
	if err != nil {
		return "", err
	}
	local := filepath.Join(buildDir, bundle.Name)
	_, err = os.Stat(local)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("GPU bundle next to kastl: %w", err)
	}
	fmt.Printf("Copying the GPU bundle %s to %s\n", local, dir)
	return gpu.CopyBundle(local, dir, bundle)
}

// gpuSummary describes the GPU settings of cfg for config show, empty without GPU.
func gpuSummary(vm config.VM) string {
	switch {
	case len(vm.GPUs) > 0:
		return strings.Join(vm.GPUs, ", ")
	case vm.GPU:
		return "automatic: a free GPU ready for passthrough on every start (pin one with vm.gpus)"
	}
	return ""
}

// setupGPU binds the GPU at arg with its IOMMU group to vfio-pci now and from boot on, gives the
// group gpu.SetupGroup access to the VFIO device nodes and an unlimited locked-memory limit
// (undo false), or gives the GPU back to its host driver (undo true). It needs root and changes
// only files it wrote itself (gpu.SetupFiles).
func setupGPU(host gpu.Host, files gpu.SetupFiles, arg string, undo bool) error {
	command := "sudo kastl gpu setup"
	if undo {
		command += " --undo"
	}
	if os.Geteuid() != 0 {
		return fmt.Errorf("binding a GPU to vfio-pci needs root: %s %s", command, arg)
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate kastl executable: %w", err)
	}
	err = checkRootExecutable(exe)
	if err != nil {
		return err
	}
	address, err := config.ParsePCIAddress(arg)
	if err != nil {
		return err
	}
	device, err := host.Get(address)
	if undo && err != nil {
		// Removed, replaced or no longer an NVIDIA GPU: nothing to rebind, but the boot rule
		// must not keep it at vfio-pci.
		return undoSetupFiles(host, files, address, err.Error())
	}
	if err != nil {
		return err
	}
	if undo && device.IOMMUGroup < 0 {
		return undoSetupFiles(host, files, address, "the IOMMU is off")
	}
	if device.IOMMUGroup < 0 {
		return errors.New("the IOMMU is off: enable it (intel_iommu=on or amd_iommu=on on the host kernel command line, " +
			"VT-d/AMD-Vi in the firmware) and boot again")
	}
	group, err := user.LookupGroup(gpu.SetupGroup)
	if err != nil {
		return fmt.Errorf("group %s (owner of /dev/kvm): %w", gpu.SetupGroup, err)
	}
	gid, err := strconv.Atoi(group.Gid)
	if err != nil {
		return fmt.Errorf("group %s: invalid ID %q", gpu.SetupGroup, group.Gid)
	}

	addresses := gpu.BindDevices(device)
	users, err := host.Users(addresses)
	if err != nil {
		return err
	}
	// In use (a sound server holds the HDMI audio, a monitor, CUDA): unbinding would hang, so
	// only the boot configuration changes now and the binding follows with the next boot.
	onBoot := len(users) > 0

	configured, err := files.Addresses()
	if err != nil {
		return err
	}
	previous := slices.Clone(configured) // What the files hold now: a failed setup puts it back.
	if undo {
		others := sharedGroupGPUs(device, configured)
		if len(others) > 0 {
			// Every member of the group is in the rule for each of its GPUs, so no address
			// there tells which GPU was set up for itself.
			fmt.Printf("Note: %s share the IOMMU group of %s and are given back too: VFIO passes only whole groups.\n",
				strings.Join(others, ", "), address)
		}
		configured = slices.DeleteFunc(configured, func(a string) bool { return slices.Contains(addresses, a) })
	} else {
		configured = append(configured, addresses...)
	}
	// Read before the rebinding, so an error changes nothing; the modalias does not depend on
	// the bound driver. Giving a GPU back never fails on the drivers of the others.
	var drivers []string
	if undo {
		drivers = undoDrivers(host, configured, gpu.ResolveAlias)
	} else {
		drivers, err = host.Drivers(configured, gpu.ResolveAlias)
		if err != nil {
			return err
		}
	}
	var changed []string
	if undo {
		// Files first: the modprobe.d hook of the old files would set driver_override again
		// if the driver loaded while the GPU is given back.
		changed, err = writeSetupFiles(files, configured, drivers)
		if err != nil {
			return err
		}
	}
	// Setup writes the files after the binding, and a failure there takes both back: a failed
	// setup leaves neither a boot configuration nor the GPU at vfio-pci.
	configure := func() error {
		var writeErr error
		changed, writeErr = writeSetupFiles(files, configured, drivers)
		if writeErr == nil {
			return nil
		}
		_, restoreErr := files.Write(previous, undoDrivers(host, previous, gpu.ResolveAlias))
		if restoreErr != nil {
			return errors.Join(writeErr, fmt.Errorf("restore the boot configuration: %w", restoreErr))
		}
		reloadUdev()
		return writeErr
	}
	switch {
	case undo && !onBoot:
		err = host.RebindAll(addresses, false)
	case undo:
	case onBoot:
		err = configure()
	default:
		err = loadVFIOModules(host)
		if err != nil {
			return err
		}
		err = host.BindAllThen(addresses, configure)
	}
	if err != nil {
		return err
	}

	if onBoot {
		state := "bound to vfio-pci"
		if undo {
			state = "given back to its driver"
		}
		fmt.Printf("%s is in use by %s, so it is not rebound now: it is %s from the next boot on.\n",
			address, strings.Join(users, ", "), state)
		fmt.Printf("Reboot, or stop them and run '%s %s' again to apply it now.\n", command, arg)
		if !undo {
			printSetupNotes(group, address, len(changed) > 0)
		}
		return nil
	}

	device, err = host.Get(address)
	if err != nil {
		return err
	}
	if undo {
		fmt.Printf("%s is bound to %s again.\n", address, driverName(device.Driver))
		return nil
	}
	err = checkBound(device)
	if err != nil {
		return err
	}
	err = host.GrantAccess(device, gid)
	if err != nil {
		return err
	}
	fmt.Printf("%s and its IOMMU group are bound to vfio-pci, also after a reboot.\n", address)
	if device.Unresponsive {
		// Bound, but the files only prevent the next loss of power; this one needs a reboot.
		fmt.Fprintf(os.Stderr, "warning: %s\n", gpu.UnresponsiveProblem(device))
	}
	note := idleD3Note(host)
	if note != "" {
		fmt.Println(note)
	}
	printSetupNotes(group, address, len(changed) > 0)
	return nil
}

// sharedGroupGPUs returns the other display devices (GPUs) of device's IOMMU group that are
// in configured, the addresses of the udev rule: giving device back to its driver gives them
// back too, as VFIO needs the whole group.
func sharedGroupGPUs(device gpu.Device, configured []string) []string {
	var others []string
	for _, member := range device.Group {
		if strings.HasPrefix(member.Class, "0x03") && slices.Contains(configured, member.Address) {
			others = append(others, member.Address)
		}
	}
	return others
}

// undoSetupFiles removes the device at address, which cannot be inspected (reason), from the
// setup files without rebinding anything: it is gone, replaced, no longer an NVIDIA GPU, or
// the IOMMU is off. Its group is unknown, so the other functions of its PCI slot (e.g. the
// HDMI audio function), which setup bound with it, are removed from the rule as well. host
// provides the drivers of the remaining devices for the modprobe.d hook.
func undoSetupFiles(host gpu.Host, files gpu.SetupFiles, address, reason string) error {
	configured, err := files.Addresses()
	if err != nil {
		return err
	}
	slot := address[:strings.LastIndex(address, ".")+1] // "0000:02:00." of "0000:02:00.0"
	var removed []string
	remaining := slices.DeleteFunc(slices.Clone(configured), func(a string) bool {
		if a == address || strings.HasPrefix(a, slot) {
			removed = append(removed, a)
			return true
		}
		return false
	})
	fmt.Printf("%s cannot be inspected (%s), so nothing is rebound now.\n", address, reason)
	if len(removed) == 0 {
		fmt.Printf("%s is not in the boot rule of 'kastl gpu setup'; nothing to undo.\n", address)
		return nil
	}
	_, err = writeSetupFiles(files, remaining, undoDrivers(host, remaining, gpu.ResolveAlias))
	if err != nil {
		return err
	}
	fmt.Printf("Removed %s from the boot rule: from the next boot on, the kernel picks the driver.\n"+
		"Members of its IOMMU group in other slots stay in the rule (kastl cannot see the group now): "+
		"undo them by address if needed (still in the rule: %s).\n", strings.Join(removed, ", "), displayAddresses(remaining))
	return nil
}

// writeSetupFiles writes the setup files for the devices at addresses and their drivers (see
// gpu.SetupFiles.Write), prints the paths it changed and makes udev read them. It returns the
// changed paths.
func writeSetupFiles(files gpu.SetupFiles, addresses, drivers []string) ([]string, error) {
	changed, err := files.Write(addresses, drivers)
	for _, path := range changed {
		fmt.Printf("Updated %s\n", path)
	}
	if err != nil {
		return changed, err
	}
	if len(changed) > 0 {
		reloadUdev()
	}
	return changed, nil
}

// undoDrivers returns the drivers of the devices at addresses that stay set up when another
// GPU is given back. Unlike setup it never fails: drivers that cannot be resolved for a device
// are a warning and get no modprobe.d hook (the udev rule still binds it at boot), as giving a
// GPU back must not depend on the others.
func undoDrivers(host gpu.Host, addresses []string, resolve gpu.AliasResolver) []string {
	var drivers []string
	for _, address := range addresses {
		found, err := host.Drivers([]string{address}, resolve)
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: %v: the drivers of %s get no modprobe.d hook, the udev rule still binds it at boot; "+
				"run 'sudo kastl gpu setup <its GPU>' again once this is fixed\n", err, address)
			continue
		}
		drivers = append(drivers, found...)
	}
	return drivers
}

// printSetupNotes prints what is left to do after binding the GPU at address: the group
// membership, logging in again for the memlock limit (changed: files were written) and how
// VMs get it.
func printSetupNotes(group *user.Group, address string, changed bool) {
	checkSetupUser(group)
	if changed {
		fmt.Println("Log in again (or reboot) for the locked-memory limit, then check with 'kastl gpu list'.")
	}
	fmt.Printf("Projects with vm.gpu: true get it on start when it is free; to pin it to one VM: vm.gpus: [\"%s\"] ('kastl config edit')\n", address)
}

// idleD3Note returns a note when the loaded vfio-pci still lets unused devices sleep (loaded
// before the setup without gpu.DisableIdleD3Option), empty otherwise or when unknown (built
// in, no sysfs). D3cold is off for the GPU already (Rebind, udev rule), so only the option of
// the modprobe.d file is pending: from the next boot on, or never while an initramfs that
// loads vfio-pci lacks the file.
func idleD3Note(host gpu.Host) string {
	data, err := os.ReadFile(filepath.Join(host.Sysfs, "module", "vfio_pci", "parameters", "disable_idle_d3"))
	if err != nil || strings.TrimSpace(string(data)) != "N" {
		return ""
	}
	return "Note: vfio-pci was loaded without " + gpu.DisableIdleD3Option + " (D3cold is off for this GPU " +
		"already). It applies from the next boot on; if your initramfs loads vfio-pci, regenerate it " +
		"(dracut -f, update-initramfs -u, mkinitcpio -P) so it contains /etc/modprobe.d/kastl-gpu.conf."
}

// loadVFIOModules loads vfio-pci and iommufd unless they are there (built in or loaded).
func loadVFIOModules(host gpu.Host) error {
	_, err := os.Stat(filepath.Join(host.Sysfs, "bus", "pci", "drivers", "vfio-pci"))
	if err == nil {
		_, err = os.Stat(filepath.Join(host.Dev, "iommu"))
		if err == nil {
			return nil
		}
	}
	out, err := exec.Command("modprobe", "iommufd").CombinedOutput()
	if err != nil {
		return fmt.Errorf("load iommufd: modprobe: %v: %s", err, strings.TrimSpace(string(out)))
	}
	// The modprobe.d file of the setup is written only after the binding; vfio-pci reads the
	// option only when it is loaded. Already loaded: nothing changes, modprobe succeeds.
	out, err = exec.Command("modprobe", "vfio-pci", gpu.DisableIdleD3Option).CombinedOutput()
	if err != nil {
		return fmt.Errorf("load vfio-pci: modprobe: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// reloadUdev makes udev read the changed rules; a failure is a warning (they apply at boot).
func reloadUdev() {
	out, err := exec.Command("udevadm", "control", "--reload").CombinedOutput()
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: reload the udev rules: %v %s\n", err, strings.TrimSpace(string(out)))
	}
}

// checkBound reports devices of the GPU's group that did not end up at vfio-pci.
func checkBound(device gpu.Device) error {
	var unbound []string
	if device.Driver != "vfio-pci" {
		unbound = append(unbound, device.Address+" ("+driverName(device.Driver)+")")
	}
	for _, member := range device.Group {
		if member.Driver != "vfio-pci" && !strings.HasPrefix(member.Class, "0x0604") {
			unbound = append(unbound, member.Address+" ("+driverName(member.Driver)+")")
		}
	}
	if len(unbound) > 0 {
		return fmt.Errorf("not bound to vfio-pci: %s; see dmesg", strings.Join(unbound, ", "))
	}
	return nil
}

// checkSetupUser warns if the user who ran sudo is not in the group that gets the access.
func checkSetupUser(group *user.Group) {
	name := os.Getenv("SUDO_USER")
	if name == "" {
		return
	}
	account, err := user.Lookup(name)
	if err != nil {
		return
	}
	ids, err := account.GroupIds()
	if err != nil || slices.Contains(ids, group.Gid) {
		return
	}
	fmt.Printf("You (%s) are not in the group %s: 'usermod -aG %s %s', then log in again.\n",
		name, group.Name, group.Name, name)
}

// driverName returns driver, or "no driver" if it is empty.
func driverName(driver string) string {
	if driver == "" {
		return "no driver"
	}
	return driver
}

// checkRootExecutable refuses to run the kastl binary at path as root unless only root can change
// it: the file and every directory above it must be root-owned, not writable by group or
// others and without a POSIX ACL (which can grant write access the mode bits do not show).
// Otherwise whoever can replace it gets root with the next 'sudo kastl', e.g. a VM through a
// writable mount (bin/ in kastl's own project). It is a safeguard against running a binary that
// others can change as root, not a guarantee: it cannot see e.g. a mount over a directory
// later or a binary changed before the check.
func checkRootExecutable(path string) error {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", path, err)
	}
	for current := resolved; ; current = filepath.Dir(current) {
		var stat unix.Stat_t
		err = unix.Stat(current, &stat)
		if err != nil {
			return fmt.Errorf("stat %s: %w", current, err)
		}
		problem := changeableByOthers(current, stat, 0)
		if problem != "" {
			problem = fmt.Sprintf("refusing to run %s as root: %s", resolved, problem)
			if current == resolved {
				return fmt.Errorf("%s; make it root's: 'sudo chown root:root %s && sudo chmod 0755 %s'",
					problem, resolved, resolved)
			}
			return fmt.Errorf("%s; install kastl into a root-owned directory: 'sudo install -m 0755 %s /usr/local/bin/kastl'",
				problem, resolved)
		}
		if current == "/" {
			return nil
		}
	}
}

// changeableByOthers returns why users other than root (the user ID that counts as root)
// may change the file at path with stat, empty if only root can. POSIX ACLs need no check
// of their own: every entry is limited by the ACL mask, which the group bits show.
func changeableByOthers(path string, stat unix.Stat_t, root uint32) string {
	if stat.Uid != root || stat.Mode&0o022 != 0 {
		return fmt.Sprintf("%s (owner uid %d, mode %04o) can be changed by others than root", path, stat.Uid, stat.Mode&0o7777)
	}
	return ""
}

// displayAddresses lists PCI addresses for a message, "none" if there are none.
func displayAddresses(addresses []string) string {
	if len(addresses) == 0 {
		return "none"
	}
	return strings.Join(addresses, ", ")
}
