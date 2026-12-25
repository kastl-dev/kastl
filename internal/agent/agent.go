// Package agent implements kastl-agent, the init process (PID 1) inside the guest VM.
//
// It prepares the system (mounts, hostname, network, user, SSH), runs sshd,
// forwards vsock ports to guest-local TCP ports and handles shutdown requests.
package agent

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kastl-dev/kastl/internal/seed"
)

const (
	// fatalPowerOffDelay keeps the console readable before powering off after a fatal error.
	fatalPowerOffDelay = 3 * time.Second
)

// Shutdown budget. The daemon gives the guest guestShutdownTimeout (internal/daemon, 30 s)
// from its shutdown request until it ends the VMM like pulling the plug. The agent starts a
// deadline of shutdownBudget when the shutdown begins and bounds every step by it: stopping
// containers (containerStopTimeout), sshd (sshdStopTimeout) and all other processes
// (processStopTimeout, then killWaitTimeout after SIGKILL). That always leaves at least
// finalSyncReserve for the final sync, the unmounts and the read-only remount of the root.
const (
	// daemonShutdownTimeout mirrors guestShutdownTimeout of internal/daemon.
	daemonShutdownTimeout = 30 * time.Second
	// finalSyncReserve is the part of the daemon's timeout kept for sync and unmounts.
	finalSyncReserve = 8 * time.Second
	// shutdownBudget is the time from the start of the shutdown until the final sync.
	shutdownBudget = daemonShutdownTimeout - finalSyncReserve
	// processStopTimeout bounds the wait for processes to exit after SIGTERM on power off.
	processStopTimeout = 5 * time.Second
	// killWaitTimeout bounds the wait for processes to exit after SIGKILL on power off.
	killWaitTimeout = 2 * time.Second
)

// budgetWait returns how long a shutdown step starting at now may wait: at most limit, and
// only until reserve before deadline (the time later steps need), never negative.
func budgetWait(now, deadline time.Time, limit, reserve time.Duration) time.Duration {
	wait := deadline.Sub(now) - reserve
	if wait > limit {
		wait = limit
	}
	if wait < 0 {
		return 0
	}
	return wait
}

// Main is the entry point of the guest agent. It never returns when running as PID 1.
func Main() {
	// 'kastl cp' runs the binary in an SSH session of the login user. Never as init: the
	// kernel passes unknown command line words to init as arguments.
	if os.Getpid() != 1 && len(os.Args) == 2 && os.Args[1] == seed.ReceiveArg {
		os.Exit(Receive(os.Stdin, os.Stderr))
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, nil)).With("component", "kastl-agent")

	if os.Getpid() != 1 {
		logger.Error("kastl-agent must run as PID 1 inside the kastl VM")
		os.Exit(1)
	}

	// First, before anything is set up: on success it starts the agent again.
	reexecErr := reexecWithFileLimit()

	deadline, err := run(logger, reexecErr)
	if err != nil {
		logger.Error("fatal error", "err", err)
		time.Sleep(fatalPowerOffDelay)
		deadline = time.Now().Add(shutdownBudget)
	}
	powerOff(logger, deadline)
}

