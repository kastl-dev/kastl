package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/desertbit/grumble"

	"github.com/kastl-dev/kastl/internal/agentclient"
	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/daemon"
	"github.com/kastl-dev/kastl/internal/gitsync"
	"github.com/kastl-dev/kastl/internal/gpu"
	"github.com/kastl-dev/kastl/internal/image"
	"github.com/kastl-dev/kastl/internal/seed"
	"github.com/kastl-dev/kastl/internal/sshcfg"
	"github.com/kastl-dev/kastl/internal/state"
	"github.com/kastl-dev/kastl/internal/termsafe"
	"github.com/kastl-dev/kastl/internal/vm"
	"github.com/kastl-dev/kastl/internal/vmfs"
)

const (
	// bootTimeout bounds waiting for the guest agent after starting the daemon.
	bootTimeout = 90 * time.Second
	// logTailLines is the number of log lines shown when the VM fails to boot.
	logTailLines = 30
	// flagGrowDataDisk confirms growing the data disk to vm.dataDisk of the repository config.
	flagGrowDataDisk = "grow-data-disk"
	// flagKeepDataDisk declines growing it.
	flagKeepDataDisk = "keep-data-disk"
)

// registerStart adds the start and restart commands.
func registerStart(app *grumble.App) {
	buildFlags := func(f *grumble.Flags) {
		f.Bool("", flagRebuild, false, "rebuild the root disk before starting")
		f.Bool("", flagNoCache, false, "build without using cache (implies --rebuild)")
		f.Bool("", flagPull, false, "pull the base image before building (implies --rebuild)")
		f.String("", flagGrowDataDisk, "",
			"grow the data disk to vm.dataDisk of "+config.File+" if it is exactly this size (e.g. 10G), without asking")
		f.Bool("", flagKeepDataDisk, false, "keep the size of the data disk, without asking")
	}

	app.AddCommand(&grumble.Command{
		Name:      "start",
		Help:      "build the image if needed, boot the kastl VM and copy the repository",
		HelpGroup: groupLifecycle,
		Flags:     buildFlags,
		Run: func(c *grumble.Context) error {
			return runStart(c, false)
		},
	})

	app.AddCommand(&grumble.Command{
		Name:      "restart",
		Help:      "stop and start the kastl VM",
		HelpGroup: groupLifecycle,
		Flags:     buildFlags,
		Run: func(c *grumble.Context) error {
			return runStart(c, true)
		},
	})
}

// runStart starts the VM of the current workspace, optionally stopping it first.
func runStart(c *grumble.Context, restart bool) error {
	ws, err := loadWorkspace(vmFlag(c))
	if err != nil {
		return err
	}

	ctx, cancel := signalContext()
	defer cancel()

	noCache, pull := c.Flags.Bool(flagNoCache), c.Flags.Bool(flagPull)
	return ws.start(ctx, startOptions{
		Restart: restart, Rebuild: c.Flags.Bool(flagRebuild) || noCache || pull, NoCache: noCache, Pull: pull,
		GrowDataDisk: c.Flags.String(flagGrowDataDisk), KeepDataDisk: c.Flags.Bool(flagKeepDataDisk),
	})
}

// startOptions are the options of workspace.start.
type startOptions struct {
	// Restart stops a running VM first, once everything that could make the start fail
	// early (override, lock, requirements) is checked.
	Restart bool
	// Rebuild builds the root disk first, NoCache and Pull are the build options.
	Rebuild, NoCache, Pull bool
	// GrowDataDisk confirms growing the data disk to vm.dataDisk of the repository config
	// (--grow-data-disk, the dialog of 'kastl ui'). It is the size that was confirmed and must
	// match vm.dataDisk, so a value changed after the confirmation is not covered by it.
	// Empty: ask on a terminal (confirmDataDiskGrowth).
	GrowDataDisk string
	// KeepDataDisk declines growing it (--keep-data-disk, "n" in the dialog of 'kastl ui'):
	// nothing is asked or noted.
	KeepDataDisk bool
}

// warnIfMoved prints a hint before a new VM is created for a workspace while a VM of the
// same name is bound to a directory that no longer exists: the project was most likely
// moved, and the new VM starts empty. VMs are bound to their path on purpose (see
// state.ResolveID), so the old VM is never taken over automatically.
func (w *workspace) warnIfMoved() error {
	bound, err := w.Paths.Workspace()
	if err != nil {
		return err
	}
	if bound != "" {
		return nil
	}

	abandoned, err := w.Roots.AbandonedIDs(w.Cfg.Name)
	if err != nil {
		return err
	}
	for _, old := range abandoned {
		fmt.Printf("Warning: creating the new VM %q, but VM %q belongs to %s, which no longer exists.\n", w.ID, old.ID, old.Workspace)
		fmt.Printf("If the project was moved and you want the old VM back: 'kastl destroy' here (removes %q),\n", w.ID)
		fmt.Printf("then write %s into %s while %q is stopped.\n", w.Dir, w.Roots.Paths(old.ID).WorkspaceFile(), old.ID)
	}
	return nil
}

