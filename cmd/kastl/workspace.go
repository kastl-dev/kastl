package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/desertbit/grumble"
	"golang.org/x/sys/unix"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/daemon"
	"github.com/kastl-dev/kastl/internal/gitsync"
	"github.com/kastl-dev/kastl/internal/inventory"
	"github.com/kastl-dev/kastl/internal/sshcfg"
	"github.com/kastl-dev/kastl/internal/state"
	"github.com/kastl-dev/kastl/internal/termsafe"
)

const (
	// flagVM is the global flag selecting a VM by ID instead of the current directory.
	flagVM = "vm"
	// flagVMShort is the short form of flagVM.
	flagVMShort = "v"

	// sshRetryTimeout bounds retries while sshd in a freshly booted guest comes up.
	sshRetryTimeout = 20 * time.Second
	// sshConnectionFailed is the ssh exit code for connection errors.
	sshConnectionFailed = 255
)

// workspace bundles the loaded configuration and derived paths of the current project.
type workspace struct {
	Dir string
	// Cfg is the effective config: the repository config (untrusted, synced back from the
	// VM) with the local override of the VM applied, if any and valid.
	Cfg *config.Config
	// RepoCfg is the repository config alone, the base applyOverride applies the override to.
	RepoCfg *config.Config
	// Override is the applied local override, nil if none.
	Override *config.Override
	// OverridePath is where the local override of the VM is (or would be) stored.
	OverridePath string
	// OverrideErr is set if the local override is invalid. Cfg is then the repository
	// config; commands that depend on the overridable settings refuse to run.
	OverrideErr error
	// ID identifies the VM of this workspace: the config name, or name-2, name-3, … if
	// another project (e.g. a second clone) already uses the name.
	ID    string
	Roots state.Roots
	Paths state.Paths
}

// loadWorkspace loads the workspace of the VM with the ID vmID (flag --vm), or of the
// project containing the current directory if vmID is empty.
func loadWorkspace(vmID string) (*workspace, error) {
	roots, err := state.NewRoots()
	if err != nil {
		return nil, err
	}

	dir, err := workspaceDir(roots, vmID)
	if err != nil {
		return nil, err
	}
	return loadWorkspaceDir(roots, dir, vmID)
}

// loadWorkspaceDir loads the workspace of the project folder dir. If vmID is not empty,
// the project must resolve to this VM. Unlike loadWorkspace with an ID, it does not need
// the workspace binding, e.g. right after 'kastl destroy' deleted it.
func loadWorkspaceDir(roots state.Roots, dir, vmID string) (*workspace, error) {
	// Reached through a symlink, the project must still be the same folder: the guest
	// repository is named after it (gitsync.RepoName), and the binding and the override
	// owner are canonical.
	dir = state.CanonicalWorkspace(dir)
	cfg, err := config.Load(dir)
	if err != nil {
		return nil, err
	}

	id, err := roots.ResolveID(cfg.Name, dir)
	if errors.Is(err, state.ErrSeveralVMs) && vmID != "" {
		// --vm picks one of them, so the surplus VMs can be stopped and destroyed.
		bound, boundErr := roots.BoundIDs(dir)
		if boundErr == nil && slices.Contains(bound, vmID) {
			id, err = vmID, nil
		}
	}
	if err != nil {
		return nil, err
	}
	if vmID != "" && id != vmID {
		// Cannot happen while the binding exists; guards against a concurrent change.
		return nil, fmt.Errorf("project %s now uses VM %q, not %q", dir, id, vmID)
	}

	paths := roots.Paths(id)
	err = paths.CheckWorkspace(dir)
	if err != nil {
		return nil, err
	}

	ws := &workspace{Dir: dir, RepoCfg: cfg, ID: id, Roots: roots, Paths: paths}
	ws.applyOverride()
	return ws, nil
}