// run sets up the guest and blocks until a shutdown is requested. It returns the deadline of
// the shutdown budget, which started with the request. reexecErr is the result of
// reexecWithFileLimit. Besides mounting and
// configuring the system it takes over the duties systemd has on regular systems
// (limits, sysctls, tmpfiles, machine-id, syslog socket, fsck, cgroup delegation,
// runtime directory, container restarts and stops, power button, fstrim, /var/tmp
// cleanup, logrotate) and sets up zram swap.
func run(logger *slog.Logger, reexecErr error) (time.Time, error) {
	// Signals sent to PID 1 by the kernel (e.g. SIGINT for ctrl-alt-del) must not kill
	// the agent. See dropSignals for why they are caught instead of ignored.
	dropSignals(unix.SIGHUP, unix.SIGINT, unix.SIGTERM, unix.SIGPIPE)

	warnings := &warningList{}
	warnings.addAll(setBootLimits(reexecErr))

	err := mountEarly()
	if err != nil {
		return time.Time{}, fmt.Errorf("mount early filesystems: %w", err)
	}

	reaper := newReaper(logger)
	go reaper.run()

	rootWarnings, err := setupRoot(logger, reaper)
	warnings.addAll(rootWarnings)
	if err != nil {
		return time.Time{}, fmt.Errorf("set up root disk: %w", err)
	}

	err = mountBase()
	if err != nil {
		return time.Time{}, fmt.Errorf("mount base filesystems: %w", err)
	}

	err = startSyslog(logger, syslogSocket)
	if err != nil {
		warnings.add("syslog socket: %v", err)
	}
	warnings.addAll(applySysctls("/", procSysRoot))
	err = setupZramSwap()
	if errors.Is(err, errZramUnavailable) {
		logger.Info("no zram in the kernel, running without swap")
	} else if err != nil {
		warnings.add("zram swap: %v", err)
	}

	cfg, err := readSeed()
	if err != nil {
		return time.Time{}, err
	}

	err = setupSystem(logger, cfg)
	if err != nil {
		return time.Time{}, err
	}
	warnings.addAll(setupFiles("/", cfg.MachineID, cfg.Timezone, cfg.TimezoneData))

	// Before sshd and the containers start: the NVIDIA modules are loaded, then module loading
	// is locked for good (VMs without a GPU are locked by the kernel command line already).
	warnings.addAll(setupGPU(logger, reaper))
	err = lockModules(procSysRoot)
	if err != nil {
		warnings.add("%v", err)
	}

	user, err := lookupUser(cfg.User)
	if err != nil {
		return time.Time{}, err
	}

	dataWarnings, err := setupData(logger, reaper)
	warnings.addAll(dataWarnings)
	if err != nil {
		return time.Time{}, fmt.Errorf("set up data disk: %w", err)
	}

	repoDir, repoErr := guestRepoDir(user, cfg.RepoHomePath)
	shares, shareWarnings := setupShares(logger, cfg.Mounts, user, repoDir)
	warnings.addAll(shareWarnings)
	changes := newHostChanges(logger, shares)
	// Before sshd: the tmpfs must be root's before the login user runs anything.
	runtimeMounts := setupRuntimeMounts(logger, changes)
	setupRuntimeConfig(cfg, warnings)
	warnings.addAll(setupSubordinateIDs(user))

	caEnv, caWarnings := setupEgressCA(logger, reaper, "/", cfg.EgressCA)
	warnings.addAll(caWarnings)
	warnings.addAll(setupClaudeLogin(user, cfg.Claude))
	warnings.addAll(setupCodexLogin(user, cfg.Codex))
	warnings.addAll(setupRegistryLogins(user, cfg.Registries))
	env, sessionWarnings, err := setupSession(withDefaults(cfg.Env, caEnv), user)
	warnings.addAll(sessionWarnings)
	if err != nil {
		return time.Time{}, fmt.Errorf("set up session environment: %w", err)
	}

	err = setupSSH(cfg, user, env)
	if err != nil {
		return time.Time{}, fmt.Errorf("set up sshd: %w", err)
	}

	cgroup, err := setupCgroups(cgroupRoot, user.UID, user.GID)
	if err != nil {
		warnings.add("cgroup delegation: %v", err)
	}

	shutdown := newShutdownRequest()
	err = watchPowerButton(logger, inputDir, shutdown.Request)
	if err != nil {
		warnings.add("power button: %v", err)
	}

	sv := newSupervisor(logger, reaper, warnings, cgroup)
	go sv.runSSHD()
	restart := startContainerRestart(func(stopping func() bool) {
		restartContainers(logger, reaper, user, env, cgroup, stopping)
	})
	go runMaintenance(logger, reaper)

	warnings.addAll(serveHostPorts(logger, cfg.HostPorts))
	ports := append([]int{sshPort}, cfg.ForwardPorts...)
	for _, port := range ports {
		go serveForward(logger, port)
	}
	var repo *repoStatus
	if repoErr != nil {
		warnings.add("repository status: %v", repoErr)
	} else if repoDir != "" {
		repo = newRepoStatus(logger.With("component", "repo-status"), userGitRunner(reaper, user, env, repoDir))
	}
	go serveControl(logger, sv, warnings, repo, changes, runtimeMounts, shutdown.Request)

	logger.Info("guest ready", "user", user.Name, "ports", ports)
	<-shutdown.Done()

	deadline := time.Now().Add(shutdownBudget)
	logger.Info("shutdown requested", "budget", shutdownBudget)
	// Write everything to disk before anything that may take long: stopping containers
	// can use up the host's shutdown timeout, which then ends the VMM like pulling the plug.
	// Without this, files written shortly before (e.g. podman's layer metadata) were empty
	// on the next boot.
	unix.Sync()
	// Later steps keep their share: sshd, then SIGTERM and SIGKILL to the rest. The start of
	// the containers at boot may still run (a shutdown right after the boot): it starts no
	// further ones and is awaited within the time of the stop, so the stop sees what it started.
	const laterSteps = sshdStopTimeout + processStopTimeout + killWaitTimeout
	if !restart.settle(budgetWait(time.Now(), deadline, containerStopTimeout, laterSteps)) {
		logger.Warn("containers are still being started, stopping those that run")
	}
	stopContainers(logger, reaper, user, env, cgroup,
		budgetWait(time.Now(), deadline, containerStopTimeout, laterSteps))
	sv.stop(budgetWait(time.Now(), deadline, sshdStopTimeout, processStopTimeout+killWaitTimeout))
	return deadline, nil
}

// setupRuntimeConfig applies device modes, mount propagation and the podman configuration.
// All of them are non-fatal.
func setupRuntimeConfig(cfg *seed.Seed, warnings *warningList) {
	err := setDeviceModes()
	if err != nil {
		warnings.add("device modes: %v", err)
	}

	err = makeMountsShared()
	if err != nil {
		warnings.add("mount propagation: %v", err)
	}

	err = setupPodman()
	if err != nil {
		warnings.add("podman config: %v", err)
	}
}