// start builds (if needed) and boots the VM, then prepares SSH and the repository copy.
func (w *workspace) start(ctx context.Context, opts startOptions) (err error) {
	err = w.requireValidOverride()
	if err != nil {
		return err
	}
	err = w.warnIfMoved()
	if err != nil {
		return err
	}
	err = w.claim()
	if err != nil {
		return err
	}
	lock, err := w.Paths.LockVM()
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, lock.Release())
	}()
	// Runs before the lock is released: the claim of assignGPU lives only during the start.
	defer w.releaseGPUClaim()

	// A destroy that held the lock before us removed the binding (and the data directory
	// with the lock file): this VM would run unbound, open to the next project of the name.
	err = w.requireClaimed()
	if err != nil {
		return err
	}

	pid, err := w.runningPID()
	if err != nil {
		return err
	}
	// Asked before build, stop and boot, not when the disk is prepared: nobody should have
	// to wait through a build for the question.
	var growDataDisk int64
	if pid == 0 || opts.Restart {
		growDataDisk, err = w.confirmDataDiskGrowth(ctx, opts, os.Stdin, os.Stdout,
			stdinIsTerminal() && stdoutIsTerminal())
		if err != nil {
			return err
		}
	}
	if pid != 0 && opts.Restart {
		// Checked before the VM goes down: a restart that cannot start again would only
		// stop it (invalid override, lock and binding are checked above).
		err = w.preflightRestart(ctx, opts)
		if err != nil {
			return fmt.Errorf("%w (the VM keeps running)", err)
		}
		opts.Rebuild = false // Built by preflightRestart.
		err = w.stop()
		if err != nil {
			return err
		}
		pid = 0
	}
	if pid != 0 {
		if opts.Rebuild {
			return errors.New("kastl VM is running, run 'kastl stop' or 'kastl restart --rebuild'")
		}
		if w.Paths.SetupDone(pid) {
			fmt.Println("VM is already running.")
			return nil
		}
		// The start that booted this VM was interrupted (Ctrl-C, cancelled in 'kastl ui')
		// or failed after the boot: finish what it left out.
		fmt.Println("VM is running, but its start did not finish; completing the setup...")
		hostPubKey, err := state.EnsureKey(w.Paths.HostKey(), "")
		if err != nil {
			return err
		}
		host, err := w.sshHost()
		if err != nil {
			return err
		}
		return w.finishStart(ctx, pid, host, hostPubKey)
	}
	err = w.requireNoStrayVMM()
	if err != nil {
		return err
	}
	// Before build and boot: without it the VM would boot and the start fail at the copy.
	err = w.requireCopyableRepo(ctx)
	if err != nil {
		return err
	}
	// A broken authorized_keys of other computers would only fail at the seed, after the build.
	_, err = remoteAuthorizedKeys()
	if err != nil {
		return fmt.Errorf("keys of other computers: %w", err)
	}

	summary := w.overrideSummary()
	if summary != "" {
		fmt.Printf("Using local override %s: %s\n", w.OverridePath, summary)
	}

	err = w.assignGPU(gpu.RealHost())
	if err != nil {
		return err
	}
	err = checkRequirements(w.startRequirements())
	if err != nil {
		return err
	}
	if w.Cfg.VM.Nested {
		err = checkNestedKVM(sysModuleDir)
		if err != nil {
			// Not fatal: the VM runs, only without /dev/kvm in the guest.
			fmt.Fprintf(os.Stderr, "warning: vm.nested: %v; the VM starts without /dev/kvm\n", err)
		}
	}

	_, err = os.Stat(w.Paths.RootDisk())
	if opts.Rebuild || errors.Is(err, os.ErrNotExist) {
		err = w.buildLocked(ctx, opts.NoCache, opts.Pull)
		if err != nil {
			return err
		}
	} else if err != nil {
		return fmt.Errorf("stat root disk: %w", err)
	}

	// Before credential commands run (prepareEgress) and disks change: an old root disk
	// only needs a rebuild.
	info, err := w.imageInfo()
	if err != nil {
		return err
	}
	err = requireAgentLevel(info, neededAgentLevel(w.Cfg), egressFeatures)
	if err != nil {
		return err
	}
	for _, warning := range oldAgentLoginWarnings(info, w.Cfg) {
		fmt.Fprintf(os.Stderr, "warning: %s\n", warning)
	}

	// Before sshHost: the host description carries the port to finishStart.
	err = w.replaceBusySSHPort()
	if err != nil {
		return err
	}
	host, err := w.sshHost()
	if err != nil {
		return err
	}

	shares, err := w.shares(host.User)
	if err != nil {
		return err
	}
	err = requireNoRepositories(shares)
	if err != nil {
		return err
	}

	egressSetup, err := w.prepareEgress(ctx, stdinIsTerminal(), os.Stderr)
	if err != nil {
		return err
	}

	hostPubKey, err := w.prepareDisks(ctx, host.User, shares, growDataDisk, egressSetup)
	if err != nil {
		return err
	}

	err = w.startDaemon(ctx, shares, egressSetup)
	if err != nil {
		return err
	}
	pid, err = w.runningPID()
	if err != nil {
		return err
	}
	if pid == 0 {
		return errors.New("kastl daemon exited after the boot")
	}
	return w.finishStart(ctx, pid, host, hostPubKey)
}

// finishStart sets up SSH and the repository copy of the booted VM, runs run.onStart and
// then records the boot of the daemon pid as complete. Everything before the record is
// repeated by the next 'kastl start' if this one is interrupted or fails.
func (w *workspace) finishStart(ctx context.Context, pid int, host sshcfg.Host, hostPubKey string) error {
	err := w.setupSSH(host, hostPubKey)
	if err != nil {
		return err
	}

	repoPath, err := w.setupRepo(ctx, host)
	if err != nil {
		return err
	}

	err = w.runGuestCommand(ctx, host, repoPath, "run.onStart", w.Cfg.Run.OnStart)
	if err != nil {
		return err
	}

	err = w.Paths.RecordSetupDone(pid)
	if err != nil {
		return err
	}

	fmt.Printf("\nVM %q is running.\n", w.ID)
	fmt.Printf("  ssh:   kastl shell   (or 'ssh %s', 127.0.0.1:%d)\n", host.Alias, host.Port)
	fmt.Printf("  repo:  %s:%s  (git remote %q)\n", host.Alias, termsafe.Line(repoPath), gitsync.RemoteName) // Path reported by the guest.
	fmt.Println("  next:  kastl shell | kastl zed | kastl fetch | kastl merge")
	return nil
}

