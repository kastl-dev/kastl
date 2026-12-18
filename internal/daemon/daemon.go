// Package daemon supervises a running kastl VM on the host: cloud-hypervisor, passt
// and the TCP-to-vsock port forwards.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/desertbit/closer/v4"
	"golang.org/x/sys/unix"

	"github.com/kastl-dev/kastl/internal/agentclient"
	"github.com/kastl-dev/kastl/internal/egress"
	"github.com/kastl-dev/kastl/internal/gitguard"
	"github.com/kastl-dev/kastl/internal/gpu"
	"github.com/kastl-dev/kastl/internal/logcap"
	"github.com/kastl-dev/kastl/internal/netfilter"
	"github.com/kastl-dev/kastl/internal/seed"
	"github.com/kastl-dev/kastl/internal/state"
	"github.com/kastl-dev/kastl/internal/vm"
	"github.com/kastl-dev/kastl/internal/vmfs"
	"github.com/kastl-dev/kastl/internal/vmnet"
	"github.com/kastl-dev/kastl/internal/vsock"
)

const (
	// socketWaitTimeout bounds waiting for a helper to create its socket.
	socketWaitTimeout = 10 * time.Second
	// guestShutdownTimeout bounds a graceful guest power off. The guest agent plans its own
	// shutdown steps within it: daemonShutdownTimeout in internal/agent mirrors it and must
	// change with it.
	guestShutdownTimeout = 30 * time.Second
	// vmmShutdownTimeout bounds the cloud-hypervisor API shutdown before killing it.
	vmmShutdownTimeout = 10 * time.Second
	// vsockDialTimeout bounds connecting a forwarded port to the guest.
	vsockDialTimeout = 10 * time.Second
	// acceptBackoffMin and acceptBackoffMax bound the wait before retrying a temporary
	// accept error; the wait doubles on every consecutive failure.
	acceptBackoffMin = 5 * time.Millisecond
	acceptBackoffMax = time.Second
)

// Forward maps a host TCP port on 127.0.0.1 to a guest TCP port.
type Forward struct {
	HostPort  int `json:"hostPort"`
	GuestPort int `json:"guestPort"`
}