// workspaceDir returns the project folder of the VM vmID from its workspace binding, or the
// project containing the current directory if vmID is empty.
func workspaceDir(roots state.Roots, vmID string) (string, error) {
	if vmID == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("get working directory: %w", err)
		}
		dir, err := config.FindWorkspace(cwd)
		if err != nil {
			return "", fmt.Errorf("%w (run it in a project, or pass --%s <id>, see 'kastl list')", err, flagVM)
		}
		return dir, nil
	}

	// The ID becomes a path below the data directory: no separators or "..".
	err := config.ValidateName(vmID)
	if err != nil {
		return "", fmt.Errorf("--%s: %w", flagVM, err)
	}
	dir, err := roots.Paths(vmID).Workspace()
	if err != nil {
		return "", err
	}
	if dir == "" {
		return "", fmt.Errorf("VM %q not found or not bound to a project (see 'kastl list')", vmID)
	}
	_, err = os.Stat(filepath.Join(dir, config.File))
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("project folder %s of VM %q is gone or has no %s ('kastl destroy --vm %s' removes the VM)",
			dir, vmID, config.File, vmID)
	}
	if err != nil {
		return "", fmt.Errorf("check project of VM %q: %w", vmID, err)
	}
	return dir, nil
}

// vmFlag returns the VM ID given with --vm, "" for the project in the current directory.
func vmFlag(c *grumble.Context) string {
	return c.Flags.String(flagVM)
}

// applyOverride applies the local override of the VM to RepoCfg and sets Cfg to the result.
// It always starts from the repository config, so it can run again after the override
// changed ('kastl config edit'). An invalid override is kept in OverrideErr instead of
// failing, so commands like stop, destroy or 'config edit' work; Cfg is then the repository
// config. The override must belong to this project (config.LoadBoundOverride); one written
// by hand is recorded as this project's while the VM is bound to it.
func (w *workspace) applyOverride() {
	// A copy: commands change Cfg (e.g. the GPU picked for a start), never RepoCfg.
	repoCfg := *w.RepoCfg
	w.Cfg, w.Override = &repoCfg, nil

	binding, err := w.Paths.Workspace()
	// The recorded folder may have become a symlink since.
	bound := err == nil && binding != "" && state.CanonicalWorkspace(binding) == w.Dir
	override, path, err := config.LoadBoundOverride(w.ID, w.Dir, bound)
	w.OverridePath = path
	if err == nil && override != nil && bound {
		err = w.recordOverrideOwner()
	}
	if err == nil && override != nil {
		var effective *config.Config
		effective, err = override.Apply(w.RepoCfg)
		if err != nil {
			err = fmt.Errorf("local override %s: %w", path, err)
		} else {
			w.Cfg, w.Override = effective, override
		}
	}
	w.OverrideErr = err
}

// recordOverrideOwner records this project as the owner of the local override unless an
// owner is recorded already.
func (w *workspace) recordOverrideOwner() error {
	owner, err := config.OverrideOwner(w.ID)
	if err != nil || owner != "" {
		return err
	}
	return config.BindOverride(w.ID, w.Dir)
}

// requireValidOverride returns an error if the local override is invalid.
func (w *workspace) requireValidOverride() error {
	if w.OverrideErr == nil {
		return nil
	}
	return fmt.Errorf("%w (fix it with 'kastl config edit')", w.OverrideErr)
}

// overrideSummary describes the applied override, e.g. "cpus 8, memory 16G", or "".
func (w *workspace) overrideSummary() string {
	if w.Override == nil {
		return ""
	}
	return strings.Join(w.Override.Summary(), ", ")
}

// sshPort returns the SSH port of the VM: the one its daemon listens on while it runs,
// otherwise ssh.port from the config, or the port
// allocated (once) for this VM.
func (w *workspace) sshPort() (int, error) {
	running, err := w.runningPID()
	if err != nil {
		return 0, err
	}
	// A running VM listens where its daemon was started, also if ssh.port changed since
	// (merged config, edited override): status and ssh-config must show the real port.
	if running != 0 {
		port, ok := w.runningSSHPort()
		if ok {
			if w.Cfg.SSH.Port == 0 {
				stored, err := w.Paths.StoredSSHPort()
				if err != nil {
					return 0, err
				}
				if stored == 0 {
					// Started before ports were stored: adopt it instead of allocating a new
					// one (its own listener makes it look busy).
					err = state.WriteFileAtomic(w.Paths.SSHPortFile(), []byte(strconv.Itoa(port)+"\n"), 0o600)
					if err != nil {
						return 0, err
					}
				}
			}
			return port, nil
		}
	}

	if w.Cfg.SSH.Port != 0 {
		return w.Cfg.SSH.Port, nil
	}
	stored, err := w.Paths.StoredSSHPort()
	if err != nil {
		return 0, err
	}
	if stored != 0 {
		if running != 0 || !slices.Contains(w.Cfg.Network.ForwardPorts, stored) {
			return stored, nil
		}
		// The VM forwards this port itself now (forwardPorts changed after the
		// allocation): both listeners would collide, so allocate another one
		// (AllocatePort replaces a stored port that is excluded).
		return w.allocateSSHPort()
	}
	return w.allocateSSHPort()
}