// prepareDisks creates keys, the data disk and the seed disk. growDataDisk is the size the
// user agreed to grow the data disk to (confirmDataDiskGrowth), 0 for none. It returns the
// guest host public key.
func (w *workspace) prepareDisks(
	ctx context.Context, user string, shares []vmfs.Share, growDataDisk int64, egressSetup *egressSetup,
) (string, error) {
	clientPub, err := state.EnsureKey(w.Paths.ClientKey(), "kastl@"+w.ID)
	if err != nil {
		return "", err
	}
	// Keys of other computers ('kastl remote add' there), which reach the VM through 'kastl __proxy'.
	remoteKeys, err := remoteAuthorizedKeys()
	if err != nil {
		return "", fmt.Errorf("keys of other computers: %w", err)
	}

	hostPub, err := state.EnsureKey(w.Paths.HostKey(), "")
	if err != nil {
		return "", err
	}
	hostKeyPEM, err := os.ReadFile(w.Paths.HostKey())
	if err != nil {
		return "", fmt.Errorf("read host key: %w", err)
	}

	dataBytes, err := config.ParseSize(w.Cfg.VM.DataDisk)
	if err != nil {
		return "", fmt.Errorf("vm.dataDisk: %w", err)
	}
	created, err := w.Paths.EnsureDataDisk(dataBytes)
	if err != nil {
		return "", err
	}
	if created {
		fmt.Printf("Created data disk (%s): %s\n", w.Cfg.VM.DataDisk, w.Paths.DataDisk())
	} else {
		err = w.growDataDisk(dataBytes, growDataDisk)
		if err != nil {
			return "", err
		}
	}

	info, err := w.imageInfo()
	if err != nil {
		return "", err
	}
	err = w.recordImageHome(created, info.HomeHash)
	if err != nil {
		return "", err
	}

	timezone := hostTimezone()
	cfgSeed := &seed.Seed{
		Version:        seed.Version,
		Hostname:       w.ID,
		User:           user,
		Env:            mergeEnv(info.Env, envOverrides(w.Cfg.Env, egressSetup)),
		HostKey:        string(hostKeyPEM),
		AuthorizedKeys: append([]string{clientPub}, remoteKeys...),
		Network:        w.Cfg.Network.InternetEnabled() && egressSetup == nil,
		ForwardPorts:   w.Cfg.Network.ForwardPorts,
		HostPorts:      w.Cfg.Network.HostPorts,
		Mounts:         seedMounts(w.Cfg.Mounts, shares, gitsync.RepoName(w.Dir)),
		RepoHomePath:   gitsync.GuestRelPath(gitsync.RepoName(w.Dir)),
		MachineID:      machineID(w.ID),
		Timezone:       timezone,
		TimezoneData:   hostTimezoneData(timezone),
	}
	if egressSetup != nil {
		cfgSeed.Egress = true
		cfgSeed.EgressCA = egressSetup.CA
		cfgSeed.Claude = egressSetup.Claude
		cfgSeed.Codex = egressSetup.Codex
		cfgSeed.Registries = egressSetup.Registries
	}
	err = w.Paths.WriteSeed(cfgSeed)
	if err != nil {
		return "", err
	}
	return hostPub, nil
}

// confirmDataDiskGrowth decides whether the existing data disk grows to the larger
// vm.dataDisk of the repository config and returns that size (whole filesystem blocks), 0
// for no. The value may come from the VM (a merged commit) and bounds how much host disk
// space the VM can fill, so it is never applied on its own: opts.GrowDataDisk
// (--grow-data-disk, the dialog of 'kastl ui') must name the same size, else the user is asked
// on a terminal (terminal), else a note says how to grow the disk. opts.KeepDataDisk and a
// declined question keep the size and the start goes on. vm.dataDisk of the local override
// is the host's own setting and grows the disk without asking (growDataDisk), so nothing is
// asked then.
func (w *workspace) confirmDataDiskGrowth(
	ctx context.Context, opts startOptions, in io.Reader, out io.Writer, terminal bool,
) (int64, error) {
	confirmed := opts.GrowDataDisk
	if confirmed != "" && opts.KeepDataDisk {
		return 0, fmt.Errorf("--%s and --%s exclude each other", flagGrowDataDisk, flagKeepDataDisk)
	}
	if w.Override != nil && w.Override.VM.DataDisk != "" {
		return 0, nil
	}
	wanted, err := config.ParseSize(w.Cfg.VM.DataDisk)
	if err != nil {
		return 0, fmt.Errorf("vm.dataDisk: %w", err)
	}
	wanted = state.AlignDiskSize(wanted)
	current, err := w.Paths.DataDiskSize()
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil // Created with vm.dataDisk on this start.
	}
	if err != nil {
		return 0, err
	}
	if wanted <= current || opts.KeepDataDisk {
		return 0, nil
	}

	size := termsafe.Line(w.Cfg.VM.DataDisk) // From the untrusted repository config.
	if confirmed != "" {
		confirmedBytes, err := config.ParseSize(confirmed)
		if err != nil {
			return 0, fmt.Errorf("--%s: %w", flagGrowDataDisk, err)
		}
		if state.AlignDiskSize(confirmedBytes) == wanted {
			return wanted, nil
		}
		_, _ = fmt.Fprintf(out, "Note: --%s %s does not match vm.dataDisk %s of %s\n", // Output only.
			flagGrowDataDisk, termsafe.Line(confirmed), size, config.File)
	}
	if !terminal {
		_, _ = fmt.Fprintf(out, "Note: keeping the data disk at %s; vm.dataDisk %s of %s grows it only once confirmed: "+ // Output only.
			"in a terminal (asked), in 'kastl ui' (dialog), with --%s %s or by vm.dataDisk of the local override ('kastl config edit')\n",
			humanBytes(current), size, config.File, flagGrowDataDisk, size)
		return 0, nil
	}

	question := fmt.Sprintf("vm.dataDisk of %s is %s, the data disk has %s.\n"+
		"Grow it? The VM can then fill that much host disk space; data disks never shrink.",
		config.File, size, humanBytes(current))
	answer := make(chan error, 1)
	// Ctrl-C cancels ctx but cannot interrupt the read: the reading goroutine is left
	// behind, the start ends anyway.
	go func() { answer <- confirmFrom(in, out, question) }()
	select {
	case <-ctx.Done():
		_, _ = fmt.Fprintln(out) // Output only: end the prompt line.
		return 0, ctx.Err()
	case err = <-answer:
	}
	if errors.Is(err, errAborted) {
		_, _ = fmt.Fprintf(out, "Keeping the data disk at %s\n", humanBytes(current)) // Output only.
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return wanted, nil
}