// Spec is everything the daemon needs to run a VM. It is written by `kastl start`.
type Spec struct {
	Name string `json:"name"`
	// VMMBinary is the cloud-hypervisor executable. Empty uses cloud-hypervisor from PATH.
	VMMBinary string    `json:"vmmBinary"`
	VM        vm.Spec   `json:"vm"`
	Forwards  []Forward `json:"forwards"`
	// Shares are host directories exported via virtiofsd. Their tags and sockets
	// must match VM.FS.
	Shares []vmfs.Share `json:"shares"`
	// Mounts describes the configured mounts the VM was started with (config.Mount.String).
	// The daemon does not use it; status and kastl ui compare it with the config to show a
	// needed restart.
	Mounts []string `json:"mounts"`
	// AllowPrivate are private destinations the guest may reach through passt in addition
	// to the internet (local override network.allowPrivate, see netfilter.Filter).
	AllowPrivate []netip.Prefix `json:"allowPrivate,omitempty"`
	// AllowHosts are the host names of network.allowPrivate with the addresses kastl start
	// resolved them to on the host (none if resolving failed). The daemon allows the
	// addresses like AllowPrivate; status shows them.
	AllowHosts map[string][]netip.Addr `json:"allowHosts,omitempty"`
	// NetfilterSocket is the control socket of the passt sandbox, through which the daemon
	// updates the blocked host routes when the routes of the host change; required with
	// VM.PasstSocket.
	NetfilterSocket string `json:"netfilterSocket,omitempty"`
	// PastaPIDFile is where pasta writes its PID once it configured the network namespace
	// of the passt sandbox; required with VM.PasstSocket.
	PastaPIDFile string `json:"pastaPidFile,omitempty"`
	// Egress runs the egress proxy instead of passt (proxy mode, VM.PasstSocket empty): the
	// guest reaches the internet only through it. Nil: no proxy.
	Egress *egress.Spec `json:"egress,omitempty"`
	// Credentials are the sources of the secrets the daemon hands to the egress proxy.
	Credentials []CredentialSource `json:"credentials,omitempty"`
	// HostPorts are the ports on the host's loopback the guest may connect to
	// (network.hostPorts, over vsock seed.HostPortsPort).
	HostPorts []int `json:"hostPorts,omitempty"`
	// StateRoots are kastl's VM directories: host ports of other VMs (their SSH and forwarded
	// ports) are refused (state.Roots.OtherVMPorts). Empty with no host ports.
	StateRoots state.Roots `json:"stateRoots"`
	PIDFile    string      `json:"pidFile"`
	// LockFile is locked (flock) for the whole lifetime of the daemon, so a second daemon
	// for the same VM refuses to start instead of booting the same disks twice. Optional.
	LockFile string `json:"lockFile"`
	// VMMPIDFile receives the cloud-hypervisor PID (resource usage in status/ui). Optional.
	VMMPIDFile string `json:"vmmPidFile"`
	// RepoStatusFile receives the status of the guest repository right before the guest is
	// shut down, so uncommitted work in a stopped VM is known (destroy warnings). Optional.
	RepoStatusFile string `json:"repoStatusFile,omitempty"`
	// WarningsFile receives warnings of the running daemon as a JSON list, e.g. a crashed
	// passt or virtiofsd (see ReadWarnings). It is removed when the daemon starts and
	// stops. Optional.
	WarningsFile string `json:"warningsFile,omitempty"`
	// ControlSocket is where the daemon takes host commands while the VM runs (runtime
	// mounts, ControlClient). Empty: none (a VM started by an older kastl).
	ControlSocket string `json:"controlSocket,omitempty"`
	// RuntimeMountsFile receives the shares added while the VM runs (ReadRuntimeMounts),
	// removed when the daemon starts and stops. Required with ControlSocket.
	RuntimeMountsFile string `json:"runtimeMountsFile,omitempty"`
	// Workspace is the project folder and KastlDirs are kastl's own directories: a share
	// added while the VM runs is checked against them (config.RuntimeMountSource).
	Workspace string   `json:"workspace,omitempty"`
	KastlDirs []string `json:"kastlDirs,omitempty"`
	// GuestUID and GuestGID are the login user's IDs, mapped to the host user in shares
	// added while the VM runs.
	GuestUID int `json:"guestUid,omitempty"`
	GuestGID int `json:"guestGid,omitempty"`
	// Log is the daemon log (the log path given to Spawn): the daemon writes its own output
	// and that of its children to it, limited in size (CaptureOutput). Empty: the output
	// stays where it goes (tests).
	Log string `json:"log,omitempty"`
	// ConsoleLog receives the guest serial console, read from VM.ConsoleSocket and limited
	// in size. Empty: the console is not read (tests).
	ConsoleLog string `json:"consoleLog,omitempty"`
	// GuestShutdownTimeout replaces the default bound of a graceful guest power off and
	// ClockSyncInterval the default interval of guest clock updates, if > 0. Only the
	// end-to-end tests set them (see TimingFromEnv) to avoid waiting for the defaults.
	GuestShutdownTimeout time.Duration `json:"guestShutdownTimeout,omitempty"`
	ClockSyncInterval    time.Duration `json:"clockSyncInterval,omitempty"`
}

// Environment variables that set the test timings of the spec (Go durations, e.g. "5s").
// They are read by 'kastl start' on the host, never from the config (which comes from the VM).
const (
	GuestShutdownTimeoutEnv = "KASTL_GUEST_SHUTDOWN_TIMEOUT"
	ClockSyncIntervalEnv    = "KASTL_CLOCK_SYNC_INTERVAL"
)

// TimingFromEnv returns GuestShutdownTimeout and ClockSyncInterval from the environment
// variables above; unset variables yield 0 (the default).
func TimingFromEnv(getenv func(string) string) (shutdown, clockSync time.Duration, err error) {
	parse := func(name string) (time.Duration, error) {
		value := getenv(name)
		if value == "" {
			return 0, nil
		}
		d, err := time.ParseDuration(value)
		if err != nil || d <= 0 {
			return 0, fmt.Errorf("%s=%q: want a positive duration like 5s", name, value)
		}
		return d, nil
	}
	shutdown, err = parse(GuestShutdownTimeoutEnv)
	if err != nil {
		return 0, 0, err
	}
	clockSync, err = parse(ClockSyncIntervalEnv)
	if err != nil {
		return 0, 0, err
	}
	return shutdown, clockSync, nil
}

// Daemon supervises the processes of a single VM.
type Daemon struct {
	closer.Closer

	spec   Spec
	logger *slog.Logger

	chCmd *exec.Cmd
	// warnings are problems found while the VM runs (see Spec.WarningsFile).
	warnings *warningList
	// chExited is closed once cloud-hypervisor was reaped; chWaitErr is its exit error,
	// readable after chExited is closed.
	chExited  chan struct{}
	chWaitErr error
	// consoleDone is closed once the console reader ended (see readConsole).
	consoleDone chan struct{}

	// Shutdown timeouts; fields so tests can shorten them.
	guestShutdownTimeout time.Duration
	vmmShutdownTimeout   time.Duration
	// guardRescanInterval is how often an incompletely watched writable share is
	// checked for Git repositories; a field so tests can shorten it.
	guardRescanInterval time.Duration

	// repoStatusMx serializes writes of the saved repository status; repoStatusFinal is
	// set by the save at the stop, after which periodic saves still running are dropped
	// (they would overwrite the AtStop status destroy relies on).
	repoStatusMx    sync.Mutex
	repoStatusFinal bool
}