// runningSSHPort returns the host SSH port in the daemon spec of the running VM.
func (w *workspace) runningSSHPort() (int, bool) {
	var spec daemon.Spec
	err := state.ReadJSON(w.Paths.DaemonSpec(), &spec)
	if err != nil {
		return 0, false
	}
	for _, fwd := range spec.Forwards {
		if fwd.GuestPort == sshGuestPort {
			return fwd.HostPort, true
		}
	}
	return 0, false
}

// allocateSSHPort allocates and stores a new SSH port for the VM. The port is never one
// of the VM's own forwardPorts, which listen on 127.0.0.1 of the host as well; a stored
// port that collides with them is replaced.
func (w *workspace) allocateSSHPort() (int, error) {
	return w.allocateSSHPortExcept(nil)
}

// allocateSSHPortExcept is allocateSSHPort that also avoids (and replaces a stored port in)
// the ports in exclude.
func (w *workspace) allocateSSHPortExcept(exclude []int) (int, error) {
	first, end := config.SSHPortRange()
	return w.Roots.AllocatePort(w.ID, config.DerivePort(w.ID), first, end,
		append(slices.Clone(w.Cfg.Network.ForwardPorts), exclude...))
}

// replaceBusySSHPort allocates a new SSH port for a stopped VM whose automatically
// allocated port (stored in <data>/ssh_port) another program uses meanwhile, and stores
// it. A configured ssh.port is left alone: checkPortsFree explains where it is set.
func (w *workspace) replaceBusySSHPort() error {
	if w.Cfg.SSH.Port != 0 {
		return nil
	}
	stored, err := w.Paths.StoredSSHPort()
	if err != nil {
		return err
	}
	if stored == 0 || state.PortFree(stored) {
		return nil
	}
	port, err := w.allocateSSHPortExcept([]int{stored})
	if err != nil {
		return fmt.Errorf("SSH port %d is in use: %w", stored, err)
	}
	fmt.Printf("SSH port %d is in use by another program; the VM uses port %d from now on.\n", stored, port)
	return nil
}

// sshPortHint explains for error messages how to change the configured ssh.port, "" if
// the port is allocated automatically.
func (w *workspace) sshPortHint() string {
	switch {
	case w.Cfg.SSH.Port == 0:
		return ""
	case w.Override != nil && w.Override.SSH.Port != 0:
		return fmt.Sprintf("ssh.port is set in the local override %s: change it with 'kastl config edit', "+
			"or remove it there to allocate one automatically", w.OverridePath)
	default:
		return fmt.Sprintf("ssh.port is set in %s: set another one in the local override ('kastl config edit'), "+
			"which takes precedence, or remove it from %s to allocate one automatically", config.File, config.File)
	}
}

// sshGuestPort is the sshd port inside the guest.
const sshGuestPort = 22

// signalContext returns a context cancelled on SIGINT or SIGTERM.
func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// runningPID returns the daemon PID or 0.
func (w *workspace) runningPID() (int, error) {
	return daemon.RunningPID(w.Paths.PIDFile())
}

// requireNoStrayVMM returns an error if a cloud-hypervisor of this VM outlived its daemon.
// It still uses the disks: replacing, deleting or booting them again would corrupt them or
// leave an invisible VM running on deleted files.
func (w *workspace) requireNoStrayVMM() error {
	stray := inventory.StrayVMM(w.Paths)
	if stray != 0 {
		return fmt.Errorf("cloud-hypervisor (pid %d) of this VM still runs without its daemon; stop it with 'kill %d' first", stray, stray)
	}
	return nil
}