// readSeed locates the seed disk by its serial and decodes it.
func readSeed() (*seed.Seed, error) {
	dev, err := findDiskBySerial(seed.SeedSerial)
	if err != nil {
		return nil, err
	}

	f, err := os.Open(dev)
	if err != nil {
		return nil, fmt.Errorf("open seed disk %s: %w", dev, err)
	}
	defer func() {
		_ = f.Close() // Read-only device.
	}()

	cfg, err := seed.Decode(f)
	if err != nil {
		return nil, fmt.Errorf("seed disk %s: %w", dev, err)
	}
	return cfg, nil
}

// powerOff terminates all processes within the shutdown budget ending at deadline, syncs and
// unmounts filesystems and powers off the VM.
func powerOff(logger *slog.Logger, deadline time.Time) {
	_ = unix.Kill(-1, unix.SIGTERM) // Best effort: there might be no other processes.
	waitForProcesses(budgetWait(time.Now(), deadline, processStopTimeout, killWaitTimeout))
	_ = unix.Kill(-1, unix.SIGKILL) // Best effort: remaining processes are killed.
	// Killed processes keep their files open until they have exited.
	waitForProcesses(budgetWait(time.Now(), deadline, killWaitTimeout, 0))

	unix.Sync()
	unmountAll(logger, unmountTargets(logger), unix.Unmount)
	err := unix.Mount("", "/", "", unix.MS_REMOUNT|unix.MS_RDONLY, "")
	if err != nil {
		logger.Warn("remount root read-only failed", "err", err)
	}
	unix.Sync()

	err = unix.Reboot(unix.LINUX_REBOOT_CMD_POWER_OFF)
	if err != nil {
		logger.Error("power off failed", "err", err)
	}
	// Reaching this point means the reboot syscall failed; PID 1 must not exit.
	select {}
}

// unmountAll unmounts the targets in order with unmount (unix.Unmount in production).
// Targets that are not mounted are skipped. A target that is still busy is detached
// lazily (MNT_DETACH), so it disappears from the namespace and is unmounted once the last
// user is gone; failures are logged, as nothing else can be done during power off.
func unmountAll(logger *slog.Logger, targets []string, unmount func(target string, flags int) error) {
	for _, target := range targets {
		err := unmount(target, 0)
		if errors.Is(err, unix.EBUSY) {
			logger.Warn("filesystem busy, detaching it", "target", target)
			err = unmount(target, unix.MNT_DETACH)
		}
		if err != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOENT) {
			logger.Warn("unmount failed", "target", target, "err", err)
		}
	}
}

// unmountTargets returns the mounts to unmount before power off, see shutdownTargets.
func unmountTargets(logger *slog.Logger) []string {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		logger.Warn("read mountinfo", "err", err)
		return []string{dataMountTemp, "/home", "/sys/fs/cgroup"}
	}
	return shutdownTargets(parseMountPoints(string(data)))
}

// shutdownTargets returns the mounts to unmount before power off, given the current mount
// points: the data disk at its temporary mount point (left there if setupData failed),
// everything below /home deepest first (e.g. virtiofs shares), then /home itself and the
// cgroup filesystem.
func shutdownTargets(points []string) []string {
	var targets []string
	for _, p := range points {
		if p == dataMountTemp {
			targets = append(targets, dataMountTemp)
			break
		}
	}
	targets = append(targets, mountsBelow(points, "/home")...)
	return append(targets, "/home", "/sys/fs/cgroup")
}

// parseMountPoints returns the mount points listed in /proc/self/mountinfo content.
func parseMountPoints(mountinfo string) []string {
	var points []string
	for _, line := range strings.Split(mountinfo, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		points = append(points, unescapeMountinfo(fields[4]))
	}
	return points
}

// unescapeMountinfo decodes the octal escapes (\040 etc.) the kernel uses in mountinfo.
func unescapeMountinfo(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			value, err := strconv.ParseUint(s[i+1:i+4], 8, 8)
			if err == nil {
				b.WriteByte(byte(value))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// mountsBelow returns the distinct mount points strictly below root, deepest first.
func mountsBelow(points []string, root string) []string {
	var (
		prefix = strings.TrimSuffix(root, "/") + "/"
		seen   = make(map[string]bool)
		below  []string
	)
	for _, p := range points {
		if !strings.HasPrefix(p, prefix) || seen[p] {
			continue
		}
		seen[p] = true
		below = append(below, p)
	}
	sort.SliceStable(below, func(i, j int) bool {
		return strings.Count(below[i], "/") > strings.Count(below[j], "/")
	})
	return below
}

// waitForProcesses reaps children until none are left or the timeout expires.
func waitForProcesses(timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		var ws unix.WaitStatus
		pid, err := unix.Wait4(-1, &ws, unix.WNOHANG, nil)
		if errors.Is(err, unix.ECHILD) {
			return
		}
		if pid <= 0 {
			time.Sleep(50 * time.Millisecond)
		}
	}
}