// Run starts the daemon for spec and blocks until it is closed by a signal or the VM exits.
func Run(spec Spec, logger *slog.Logger) error {
	cl := closer.New()
	closer.CloseOnInterrupt(cl)

	d, err := New(cl, spec, logger)
	if err != nil {
		return err
	}

	<-d.ClosedChan()
	return d.CloseErr()
}

// New starts all VM processes. Closing the daemon shuts the VM down gracefully.
func New(cl closer.Closer, spec Spec, logger *slog.Logger) (d *Daemon, err error) {
	err = closer.HookWithErr(cl, func(h closer.H) error {
		d = &Daemon{
			Closer:   cl,
			spec:     spec,
			logger:   logger,
			chExited: make(chan struct{}),

			guestShutdownTimeout: guestShutdownTimeout,
			vmmShutdownTimeout:   vmmShutdownTimeout,
			guardRescanInterval:  guardRescanInterval,
		}
		if spec.GuestShutdownTimeout > 0 {
			d.guestShutdownTimeout = spec.GuestShutdownTimeout
		}
		// systemd read the caller's environment from it before it started the daemon (see
		// Spawn); it holds the caller's secrets, so it does not stay.
		removeEnvironmentFile(spec.PIDFile, logger)

		// Take the lock before touching any shared file: a second daemon must neither
		// overwrite the PID file nor remove the sockets of the running one.
		if spec.LockFile != "" {
			lock, err := state.TryLock(spec.LockFile)
			if errors.Is(err, state.ErrLocked) {
				return fmt.Errorf("another daemon is already running for VM %q", spec.Name)
			}
			if err != nil {
				return err
			}
			h.OnClose(func() {
				_ = lock.Release() // Released by the kernel on exit anyway.
			})
		}

		err := os.WriteFile(spec.PIDFile, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600)
		if err != nil {
			return fmt.Errorf("write pid file: %w", err)
		}
		h.OnClose(func() {
			_ = os.Remove(spec.PIDFile) // Stale PID files are detected by the CLI anyway.
		})

		d.warnings = &warningList{path: spec.WarningsFile, onError: func(err error) {
			logger.Warn("record warning failed", "err", err)
		}}
		if spec.WarningsFile != "" {
			err = os.Remove(spec.WarningsFile)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("remove stale warnings: %w", err)
			}
			h.OnClose(func() {
				// A deferred write must not bring it back.
				d.warnings.stop()
				_ = os.Remove(spec.WarningsFile) // The CLI reads it only while the daemon runs.
			})
		}

		sockets := []string{spec.VM.APISocket, spec.VM.VsockSocket, spec.VM.ConsoleSocket, spec.VM.PasstSocket, spec.NetfilterSocket, hostPortsSocket(spec)}
		if spec.Egress != nil {
			sockets = append(sockets, spec.Egress.ConnectSocket, spec.Egress.DNSSocket, spec.Egress.ControlSocket, spec.Egress.StatusFile)
		}
		for _, share := range spec.Shares {
			sockets = append(sockets, share.Socket)
		}
		for _, sock := range sockets {
			err = removeStale(sock)
			if err != nil {
				return err
			}
		}

		// Bind the forwarded ports before booting: a busy port must fail before a VM
		// runs on the disks.
		listeners := make([]net.Listener, 0, len(spec.Forwards))
		for _, fwd := range spec.Forwards {
			ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(fwd.HostPort)))
			if err != nil {
				return fmt.Errorf("listen on 127.0.0.1:%d: %w", fwd.HostPort, err)
			}
			h.OnClosing(func() {
				_ = ln.Close() // Unblocks the accept loop.
			})
			listeners = append(listeners, ln)
		}

		// Stopped together after the VM: they usually end with its vhost-user connections,
		// and the unit stop budget (unitStopTimeout) has room for one helperStopTimeout.
		var helpers []*helper
		h.OnClose(func() {
			stopHelpers(helpers, helperStopTimeout)
			if spec.PastaPIDFile != "" {
				_ = os.Remove(spec.PastaPIDFile) // Best effort; replaced on the next start.
			}
		})

		if spec.VM.PasstSocket != "" || spec.Egress != nil {
			inner, socket, name := vmnet.PasstCommand(spec.VM.PasstSocket), spec.VM.PasstSocket, "passt"
			if spec.Egress != nil {
				inner, socket, name, err = egressCommand(*spec.Egress)
				if err != nil {
					return err
				}
			}
			sandbox, pasta, block, err := d.startPasst(inner, socket, name)
			if err != nil {
				return err
			}
			helpers = append(helpers, sandbox, pasta) // The sandbox ends passt.
			d.watch(sandbox, name+" ended: the VM has no network")
			d.watch(pasta, "pasta ended: the VM has no network")
			watcher := d.newHostRouteWatcher(spec.NetfilterSocket)
			closer.Routine(d.Closer, func() error {
				return watcher.run(d.ClosingChan(), block)
			})
		}

		if spec.Egress != nil && len(spec.Credentials) > 0 {
			credentials := newCredentialManager(spec.Egress.ControlSocket, spec.Credentials, d.warnings, d.logger)
			closer.Routine(d.Closer, func() error {
				return credentials.run(d.ClosingChan())
			})
		}
		if len(spec.HostPorts) > 0 {
			err = d.listenHostPorts(h)
			if err != nil {
				return err
			}
		}

		// Open the roots of the writable shares before the guest can change them: with
		// nested mounts it could replace an inner root with a symlink (see gitguard.Open).
		guards := make([]*gitguard.Guard, len(spec.Shares))
		for i, share := range spec.Shares {
			if share.ReadOnly {
				continue
			}
			guard, err := gitguard.Open(share.Source)
			if err != nil {
				return fmt.Errorf("writable mount: %w", err)
			}
			// Closing hooks (the change forwarders) end before.
			h.OnClose(func() {
				_ = guard.Close() // O_PATH descriptor.
			})
			guards[i] = guard
		}

		for _, share := range spec.Shares {
			virtiofsd, err := d.startVirtiofsd(share)
			if err != nil {
				return err
			}
			helpers = append(helpers, virtiofsd)
			d.watch(virtiofsd, fmt.Sprintf("virtiofsd for %s ended: its mount in the VM fails", share.Source))
		}

		var console *logcap.Writer
		if spec.ConsoleLog != "" {
			console, err = logcap.Open(spec.ConsoleLog, logcap.DefaultLimit)
			if err != nil {
				return fmt.Errorf("console log: %w", err)
			}
			h.OnClose(func() {
				d.waitConsole(consoleDrainTimeout)
				_ = console.Close() // Nothing buffered; the reader ended or gave up.
			})
		}

		err = d.startCloudHypervisor()
		if err != nil {
			return err
		}
		h.OnClosingWithErr(d.shutdownVM)
		if console != nil {
			d.consoleDone = make(chan struct{})
			go d.readConsole(console)
		}

		for i, fwd := range spec.Forwards {
			ln := listeners[i]
			closer.Routine(d.Closer, func() error {
				return d.acceptLoop(ln, fwd)
			})
		}

		clock := newClockSync(agentclient.New(spec.VM.VsockSocket), logger)
		if spec.ClockSyncInterval > 0 {
			clock.syncInterval = spec.ClockSyncInterval
		}
		if spec.RepoStatusFile != "" {
			closer.Routine(d.Closer, d.saveRepoStatusLoop)
		}
		closer.Routine(d.Closer, func() error {
			return clock.run(d.ClosingChan())
		})

		// Stop reporting host changes before the guest shuts down (closing hooks run in
		// LIFO order, so before shutdownVM), as the reports would fail meanwhile.
		changes := closer.OneWay(d.Closer)
		h.OnClosing(func() {
			_ = changes.Close() // Errors of the forwarders are logged by them.
		})
		// The guards keep renaming Git repositories until the guest is gone: the children of a
		// closer close after its closing hooks, so after shutdownVM.
		guarding := closer.OneWay(d.Closer)
		agent := agentclient.New(spec.VM.VsockSocket)
		for i, share := range spec.Shares {
			d.forwardChanges(changes, guarding, share, guards[i], agent)
		}

		if spec.ControlSocket != "" {
			err = d.startRuntimeMounts(h, changes, agent)
			if err != nil {
				return err
			}
		}

		logger.Info("vm started", "name", spec.Name, "forwards", spec.Forwards)
		return nil
	})
	return d, err
}