// growDataDisk enlarges the existing data disk to sizeBytes (vm.dataDisk) if the local
// override sets it, otherwise to confirmed, the size of the repository config's vm.dataDisk
// the user agreed to (confirmDataDiskGrowth; 0: none). The guest extends /home on boot.
// Disks are never shrunk.
func (w *workspace) growDataDisk(sizeBytes, confirmed int64) error {
	source := "local override"
	if w.Override == nil || w.Override.VM.DataDisk == "" {
		if confirmed == 0 {
			return nil // confirmDataDiskGrowth said why.
		}
		sizeBytes, source = confirmed, "confirmed vm.dataDisk of "+config.File
	}

	previous, grown, err := w.Paths.GrowDataDisk(sizeBytes)
	if err != nil {
		return err
	}
	switch {
	case grown:
		fmt.Printf("Grew data disk from %s to %s (%s); the VM extends /home on boot\n",
			humanBytes(previous), humanBytes(state.AlignDiskSize(sizeBytes)), source)
	case sizeBytes < previous:
		fmt.Printf("Note: vm.dataDisk %s of the local override is smaller than the data disk (%s); "+
			"data disks are never shrunk\n", w.Cfg.VM.DataDisk, humanBytes(previous))
	}
	return nil
}

// mergeEnv returns base overridden by overrides, preserving the order of base and
// appending new keys in sorted order.
func mergeEnv(base []string, overrides map[string]string) []string {
	var (
		out  = make([]string, 0, len(base)+len(overrides))
		seen = make(map[string]bool, len(overrides))
	)
	for _, kv := range base {
		key, _, _ := strings.Cut(kv, "=")
		value, ok := overrides[key]
		if ok {
			kv = key + "=" + value
			seen[key] = true
		}
		out = append(out, kv)
	}

	keys := make([]string, 0, len(overrides))
	for key := range overrides {
		if !seen[key] {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	for _, key := range keys {
		out = append(out, key+"="+overrides[key])
	}
	return out
}

// shares returns the virtiofs shares for the configured mounts. Missing source
// directories are created. The guest login user is mapped to the host user.
func (w *workspace) shares(user string) ([]vmfs.Share, error) {
	if len(w.Cfg.Mounts) == 0 {
		return nil, nil
	}

	info, err := w.imageInfo()
	if err != nil {
		return nil, err
	}
	id, ok := info.Users[user]
	if !ok {
		return nil, fmt.Errorf("user %q not found in the image /etc/passwd (rebuild with 'kastl restart --rebuild')", user)
	}

	// Also for repository mounts: the project folder may contain kastl's directories (a
	// project at $HOME, XDG directories inside it).
	kastlDirs, err := w.kastlDirs()
	if err != nil {
		return nil, err
	}
	shares := make([]vmfs.Share, 0, len(w.Cfg.Mounts))
	for i, m := range w.Cfg.Mounts {
		source, err := w.Cfg.MountSource(w.Dir, m, kastlDirs)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", config.MountField(w.Cfg.Mounts, i), err)
		}
		shares = append(shares, vmfs.Share{
			Tag:      seed.MountTag(i),
			Socket:   w.Paths.VirtiofsSocket(i),
			Source:   source,
			ReadOnly: m.IsReadOnly(),
			GuestUID: id.UID,
			GuestGID: id.GID,
		})
	}
	return shares, nil
}

// kastlDirs returns kastl's own host directories, which no mount of the local override may
// expose (repository mounts stay inside the workspace anyway): the VM states
// (keys, disks), the runtime directories (sockets), the local overrides and the cache of
// the embedded assets.
func (w *workspace) kastlDirs() ([]string, error) {
	overrideDir, err := config.OverrideDir()
	if err != nil {
		return nil, err
	}
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return nil, fmt.Errorf("resolve cache directory: %w", err)
	}
	return []string{
		filepath.Dir(w.Roots.Data), // $XDG_DATA_HOME/kastl
		w.Roots.Runtime,
		filepath.Dir(overrideDir), // $XDG_CONFIG_HOME/kastl
		filepath.Join(cacheDir, "kastl"),
	}, nil
}

// seedMounts returns the guest side of the shares. Targets relative to the repository
// are passed relative to the login user's home, which only the guest knows.
func seedMounts(mounts []config.Mount, shares []vmfs.Share, repoName string) []seed.Mount {
	out := make([]seed.Mount, 0, len(shares))
	for i, share := range shares {
		m := seed.Mount{Tag: share.Tag, ReadOnly: share.ReadOnly}
		if mounts[i].InRepo() {
			m.HomeTarget = guestRepoTarget(repoName, mounts[i].Target)
		} else {
			m.Target = mounts[i].Target
		}
		out = append(out, m)
	}
	return out
}