// requireRunning returns an error if the VM is not running.
func (w *workspace) requireRunning() error {
	pid, err := w.runningPID()
	if err != nil {
		return err
	}
	if pid == 0 {
		return errors.New("kastl VM is not running, run 'kastl start' first")
	}
	return nil
}

// imageInfo reads the metadata of the built image.
func (w *workspace) imageInfo() (state.ImageInfo, error) {
	var info state.ImageInfo
	err := state.ReadJSON(w.Paths.ImageInfo(), &info)
	if err != nil {
		return info, fmt.Errorf("image metadata missing, run 'kastl build': %w", err)
	}
	return info, nil
}

// guestInfo reads the facts recorded about the guest by 'kastl start'.
func (w *workspace) guestInfo() (state.GuestInfo, error) {
	var info state.GuestInfo
	err := state.ReadJSON(w.Paths.GuestInfo(), &info)
	if err != nil {
		return info, fmt.Errorf("guest info missing, run 'kastl start': %w", err)
	}
	return info, nil
}

// loginUser returns the guest login user: ssh.user from the config, else the image USER, else root.
func (w *workspace) loginUser() (string, error) {
	user := w.Cfg.SSH.User
	if user == "" {
		info, err := w.imageInfo()
		if err != nil {
			return "", err
		}
		user, _, _ = strings.Cut(info.User, ":")
	}
	if user == "" {
		return "root", nil
	}

	_, err := strconv.Atoi(user)
	if err == nil {
		return "", fmt.Errorf("image USER %q is numeric; set ssh.user in %s to the user name", user, config.File)
	}
	// The image USER is as untrusted as the config: it ends up in the ssh_config.
	err = config.ValidateUser(user)
	if err != nil {
		return "", fmt.Errorf("guest login user: %w; set ssh.user in %s", err, config.File)
	}
	return user, nil
}

// claim binds the VM to the workspace under the allocation lock. It fails if another
// workspace claimed the resolved ID in the meantime.
func (w *workspace) claim() error {
	id, err := w.Roots.ClaimID(w.Cfg.Name, w.Dir)
	if err != nil {
		return err
	}
	if id != w.ID {
		return fmt.Errorf("VM ID changed from %q to %q while starting (another workspace claimed it?), try again", w.ID, id)
	}
	return nil
}

// sshHost returns the SSH connection description of the VM.
func (w *workspace) sshHost() (sshcfg.Host, error) {
	user, err := w.loginUser()
	if err != nil {
		return sshcfg.Host{}, err
	}
	port, err := w.sshPort()
	if err != nil {
		return sshcfg.Host{}, err
	}

	return sshcfg.Host{
		Alias:        sshcfg.Alias(w.ID),
		Port:         port,
		User:         user,
		IdentityFile: w.Paths.ClientKey(),
		KnownHosts:   w.Paths.KnownHosts(),
		ConfigPath:   w.Paths.SSHConfig(),
	}, nil
}

// hostRepo returns the host repository handle for syncing with the VM.
func (w *workspace) hostRepo(host sshcfg.Host) gitsync.Repo {
	return gitsync.Repo{
		Dir:       w.Dir,
		RemoteURL: host.Alias + ":" + gitsync.GuestRelPath(gitsync.RepoName(w.Dir)),
		Env:       []string{"GIT_SSH_COMMAND=" + host.GitSSHCommand()},
		Output:    os.Stderr,
	}
}

// sshGuest runs scripts in the guest over SSH. It implements gitsync.Guest.
type sshGuest struct {
	host sshcfg.Host
}