// startPasst starts inner (passt, or the egress proxy; name for messages) in its filtered
// network namespace and waits for socket (passt: its vhost-user socket): first the sandbox
// (vmnet.SandboxCommand) in new user and network namespaces, which installs the filter, then
// pasta, which joins its namespaces and connects them to the host network. Once pasta
// configured the namespace, the daemon lets the sandbox add its routes and start inner.
// inner ends with the sandbox, pasta once the namespace is gone. It returns the sandbox,
// pasta and the host routes blocked at the start, the base of later updates
// (hostRouteWatcher).
func (d *Daemon) startPasst(inner []string, socket, name string) (sandbox, pasta *helper, block []netip.Prefix, err error) {
	if d.spec.PastaPIDFile == "" {
		return nil, nil, nil, errors.New("daemon spec: no PID file for pasta")
	}
	if d.spec.NetfilterSocket == "" {
		return nil, nil, nil, errors.New("daemon spec: no netfilter control socket")
	}
	self, err := os.Executable()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("locate kastl executable: %w", err)
	}
	// Also block what the host does not send to the internet (LAN with global IPv6
	// addresses, VPN routes, the host's own addresses). Without these routes the filter
	// would miss networks outside the private ranges, so their absence stops the start.
	block, err = netfilter.HostRoutePrefixes()
	if err != nil {
		return nil, nil, nil, err
	}
	allow := slices.Clone(d.spec.AllowPrivate)
	for _, addrs := range d.spec.AllowHosts {
		for _, addr := range addrs {
			allow = append(allow, netip.PrefixFrom(addr, addr.BitLen()))
		}
	}
	// Stable order for the log (the host names come from a map).
	slices.SortFunc(allow, func(a, b netip.Prefix) int {
		byAddr := a.Addr().Compare(b.Addr())
		if byAddr != 0 {
			return byAddr
		}
		return a.Bits() - b.Bits()
	})
	d.logger.Info("network filter", "hostRoutes", block, "allow", allow)
	argv, err := vmnet.SandboxCommand(self, inner, d.spec.NetfilterSocket, allow, block)
	if err != nil {
		return nil, nil, nil, err
	}

	ready, signalReady, err := os.Pipe()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("create readiness pipe of the passt sandbox: %w", err)
	}
	defer func() {
		// Closed without the byte, the sandbox reads end of file and exits: pasta failed.
		_ = signalReady.Close()
	}()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	cmd.ExtraFiles = []*os.File{ready} // vmnet.SandboxReadyFD
	cmd.SysProcAttr = sandboxAttr()
	sandbox, err = startHelper(cmd)
	_ = ready.Close() // The sandbox has its own copy; a close error changes nothing.
	if err != nil {
		return nil, nil, nil, fmt.Errorf("start passt sandbox: %w", err)
	}

	// pasta joins the namespaces by PID: never hand it the PID of a sandbox that already
	// ended (the sandbox waits for pasta before anything that can fail), it may be reused.
	select {
	case <-sandbox.exited:
		return nil, nil, nil, fmt.Errorf("passt sandbox ended at once (%v), see the daemon log", sandbox.err)
	default:
	}
	pasta, err = d.startPasta(sandbox.cmd.Process.Pid)
	if err != nil {
		sandbox.stop(time.Second)
		return nil, nil, nil, err
	}
	stopBoth := func() {
		sandbox.stop(time.Second)
		pasta.stop(time.Second)
	}
	_, err = signalReady.Write([]byte{1})
	if err != nil {
		stopBoth()
		return nil, nil, nil, fmt.Errorf("signal the passt sandbox: %w", err)
	}
	err = sandbox.waitForFile(socket, socketWaitTimeout)
	if err != nil {
		stopBoth()
		return nil, nil, nil, fmt.Errorf("%s (network filter): %w", name, err)
	}
	return sandbox, pasta, block, nil
}