// guestRepoTarget returns a repository relative mount target relative to the login user's home.
func guestRepoTarget(repoName, target string) string {
	return path.Join(gitsync.GuestRelPath(repoName), filepath.ToSlash(target))
}

// startDaemon writes the daemon spec, spawns the daemon and waits for the guest agent.
func (w *workspace) startDaemon(ctx context.Context, shares []vmfs.Share, egressSetup *egressSetup) error {
	configuredKernel, err := w.Cfg.KernelPath(w.Dir)
	if err != nil {
		return fmt.Errorf("vm.kernel: %w", err)
	}
	kernel, err := image.EnsureKernel(configuredKernel)
	if err != nil {
		return err
	}

	memBytes, err := config.ParseSize(w.Cfg.VM.Memory)
	if err != nil {
		return fmt.Errorf("vm.memory: %w", err)
	}

	sshPort, err := w.sshPort()
	if err != nil {
		return err
	}
	err = checkPortsFree(sshPort, w.sshPortHint(), w.Cfg.Network.ForwardPorts)
	if err != nil {
		return err
	}

	vmm, err := vm.EnsureBinary()
	if err != nil {
		return err
	}

	gpus, gpuBundle, err := w.gpuSpec(ctx)
	if err != nil {
		return err
	}

	// For shares added while the VM runs (kastl mount).
	kastlDirs, err := w.kastlDirs()
	if err != nil {
		return err
	}
	guestID, err := w.loginUserID()
	if err != nil {
		return err
	}

	mounts := config.MountStrings(w.Cfg.Mounts)
	spec := daemon.Spec{
		Name:      w.ID,
		VMMBinary: vmm,
		VM: vm.Spec{
			Kernel:        kernel,
			CPUs:          w.Cfg.VM.CPUs,
			MemoryBytes:   memBytes,
			Nested:        w.Cfg.VM.Nested,
			RootDisk:      w.Paths.RootDisk(),
			DataDisk:      w.Paths.DataDisk(),
			SeedDisk:      w.Paths.SeedDisk(),
			APISocket:     w.Paths.APISocket(),
			VsockSocket:   w.Paths.VsockSocket(),
			ConsoleSocket: w.Paths.ConsoleSocket(),
			GPUs:          gpus,
			GPUBundle:     gpuBundle,
		},
		Forwards:   []daemon.Forward{{HostPort: sshPort, GuestPort: sshGuestPort}},
		Shares:     shares,
		Mounts:     mounts,
		PIDFile:    w.Paths.PIDFile(),
		LockFile:   w.Paths.DaemonLock(),
		VMMPIDFile: w.Paths.VMMPIDFile(),
		// Saved again when the VM stops; while it runs the agent reports the live status.
		RepoStatusFile:    w.Paths.RepoStatusFile(),
		WarningsFile:      w.Paths.DaemonWarnings(),
		ControlSocket:     w.Paths.DaemonControlSocket(),
		RuntimeMountsFile: w.Paths.RuntimeMountsFile(),
		Workspace:         w.Dir,
		KastlDirs:         kastlDirs,
		GuestUID:          guestID.UID,
		GuestGID:          guestID.GID,
		Log:               w.Paths.DaemonLog(),
		ConsoleLog:        w.Paths.ConsoleLog(),
	}
	// Test timings from the host environment (end-to-end tests), never from the config.
	spec.GuestShutdownTimeout, spec.ClockSyncInterval, err = daemon.TimingFromEnv(os.Getenv)
	if err != nil {
		return err
	}
	for _, share := range shares {
		spec.VM.FS = append(spec.VM.FS, vm.FS{Tag: share.Tag, Socket: share.Socket})
	}
	if w.Cfg.Network.InternetEnabled() {
		if egressSetup != nil {
			spec.Egress = egressSetup.Spec
			spec.Credentials = egressSetup.Sources
		} else {
			spec.VM.PasstSocket = w.Paths.PasstSocket()
		}
		spec.NetfilterSocket = w.Paths.NetfilterSocket()
		spec.PastaPIDFile = w.Paths.PastaPIDFile()
		spec.AllowPrivate = w.Cfg.Network.AllowPrivate
		var warnings []error
		spec.AllowHosts, warnings, err = resolveAllowHosts(ctx, w.Cfg.Network.AllowHosts, net.DefaultResolver.LookupNetIP)
		if err != nil {
			return err
		}
		for _, warning := range warnings {
			fmt.Fprintf(os.Stderr, "warning: network.allowPrivate: %v\n", warning)
		}
	}
	for _, port := range w.Cfg.Network.ForwardPorts {
		spec.Forwards = append(spec.Forwards, daemon.Forward{HostPort: port, GuestPort: port})
	}
	forwarded := make([]int, 0, len(spec.Forwards))
	for _, forward := range spec.Forwards {
		forwarded = append(forwarded, forward.HostPort)
	}
	err = w.requireHostPortsOutside(forwarded)
	if err != nil {
		return err
	}
	if len(w.Cfg.Network.HostPorts) > 0 {
		spec.StateRoots = w.Roots // The daemon checks again per connection.
	}
	spec.HostPorts = w.Cfg.Network.HostPorts

	specPath := w.Paths.DaemonSpec()
	err = state.WriteJSON(specPath, spec)
	if err != nil {
		return err
	}

	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate kastl executable: %w", err)
	}

	// Start with fresh logs so failures show only this boot; those of the last boot are kept
	// as *.prev (a failed boot followed by a restart must not lose its logs). The record of
	// the last finished start goes: the new daemon may get the PID of the old one.
	err = keepPreviousLogs(w.Paths)
	if err != nil {
		return err
	}
	err = os.Remove(w.Paths.SetupDoneFile())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s of the last boot: %w", w.Paths.SetupDoneFile(), err)
	}

	// Registered before the daemon starts, so a second Ctrl-C (SIGINT/SIGTERM) right after the first
	// gives up waiting for the stop too: the context of the caller is cancelled by the first
	// and does not report further ones.
	interrupt := make(chan os.Signal, interruptBuffer)
	signal.Notify(interrupt, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(interrupt)
	// A Ctrl-C before Notify only cancelled ctx: do not boot a VM nobody waits for (and
	// whose stop would then swallow the next Ctrl-C as the one already seen).
	if ctx.Err() != nil {
		return fmt.Errorf("start cancelled: %w", ctx.Err())
	}

	fmt.Println("Starting kastl VM...")
	spawned, err := daemon.Spawn(self, specPath, w.Paths.DaemonLog(), w.ID)
	if err != nil {
		return err
	}
	if spawned.Fallback != nil {
		fmt.Fprintf(os.Stderr, "warning: %v; started without systemd, so the VM does not shut down "+
			"cleanly with the host (run 'kastl stop' first)\n", spawned.Fallback)
	}
	if len(spawned.SkippedEnv) > 0 {
		// Names from the host user's own environment, not from the VM.
		fmt.Fprintf(os.Stderr, "warning: the VM daemon did not get these environment variables "+
			"(systemd cannot pass their names or values): %s\n", strings.Join(spawned.SkippedEnv, ", "))
	}
	if spawned.Unit != "" && !daemon.LingerEnabled() {
		fmt.Printf("The VM runs in the systemd user unit %s: it shuts down cleanly with the host and "+
			"when you log out (keep it running after logout: loginctl enable-linger).\n", spawned.Unit)
	}

	err = w.waitForAgent(ctx)
	if err != nil {
		ignore := 0
		if ctx.Err() != nil {
			// The signal that cancelled ctx (signalContext) reached interrupt as well, now
			// or very soon: it means stop, not stop waiting.
			ignore = 1
			// Interrupted (Ctrl-C, cancelled in 'kastl ui'): no boot failure to show. A guest
			// that is still booting ignores the power button, so the daemon waits for it.
			fmt.Printf("Interrupted: stopping the booting VM (up to %s, Ctrl-C again to stop waiting)...\n",
				startingDaemonStopBound)
		} else {
			w.printBootLogs()
		}
		stopErr := stopUnlessInterrupted(w.stopStartingDaemon, interrupt, ignore)
		if errors.Is(stopErr, errStopAbandoned) {
			fmt.Fprintln(os.Stderr, "Stopped waiting: the VM may still be shutting down or booting; "+
				"check with 'kastl status' and stop it with 'kastl stop'.")
		} else if stopErr != nil {
			fmt.Fprintf(os.Stderr, "warning: stop daemon: %v\n", stopErr)
		}
		return err
	}
	return nil
}