// Run executes script with sh in the guest user's home directory and returns stdout.
// Connection failures are retried for a short time, as sshd may still be starting.
//
// ssh reports connection failures with exit code 255, which cannot be told apart from a
// script exiting with 255 or a connection lost while the script runs. A retry may
// therefore run a script again, so every script passed to Run must be idempotent. All
// of kastl's scripts are: existence and status checks, emptyRepoScript (deletes what is
// left), gitsync's prepareGuestRepoScript (init only if missing, config set, clean only
// without commits) and SetGuestIdentity (config set). None of them exits with 255 on
// purpose. Keep it that way, or probe the connection separately before such a script.
func (g sshGuest) Run(ctx context.Context, script string) (string, error) {
	deadline := time.Now().Add(sshRetryTimeout)
	for {
		var stdout bytes.Buffer
		cmd := g.host.Command(ctx, false, "sh -c "+config.ShellQuote(script))
		stderr := termsafe.NewWriter(os.Stderr) // Output of the VM.
		cmd.Stdout = &stdout
		cmd.Stderr = stderr

		err := cmd.Run()
		// Flushing stderr only fails if the terminal is gone; the result of the
		// script matters more.
		_ = stderr.Close()
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == sshConnectionFailed && time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(500 * time.Millisecond):
			}
			continue
		}
		if err != nil {
			return stdout.String(), fmt.Errorf("ssh: %w", err)
		}
		return stdout.String(), nil
	}
}

// stdinIsTerminal reports whether stdin is a terminal.
func stdinIsTerminal() bool {
	return isTerminal(os.Stdin)
}

// isTerminal reports whether file is a terminal. Being a character device is not enough:
// /dev/null is one too, and nobody answers a question asked there.
func isTerminal(file *os.File) bool {
	_, err := unix.IoctlGetTermios(int(file.Fd()), unix.TCGETS)
	return err == nil
}

// runSanitized runs cmd with its stdout and stderr passed through termsafe to stdout and
// stderr. For commands whose output comes from the VM or from untrusted build steps.
func runSanitized(cmd *exec.Cmd, stdout, stderr io.Writer) error {
	sanitizedOut := termsafe.NewWriter(stdout)
	sanitizedErr := termsafe.NewWriter(stderr)
	cmd.Stdout = sanitizedOut
	cmd.Stderr = sanitizedErr
	err := cmd.Run()
	return errors.Join(err, sanitizedOut.Close(), sanitizedErr.Close())
}

// runInteractive runs cmd attached to the terminal and maps the remote exit code.
//
// The output is deliberately not passed through termsafe: 'kastl shell' and 'kastl exec'
// with a terminal are interactive sessions (full-screen programs, colors), and 'kastl exec'
// without a terminal runs the user's explicit command whose output may be binary or
// piped into another program. The user asked for the raw VM output in all these cases.
func runInteractive(cmd *exec.Cmd) error {
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	return remoteExitError(cmd.Path, cmd.Run())
}

// remoteExitError maps the result of an ssh command: a non-zero exit status becomes an
// exitCodeError, so kastl exits with the status of the remote command (ssh itself fails
// with 255, which is passed on as well).
func remoteExitError(path string, err error) error {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() > 0 {
		return exitCodeError{code: exitErr.ExitCode()}
	}
	if err != nil {
		return fmt.Errorf("run %s: %w", path, err)
	}
	return nil
}

// requireClaimed returns an error unless the VM is still bound to this workspace. Called
// with the VM lock held: a destroy that held the lock before removed the binding and the
// whole data directory, and the VM must not be created again unbound.
func (w *workspace) requireClaimed() error {
	bound, err := w.Paths.Workspace()
	if err != nil {
		return err
	}
	if bound == "" || state.CanonicalWorkspace(bound) != w.Dir {
		return fmt.Errorf("VM %q was destroyed or claimed by another project meanwhile; run the command again", w.ID)
	}
	return nil
}

// loginUserID returns the IDs of the guest login user from the image's /etc/passwd.
func (w *workspace) loginUserID() (state.UserID, error) {
	user, err := w.loginUser()
	if err != nil {
		return state.UserID{}, err
	}
	info, err := w.imageInfo()
	if err != nil {
		return state.UserID{}, err
	}
	id, ok := info.Users[user]
	if !ok {
		return state.UserID{}, fmt.Errorf("user %q not found in the image /etc/passwd (rebuild with 'kastl restart --rebuild')", user)
	}
	return id, nil
}