// sandboxAttr returns the process attributes of the passt sandbox: new user and network
// namespaces in which the host user keeps its own ID (not root) and the sandbox gets only
// CAP_NET_ADMIN (ambient) for its nftables filter and routes, and nothing on the host. The
// daemon creates the namespaces instead of pasta, see package vmnet. Not root: passt maps
// its user into a namespace of its own, and mapping uid 0 of the parent namespace needs
// CAP_SETFCAP there, which SELinux does not grant passt_t ("Couldn't write to
// /proc/<pid>/uid_map"). As an ordinary user in the sandbox (netfilter.Run drops the
// capability before it starts passt), passt runs as if the daemon started it directly.
func sandboxAttr() *syscall.SysProcAttr {
	uid := os.Getuid()
	gid := os.Getgid()
	return &syscall.SysProcAttr{
		Pdeathsig:                  syscall.SIGTERM,
		Cloneflags:                 syscall.CLONE_NEWUSER | syscall.CLONE_NEWNET,
		UidMappings:                []syscall.SysProcIDMap{{ContainerID: uid, HostID: uid, Size: 1}},
		GidMappings:                []syscall.SysProcIDMap{{ContainerID: gid, HostID: gid, Size: 1}},
		GidMappingsEnableSetgroups: false,
		AmbientCaps:                []uintptr{unix.CAP_NET_ADMIN},
	}
}