// errStopAbandoned is returned by stopUnlessInterrupted if waiting was given up.
var errStopAbandoned = errors.New("stopped waiting for the daemon to stop")

// interruptBuffer is the capacity of the signal channel of startDaemon: the signal that
// interrupted the boot plus the one that gives up waiting, even if both arrive before
// anybody receives.
const interruptBuffer = 2

// stopUnlessInterrupted runs stop until it returns or a signal beyond the first ignore ones
// arrives on interrupt (those already buffered count). Then it returns errStopAbandoned at
// once and leaves stop running: the daemon shuts the VM down by itself once it got SIGTERM,
// and the process ends anyway.
func stopUnlessInterrupted(stop func() error, interrupt <-chan os.Signal, ignore int) error {
	done := make(chan error, 1)
	go func() {
		done <- stop()
	}()
	for {
		select {
		case err := <-done:
			return err
		case <-interrupt:
			if ignore > 0 {
				ignore--
				continue
			}
			return errStopAbandoned
		}
	}
}

// waitForAgent waits until the guest agent is ready or the daemon dies.
func (w *workspace) waitForAgent(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, bootTimeout)
	defer cancel()

	client := agentclient.New(w.Paths.VsockSocket())
	for {
		health, err := client.Health(ctx)
		if err == nil && health.Ready { // Errors are expected while booting.
			for _, warning := range health.Warnings {
				fmt.Fprintf(os.Stderr, "warning: %s\n", termsafe.Line(warning)) // Text from the guest.
			}
			return nil
		}

		pid, err := w.runningPID()
		if err != nil {
			return err
		}
		// Give the daemon a moment to write its PID file after spawning.
		if pid == 0 && ctx.Err() == nil {
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
			pid, err = w.runningPID()
			if err != nil {
				return err
			}
			if pid == 0 {
				return errors.New("kastl daemon exited during boot")
			}
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("kastl VM did not become ready: %w", ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// printBootLogs prints the tail of the daemon and console logs to stderr.
// The console log is written by the guest, so every line is sanitized.
func (w *workspace) printBootLogs() {
	for _, path := range []string{w.Paths.DaemonLog(), w.Paths.ConsoleLog()} {
		data, err := os.ReadFile(path)
		if err != nil {
			continue // Log was not created.
		}
		lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
		if len(lines) > logTailLines {
			lines = lines[len(lines)-logTailLines:]
		}
		for i, line := range lines {
			lines[i] = termsafe.String(strings.TrimSuffix(line, "\r"))
		}
		fmt.Fprintf(os.Stderr, "\n--- %s ---\n%s\n", path, strings.Join(lines, "\n"))
	}
}

// setupSSH writes the SSH config and pinned host key and installs the per-VM user config.
func (w *workspace) setupSSH(host sshcfg.Host, hostPubKey string) error {
	// known_hosts needs "type base64" without comment.
	fields := strings.Fields(hostPubKey)
	if len(fields) < 2 {
		return fmt.Errorf("invalid host public key %q", hostPubKey)
	}

	err := host.WriteFiles(fields[0] + " " + fields[1])
	if err != nil {
		return err
	}

	_, err = host.WriteUserConfig()
	if err != nil {
		return err
	}

	installed, err := sshcfg.IncludeInstalled()
	if err != nil {
		return err
	}
	if !installed {
		fmt.Printf("Hint: run 'kastl setup' so ssh, git and Zed know host %q.\n", host.Alias)
	}
	return nil
}

// setupRepo creates the guest repository copy, pushes the current branch and runs
// run.onCreate. Each step is recorded, so a failed step is retried on the next 'kastl start'.
func (w *workspace) setupRepo(ctx context.Context, host sshcfg.Host) (string, error) {
	repo := w.hostRepo(host)
	branch, err := repo.CopyableBranch(ctx)
	if err != nil {
		return "", err
	}

	guestRepo, err := gitsync.PrepareGuestRepo(ctx, sshGuest{host: host}, gitsync.RepoName(w.Dir), branch)
	if gitsync.IsGitMissing(err) {
		return "", errors.New("git is not installed in the VM image; add it to the Containerfile")
	}
	if err != nil {
		return "", err
	}
	repoPath, created := guestRepo.Path, guestRepo.Created
	if !guestRepo.LFS && usesLFS(w.Dir) {
		fmt.Println("Warning: the repository uses Git LFS, but git-lfs is not installed in the VM image;")
		fmt.Println("         LFS files appear as pointer files in the VM. Add git-lfs to the Containerfile.")
	}

	var info state.GuestInfo
	if !created {
		// A missing or unreadable file means nothing has been recorded yet.
		_ = state.ReadJSON(w.Paths.GuestInfo(), &info)
	}
	info.RepoPath = repoPath
	err = state.WriteJSON(w.Paths.GuestInfo(), info)
	if err != nil {
		return "", err
	}

	err = repo.EnsureRemote(ctx)
	if err != nil {
		return "", err
	}

	// Commits in the VM use the host identity. Only name and email flow into the VM.
	err = gitsync.SetGuestIdentity(ctx, sshGuest{host: host}, repoPath, repo.Identity(ctx))
	if err != nil {
		return "", err
	}

	if !info.RepoCopied {
		fmt.Printf("Copying repository (branch %s) into the VM...\n", branch)
		err = repo.Push(ctx, []string{branch})
		if err != nil {
			return "", err
		}
		info.RepoCopied = true
		err = state.WriteJSON(w.Paths.GuestInfo(), info)
		if err != nil {
			return "", err
		}
	}

	if !info.OnCreateDone {
		err = w.runGuestCommand(ctx, host, repoPath, "run.onCreate", w.Cfg.Run.OnCreate)
		if err != nil {
			return "", fmt.Errorf("%w (retried on next 'kastl start')", err)
		}
		info.OnCreateDone = true
		err = state.WriteJSON(w.Paths.GuestInfo(), info)
		if err != nil {
			return "", err
		}
	}
	return repoPath, nil
}

// requireCopyableRepo checks that setupRepo can copy the current branch into the VM
// (gitsync.Repo.CopyableBranch). It needs no SSH host: only the host repository is read.
func (w *workspace) requireCopyableRepo(ctx context.Context) error {
	_, err := gitsync.Repo{Dir: w.Dir}.CopyableBranch(ctx)
	return err
}

// runGuestCommand runs a configured command inside the guest repository directory.
func (w *workspace) runGuestCommand(ctx context.Context, host sshcfg.Host, repoPath, name string, command config.Command) error {
	if command.Empty() {
		return nil
	}

	fmt.Printf("Running %s...\n", name)
	script := "cd " + config.ShellQuote(repoPath) + " && " + command.ShellString()
	cmd := host.Command(ctx, false, "sh -c "+config.ShellQuote(script))
	err := runSanitized(cmd, os.Stdout, os.Stderr) // Output of the VM.
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

// usesLFS reports whether the repository tracks files with Git LFS (.gitattributes).
func usesLFS(dir string) bool {
	data, err := os.ReadFile(filepath.Join(dir, ".gitattributes"))
	return err == nil && strings.Contains(string(data), "filter=lfs")
}

// checkPortsFree verifies that the host ports of the VM are not in use, e.g. by another
// VM (a second clone with the same ssh.port or forwardPorts) or another program, and
// that the SSH port is not also forwarded (an automatically allocated one never is).
// sshPortHint explains how to change a configured SSH port (workspace.sshPortHint), ""
// for an automatically allocated one.
func checkPortsFree(sshPort int, sshPortHint string, forwards []int) error {
	if slices.Contains(forwards, sshPort) {
		return fmt.Errorf("SSH port %d is also in network.forwardPorts; set another ssh.port in the local override (kastl config edit)", sshPort)
	}
	if !state.PortFree(sshPort) {
		if sshPortHint == "" {
			return fmt.Errorf("SSH port 127.0.0.1:%d is already in use (another VM or program?); start again to allocate another one", sshPort)
		}
		return fmt.Errorf("SSH port 127.0.0.1:%d is already in use; %s", sshPort, sshPortHint)
	}
	for _, port := range forwards {
		if !state.PortFree(port) {
			return fmt.Errorf("forwarded port 127.0.0.1:%d is already in use (another VM or program?)", port)
		}
	}
	return nil
}

const (
	// daemonPIDWait bounds the wait for the PID file of a daemon that was just spawned.
	daemonPIDWait = 5 * time.Second
	// startingDaemonStopTimeout bounds the stop of a daemon whose start is given up: a
	// guest that is still booting ignores the power button, so the daemon waits for it.
	startingDaemonStopTimeout = 60 * time.Second
	// startingDaemonStopBound is the longest stopStartingDaemon takes: the wait for the PID
	// file plus the stop.
	startingDaemonStopBound = daemonPIDWait + startingDaemonStopTimeout
)

// stopStartingDaemon stops the daemon of a start that is given up (interrupted or failed
// boot). Interrupted right after the spawn, the daemon may not have written its PID file
// yet; Stop would find nothing and the VM would boot anyway, so it waits for the file.
// It takes at most startingDaemonStopBound.
func (w *workspace) stopStartingDaemon() error {
	deadline := time.Now().Add(daemonPIDWait)
	for {
		stopped, err := daemon.Stop(w.Paths.PIDFile(), startingDaemonStopTimeout)
		if err != nil || stopped || time.Now().After(deadline) {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// requireHostPortsOutside checks that no port of network.hostPorts leads into a kastl VM:
// neither into this one (forwarded: the host ports kastl forwards into it) nor into another
// (its SSH and forwarded ports).
func (w *workspace) requireHostPortsOutside(forwarded []int) error {
	if len(w.Cfg.Network.HostPorts) == 0 {
		return nil
	}
	for _, port := range w.Cfg.Network.HostPorts {
		if slices.Contains(forwarded, port) {
			return fmt.Errorf("network.hostPorts %d: kastl forwards this port into the VM itself", port)
		}
	}
	others, err := w.Roots.OtherVMPorts(w.ID, daemon.Running)
	if err != nil {
		return fmt.Errorf("network.hostPorts: find the ports of other VMs: %w", err)
	}
	for _, port := range w.Cfg.Network.HostPorts {
		if others[port] {
			return fmt.Errorf("network.hostPorts %d: an SSH or forwarded port of another kastl VM", port)
		}
	}
	return nil
}

// preflightRestart does what can fail in the start of a restart while the VM still runs:
// requirements, the rebuild (the root disk is replaced atomically, the running VM keeps the
// old one), the agent level of the root disk, kernel, memory, the VMM binary, GPU kernel
// and bundle, mount sources and network.hostPorts. Whether ports are free cannot be
// checked: the running VM holds them.
func (w *workspace) preflightRestart(ctx context.Context, opts startOptions) error {
	err := w.requireCopyableRepo(ctx)
	if err != nil {
		return err
	}
	_, err = remoteAuthorizedKeys()
	if err != nil {
		return fmt.Errorf("keys of other computers: %w", err)
	}
	err = w.assignGPU(gpu.RealHost())
	if err != nil {
		return err
	}
	err = checkRequirements(w.startRequirements())
	if err != nil {
		return err
	}
	if opts.Rebuild {
		err = w.buildImage(ctx, opts.NoCache, opts.Pull)
		if err != nil {
			return err
		}
	}
	// After the rebuild: an old root disk only needs one ('kastl restart --rebuild').
	info, err := w.imageInfo()
	if err != nil {
		return err
	}
	err = requireAgentLevel(info, neededAgentLevel(w.Cfg), egressFeatures)
	if err != nil {
		return err
	}
	// The SSH port is not known here (start may replace a busy one, never by a host port
	// that is in use); startDaemon checks again with it.
	err = w.requireHostPortsOutside(w.Cfg.Network.ForwardPorts)
	if err != nil {
		return err
	}
	configuredKernel, err := w.Cfg.KernelPath(w.Dir)
	if err != nil {
		return fmt.Errorf("vm.kernel: %w", err)
	}
	_, err = image.EnsureKernel(configuredKernel)
	if err != nil {
		return err
	}
	_, err = config.ParseSize(w.Cfg.VM.Memory)
	if err != nil {
		return fmt.Errorf("vm.memory: %w", err)
	}
	_, err = vm.EnsureBinary()
	if err != nil {
		return err
	}
	// GPU passthrough: the embedded kernel and the GPU bundle, which may be downloaded.
	// startDaemon calls it again and finds the bundle installed then.
	_, _, err = w.gpuSpec(ctx)
	if err != nil {
		return err
	}
	host, err := w.sshHost()
	if err != nil {
		return err
	}
	shares, err := w.shares(host.User)
	if err != nil {
		return err
	}
	return requireNoRepositories(shares)
}

// imageHomeWarning explains that a changed /home in the image does not reach the VM.
const imageHomeWarning = "/home in the image changed since the data disk was created; the VM keeps its " +
	"/home (install tools system-wide, or 'kastl destroy --recreate' for a fresh /home)"

// recordImageHome records the /home hash of the image a new data disk is initialized from
// (created), or warns if the current image's /home differs from it.
func (w *workspace) recordImageHome(created bool, homeHash string) error {
	if created {
		return state.WriteFileAtomic(w.Paths.HomeHashFile(), []byte(homeHash+"\n"), 0o600)
	}
	changed, err := w.Paths.ImageHomeChanged(homeHash)
	if err != nil {
		return err
	}
	if changed {
		fmt.Fprintf(os.Stderr, "warning: %s\n", imageHomeWarning)
	}
	return nil
}

// keepPreviousLogs moves the daemon and console logs of the last boot to their *.prev
// paths, replacing those of the boot before. An empty or missing log leaves the older
// *.prev in place: it is the last boot that logged anything.
func keepPreviousLogs(paths state.Paths) error {
	logs := []struct{ current, previous string }{
		{paths.DaemonLog(), paths.PreviousDaemonLog()},
		{paths.ConsoleLog(), paths.PreviousConsoleLog()},
	}
	for _, log := range logs {
		info, err := os.Lstat(log.current)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("check %s of the last boot: %w", log.current, err)
		}
		if info.Mode().IsRegular() && info.Size() > 0 {
			err = os.Rename(log.current, log.previous)
			if err != nil {
				return fmt.Errorf("keep %s of the last boot: %w", log.current, err)
			}
			continue
		}
		err = os.Remove(log.current)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove %s of the last boot: %w", log.current, err)
		}
	}
	return nil
}