// startPasta starts pasta for the namespaces of the passt sandbox pid and waits until it
// configured the network namespace: pasta writes its PID file only then.
func (d *Daemon) startPasta(pid int) (*helper, error) {
	err := os.Remove(d.spec.PastaPIDFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("remove stale pasta PID file: %w", err)
	}
	argv := vmnet.PastaCommand(pid, d.spec.PastaPIDFile)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
	proc, err := startHelper(cmd)
	if err != nil {
		return nil, fmt.Errorf("start pasta: %w", err)
	}
	err = proc.waitForContent(d.spec.PastaPIDFile, socketWaitTimeout)
	if err != nil {
		proc.stop(time.Second)
		return nil, fmt.Errorf("pasta: %w", err)
	}
	return proc, nil
}

// startVirtiofsd starts virtiofsd for a share and waits for its socket.
func (d *Daemon) startVirtiofsd(share vmfs.Share) (*helper, error) {
	binary, err := vmfs.FindVirtiofsd()
	if err != nil {
		return nil, err
	}

	argv := share.Command(binary)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}

	proc, err := startHelper(cmd)
	if err != nil {
		return nil, fmt.Errorf("start virtiofsd for %s: %w", share.Source, err)
	}

	err = proc.waitForFile(share.Socket, socketWaitTimeout)
	if err != nil {
		proc.stop(time.Second)
		return nil, fmt.Errorf("virtiofsd for %s: %w", share.Source, err)
	}
	d.logger.Info("virtiofsd started", "source", share.Source, "tag", share.Tag, "readOnly", share.ReadOnly)
	return proc, nil
}

// startCloudHypervisor starts the VMM and a routine closing the daemon when it exits.
func (d *Daemon) startCloudHypervisor() error {
	binary := d.spec.VMMBinary
	if binary == "" {
		binary = "cloud-hypervisor"
	}
	err := d.spec.VM.Validate()
	if err != nil {
		return fmt.Errorf("invalid vm spec: %w", err)
	}
	if len(d.spec.VM.GPUs) > 0 {
		// cloud-hypervisor inherits the limit and pins the whole guest memory for the DMA of
		// the passed-through GPU.
		err = gpu.RaiseMemlock(d.spec.VM.MemoryBytes)
		if err != nil {
			return fmt.Errorf("GPU passthrough: %w", err)
		}
		// The prerequisite check of kastl start ran in the user's shell; the daemon may have other
		// groups, e.g. those of a systemd user manager started before the user joined kvm.
		// Checked by kastl start too, but the GPU may have lost power since: cloud-hypervisor
		// would pass it through anyway and the guest would see an empty slot.
		for _, address := range d.spec.VM.GPUs {
			device, err := gpu.RealHost().Get(address)
			if err != nil {
				return fmt.Errorf("GPU passthrough: %w", err)
			}
			if device.Unresponsive {
				return fmt.Errorf("GPU passthrough: %s: %s", address, gpu.UnresponsiveProblem(device))
			}
		}
		err = gpu.RealHost().CheckAccess(d.spec.VM.GPUs)
		if err != nil {
			return fmt.Errorf("GPU passthrough: the VM daemon cannot open %w; it has the groups of the process that "+
				"started it (in a systemd user unit: of the user manager, which keeps those it started with; "+
				"log out of all sessions or reboot after joining the group with access)", err)
		}
	}

	d.chCmd = exec.Command(binary, d.spec.VM.Args()...)
	d.chCmd.Stdout = os.Stderr
	d.chCmd.Stderr = os.Stderr
	d.chCmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}

	// A stop request (SIGTERM) during the setup closes the daemon before the VMM exists:
	// starting it now would boot a VM nobody waits for.
	if d.IsClosing() {
		return errors.New("stopped before the VM was started")
	}
	err = d.chCmd.Start()
	if err != nil {
		return fmt.Errorf("start cloud-hypervisor: %w", err)
	}
	if d.spec.VMMPIDFile != "" {
		err = os.WriteFile(d.spec.VMMPIDFile, []byte(strconv.Itoa(d.chCmd.Process.Pid)+"\n"), 0o600)
		if err != nil {
			d.logger.Warn("write vmm pid file failed", "err", err)
		}
	}

	// The VMM is reaped in a plain goroutine: closer.Routine skips its function if the
	// closer is already closing, and shutdownVM would then wait for chExited forever.
	go func() {
		d.chWaitErr = d.chCmd.Wait()
		if d.spec.VMMPIDFile != "" {
			_ = os.Remove(d.spec.VMMPIDFile) // Readers verify the process anyway.
		}
		close(d.chExited)
	}()
	// Closes the daemon when the VM powers off by itself.
	closer.Routine(d.Closer, func() error {
		select {
		case <-d.chExited:
		case <-d.ClosingChan():
			return nil // shutdownVM stops the VM.
		}
		if d.IsClosing() {
			return nil
		}
		if d.chWaitErr != nil {
			return fmt.Errorf("cloud-hypervisor exited: %w", d.chWaitErr)
		}
		d.logger.Info("vm powered off")
		return nil
	})
	return nil
}

// shutdownVM powers off the guest gracefully, falling back to the VMM API and finally SIGKILL.
func (d *Daemon) shutdownVM() error {
	select {
	case <-d.chExited:
		return nil
	default:
	}

	d.saveRepoStatus(shutdownRepoStatusTimeout, true)
	d.logger.Info("shutting down guest")
	ctx, cancel := context.WithTimeout(context.Background(), d.guestShutdownTimeout)
	defer cancel()

	err := d.requestGuestPowerOff(ctx)
	if err != nil {
		d.logger.Warn("graceful guest shutdown failed", "err", err)
	} else {
		exited := d.waitGuestPowerOff(ctx)
		if exited {
			return nil
		}
	}

	// The VM may have powered off while the VMM keeps running; stop the VMM.
	apiCtx, apiCancel := context.WithTimeout(context.Background(), d.vmmShutdownTimeout)
	defer apiCancel()
	err = vm.NewClient(d.spec.VM.APISocket).ShutdownVMM(apiCtx)
	if err != nil {
		d.logger.Warn("vmm shutdown request failed", "err", err)
	}

	select {
	case <-d.chExited:
		return nil
	case <-apiCtx.Done():
	}

	d.logger.Warn("killing cloud-hypervisor")
	err = d.chCmd.Process.Kill()
	if err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("kill cloud-hypervisor: %w", err)
	}
	<-d.chExited
	return nil
}

// requestGuestPowerOff asks the agent to power off the guest. If the agent's control API is
// unreachable, it presses the ACPI power button instead, which the agent handles as well.
func (d *Daemon) requestGuestPowerOff(ctx context.Context) error {
	agentErr := agentclient.New(d.spec.VM.VsockSocket).Shutdown(ctx)
	if agentErr == nil {
		return nil
	}
	d.logger.Warn("agent shutdown request failed, pressing the power button", "err", agentErr)

	err := vm.NewClient(d.spec.VM.APISocket).PowerButton(ctx)
	if err != nil {
		return errors.Join(agentErr, fmt.Errorf("press power button: %w", err))
	}
	return nil
}

// waitGuestPowerOff waits until cloud-hypervisor exits (returns true) or the guest
// is no longer running while the VMM keeps running (returns false).
func (d *Daemon) waitGuestPowerOff(ctx context.Context) bool {
	client := vm.NewClient(d.spec.VM.APISocket)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-d.chExited:
			return true
		case <-ctx.Done():
			d.logger.Warn("guest did not power off in time")
			return false
		case <-ticker.C:
		}

		vmState, err := client.State(ctx)
		if err == nil && vmState != "Running" {
			d.logger.Info("guest powered off", "state", vmState)
			return false
		}
	}
}

// acceptLoop forwards accepted TCP connections to the guest via vsock.
//
// It runs as closer routine, so returning closes the daemon and stops the VM. Accept
// errors are therefore retried with a backoff like net/http's Server.Serve does: besides
// the temporary ones (e.g. EMFILE with many open connections), Linux reports errors of the
// pending connection itself (EPROTO, ENETDOWN, EHOSTUNREACH, …; see accept(2)). Only a
// closed listener ends the loop.
func (d *Daemon) acceptLoop(ln net.Listener, fwd Forward) error {
	dialer := vsock.Dialer{SocketPath: d.spec.VM.VsockSocket}
	var backoff time.Duration
	for {
		conn, err := ln.Accept()
		if err != nil {
			if d.IsClosing() {
				return nil
			}
			if errors.Is(err, net.ErrClosed) {
				return fmt.Errorf("accept on port %d: %w", fwd.HostPort, err)
			}

			if backoff == 0 {
				backoff = acceptBackoffMin
				// Logged once per burst of errors: the loop may retry many times per second.
				d.logger.Warn("accept failed, retrying", "hostPort", fwd.HostPort, "err", err,
					"temporary", vsock.IsTemporaryAcceptError(err))
			} else {
				backoff = min(2*backoff, acceptBackoffMax)
			}
			timer := time.NewTimer(backoff)
			select {
			case <-d.ClosingChan():
				timer.Stop()
				return nil
			case <-timer.C:
			}
			continue
		}
		backoff = 0

		d.forward(conn, dialer, fwd)
	}
}

// forward pipes conn to the guest port of fwd in a routine bound to a child closer,
// so closing the daemon closes open connections and waits for the routine.
func (d *Daemon) forward(conn net.Conn, dialer vsock.Dialer, fwd Forward) {
	cl := closer.OneWay(d.Closer)
	closer.Hook(cl, func(h closer.H) {
		h.OnClosing(func() {
			_ = conn.Close() // Unblocks the dial or pipe; may already be closed.
		})
	})

	closer.Routine(cl, func() error {
		ctx, cancel := closer.ContextWithCancel(cl)
		defer cancel()
		ctx, cancelDial := context.WithTimeout(ctx, vsockDialTimeout)
		defer cancelDial()

		guest, err := dialer.DialContext(ctx, seed.VsockPort(fwd.GuestPort))
		if err != nil {
			d.logger.Warn("forward to guest failed", "guestPort", fwd.GuestPort, "err", err)
			_ = conn.Close() // Reject the client.
			return nil       // A failed connection must not close the daemon.
		}
		closer.Hook(cl, func(h closer.H) {
			h.OnClosing(func() {
				_ = guest.Close() // Unblocks the pipe; may already be closed.
			})
		})
		vsock.Pipe(conn, guest)
		return nil
	})
}

// removeStale removes a leftover socket file from a previous run.
func removeStale(path string) error {
	if path == "" {
		return nil
	}
	err := os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale socket %s: %w", path, err)
	}
	return nil
}

// repoStatusTimeout bounds reading the guest repository status while the VM runs (the
// agent allows git 30s, a cold or large repository takes a while).
const repoStatusTimeout = 15 * time.Second

// shutdownRepoStatusTimeout bounds reading it before the guest is shut down: it counts
// against the stop budget of the unit (unitStopTimeout), and the status of the last minute
// is saved already.
const shutdownRepoStatusTimeout = 5 * time.Second

// repoStatusInterval is how often the running daemon saves the guest repository status, so
// a VM that powered off by itself (poweroff in the guest, e2fsck repair) has a recent one.
const repoStatusInterval = time.Minute

// saveRepoStatusLoop saves the guest repository status every repoStatusInterval until the
// daemon closes. The first save waits an interval: the guest boots meanwhile.
func (d *Daemon) saveRepoStatusLoop() error {
	ticker := time.NewTicker(repoStatusInterval)
	defer ticker.Stop()
	for {
		select {
		case <-d.ClosingChan():
			return nil
		case <-ticker.C:
			d.saveRepoStatus(repoStatusTimeout, false)
		}
	}
}

// saveRepoStatus writes the current status of the guest repository to RepoStatusFile: a
// stopped VM cannot change it, so it tells what a destroy would lose. atStop asks the
// agent for a status read after the request (not its cache, which could predate the
// host's last fetch) and marks it AtStop, which destroy requires. A guest without a
// repository removes the file; if the guest does not answer, the last saved status is
// kept. Failures are only logged; they must not delay the shutdown.
func (d *Daemon) saveRepoStatus(timeout time.Duration, atStop bool) {
	path := d.spec.RepoStatusFile
	if path == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	client := agentclient.New(d.spec.VM.VsockSocket)
	var status agentclient.RepoStatus
	var err error
	if atStop {
		status, err = client.FreshRepoStatus(ctx)
		status.AtStop = err == nil && status.Fresh
	} else {
		status, err = client.RepoStatus(ctx, 0)
	}

	d.repoStatusMx.Lock()
	defer d.repoStatusMx.Unlock()
	if d.repoStatusFinal {
		return // The save at the stop came first: a periodic read that ran beside it.
	}
	d.repoStatusFinal = atStop
	switch {
	case err != nil:
		d.logger.Warn("read guest repository status, keeping the last saved one", "err", err)
	case status.Available:
		if status.DirtyUnknown {
			// Keep the count saved before rather than overwrite it with an unknown 0.
			var previous agentclient.RepoStatus
			readErr := state.ReadJSON(path, &previous)
			if readErr == nil && previous.Validate() == nil && previous.Available {
				status.Dirty = previous.Dirty
			}
		}
		err = state.WriteJSON(path, status)
		if err != nil {
			d.logger.Warn("save guest repository status", "err", err)
		}
	default:
		err = os.Remove(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			d.logger.Warn("remove guest repository status", "err", err)
		}
	}
}
