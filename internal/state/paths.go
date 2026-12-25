// Package state manages the host-side files of a kastl VM: disks, keys, seed data and runtime sockets.
package state

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/kastl-dev/kastl/internal/seed"
)

// Paths holds all host paths belonging to a single VM.
type Paths struct {
	// Data is the persistent directory: disks, keys and known_hosts.
	Data string
	// Runtime is the volatile directory: sockets, PID file and logs.
	Runtime string
}

// Roots holds the base directories containing all VMs.
type Roots struct {
	// Data contains one persistent directory per VM.
	Data string
	// Runtime contains one volatile directory per VM.
	Runtime string
}

// NewRoots resolves the base directories following the XDG base directory specification.
func NewRoots() (Roots, error) {
	dataHome := os.Getenv("XDG_DATA_HOME")
	if dataHome == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return Roots{}, fmt.Errorf("resolve home directory: %w", err)
		}
		dataHome = filepath.Join(home, ".local", "share")
	}

	runtimeHome := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeHome == "" {
		// The shared temp directory is writable by all users: another user could create
		// this directory first and swap sockets or plant PID files. Only accept our own.
		runtimeHome = filepath.Join(os.TempDir(), fmt.Sprintf("kastl-%d", os.Getuid()))
		err := ensurePrivateDir(runtimeHome, os.Getuid())
		if err != nil {
			return Roots{}, err
		}
	}

	return Roots{
		Data:    filepath.Join(dataHome, "kastl", "vms"),
		Runtime: filepath.Join(runtimeHome, "kastl"),
	}, nil
}

// ensurePrivateDir creates dir with mode 0700 if missing and verifies that it is a real
// directory (no symlink) owned by uid and inaccessible to other users.
func ensurePrivateDir(dir string, uid int) error {
	err := os.Mkdir(dir, 0o700)
	if err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("create runtime directory %s: %w", dir, err)
	}

	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("stat runtime directory %s: %w", dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("runtime directory %s is not a directory (symlink?); remove it or set XDG_RUNTIME_DIR", dir)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("runtime directory %s: unsupported file info", dir)
	}
	if int(stat.Uid) != uid {
		return fmt.Errorf("runtime directory %s is owned by uid %d, not %d; remove it or set XDG_RUNTIME_DIR", dir, stat.Uid, uid)
	}
	if info.Mode().Perm() != 0o700 {
		return fmt.Errorf("runtime directory %s has mode %o, want 700; fix it or set XDG_RUNTIME_DIR", dir, info.Mode().Perm())
	}
	return nil
}

// Paths returns the paths of the VM with the given name.
func (r Roots) Paths(name string) Paths {
	return Paths{
		Data:    filepath.Join(r.Data, name),
		Runtime: filepath.Join(r.Runtime, name),
	}
}

// Names returns the names of all VMs with a data or runtime directory, sorted.
func (r Roots) Names() ([]string, error) {
	seen := make(map[string]bool)
	for _, dir := range []string{r.Data, r.Runtime} {
		entries, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", dir, err)
		}
		for _, e := range entries {
			if e.IsDir() {
				seen[e.Name()] = true
			}
		}
	}

	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// NewPaths resolves the data and runtime directories for the VM with the given name.
func NewPaths(name string) (Paths, error) {
	roots, err := NewRoots()
	if err != nil {
		return Paths{}, err
	}
	return roots.Paths(name), nil
}

// Ensure creates the data and runtime directories with private permissions.
func (p Paths) Ensure() error {
	for _, dir := range []string{p.Data, p.Runtime} {
		err := os.MkdirAll(dir, 0o700)
		if err != nil {
			return fmt.Errorf("create directory %s: %w", dir, err)
		}
	}
	return nil
}

// RootDisk returns the path of the root filesystem image.
func (p Paths) RootDisk() string { return filepath.Join(p.Data, "root.img") }

// DataDisk returns the path of the persistent data disk mounted at /home.
func (p Paths) DataDisk() string { return filepath.Join(p.Data, "data.img") }

// SeedDisk returns the path of the read-only seed disk.
func (p Paths) SeedDisk() string { return filepath.Join(p.Data, "seed.img") }

// ImageInfo returns the path of the JSON file describing the built image.
func (p Paths) ImageInfo() string { return filepath.Join(p.Data, "image.json") }

// ClientKey returns the path of the host's private SSH key for this VM.
func (p Paths) ClientKey() string { return filepath.Join(p.Data, "id_ed25519") }

// HostKey returns the path of the guest's private SSH host key.
func (p Paths) HostKey() string { return filepath.Join(p.Data, "ssh_host_ed25519_key") }

// KnownHosts returns the path of the known_hosts file pinning the guest host key.
func (p Paths) KnownHosts() string { return filepath.Join(p.Data, "known_hosts") }

// SSHConfig returns the path of the generated SSH client config.
func (p Paths) SSHConfig() string { return filepath.Join(p.Data, "ssh_config") }

// GuestInfo returns the path of the JSON file with guest facts discovered at runtime.
func (p Paths) GuestInfo() string { return filepath.Join(p.Data, "guest.json") }

// RepoStatusFile returns the path of the guest repository status the daemon saves when the
// VM stops (see daemon.Spec.RepoStatusFile).
func (p Paths) RepoStatusFile() string { return filepath.Join(p.Data, "repo-status.json") }

// PIDFile returns the path of the daemon PID file.
func (p Paths) PIDFile() string { return filepath.Join(p.Runtime, "daemon.pid") }

// DaemonLog returns the path of the daemon log file.
func (p Paths) DaemonLog() string { return filepath.Join(p.Runtime, "daemon.log") }

// ConsoleLog returns the path of the guest serial console log.
func (p Paths) ConsoleLog() string { return filepath.Join(p.Runtime, "console.log") }

// PreviousDaemonLog returns the path the daemon log of the previous boot is kept at.
func (p Paths) PreviousDaemonLog() string { return p.DaemonLog() + ".prev" }

// PreviousConsoleLog returns the path the console log of the previous boot is kept at.
func (p Paths) PreviousConsoleLog() string { return p.ConsoleLog() + ".prev" }

// ConsoleSocket returns the path of the socket cloud-hypervisor serves the serial console
// on; the daemon reads it into ConsoleLog.
func (p Paths) ConsoleSocket() string { return filepath.Join(p.Runtime, "console.sock") }

// APISocket returns the path of the cloud-hypervisor API socket.
func (p Paths) APISocket() string { return filepath.Join(p.Runtime, "ch.sock") }

// VsockSocket returns the path of the cloud-hypervisor hybrid vsock socket.
func (p Paths) VsockSocket() string { return filepath.Join(p.Runtime, "vsock.sock") }

// PasstSocket returns the path of the passt vhost-user socket.
func (p Paths) PasstSocket() string { return filepath.Join(p.Runtime, "passt.sock") }

// NetfilterSocket returns the path of the control socket of the passt sandbox, through which
// the daemon updates the blocked host routes.
func (p Paths) NetfilterSocket() string { return filepath.Join(p.Runtime, "netfilter.sock") }

// EgressConnectSocket and EgressDNSSocket return the Unix sockets on which the egress proxy
// receives the guest's connections and DNS queries over hybrid vsock
// (<vsock socket>_<port>, see seed.EgressConnectPort).
func (p Paths) EgressConnectSocket() string {
	return p.VsockSocket() + "_" + strconv.Itoa(seed.EgressConnectPort)
}

// EgressDNSSocket see EgressConnectSocket.
func (p Paths) EgressDNSSocket() string {
	return p.VsockSocket() + "_" + strconv.Itoa(seed.EgressDNSPort)
}

// EgressControlSocket returns the socket through which the daemon hands secrets to the egress
// proxy. Not a vsock port: the guest must not reach it.
func (p Paths) EgressControlSocket() string { return filepath.Join(p.Runtime, "egress-control.sock") }

// EgressStatusFile returns the status file of the egress proxy (blocked hosts, credentials).
func (p Paths) EgressStatusFile() string { return filepath.Join(p.Runtime, "egress-status.json") }

// EgressCACert and EgressCAKey return the files of the VM's CA of the egress proxy (with
// credentials; the guest trusts the certificate, the key stays on the host).
func (p Paths) EgressCACert() string { return filepath.Join(p.Data, "egress-ca.pem") }

// EgressCAKey see EgressCACert.
func (p Paths) EgressCAKey() string { return filepath.Join(p.Data, "egress-ca.key") }

// PastaPIDFile returns the path where pasta writes its PID once it configured the network
// namespace of the passt sandbox.
func (p Paths) PastaPIDFile() string { return filepath.Join(p.Runtime, "pasta.pid") }

// WorkspaceFile returns the path of the file binding the VM to its workspace directory.
func (p Paths) WorkspaceFile() string { return filepath.Join(p.Data, "workspace") }

// VirtiofsSocket returns the socket path of the i-th virtiofsd.
func (p Paths) VirtiofsSocket(i int) string {
	return filepath.Join(p.Runtime, fmt.Sprintf("virtiofs%d.sock", i))
}

// DaemonControlSocket returns the socket on which the daemon takes host commands while the
// VM runs ('kastl mount'). Never of the form vsock.sock_<port>: cloud-hypervisor connects
// guest-initiated vsock connections to such paths, with the port chosen by the guest.
func (p Paths) DaemonControlSocket() string { return filepath.Join(p.Runtime, "control.sock") }

// RuntimeMountsFile returns the file in which the running daemon lists the shares added
// while the VM runs ('kastl mount'), for kastl status and kastl ui.
func (p Paths) RuntimeMountsFile() string { return filepath.Join(p.Runtime, "mounts.json") }

// RuntimeMountSocket returns the socket path of the virtiofsd of the n-th share added while
// the VM runs.
func (p Paths) RuntimeMountSocket(n int) string {
	return filepath.Join(p.Runtime, fmt.Sprintf("runtime%d.sock", n))
}

// DaemonSpec returns the path of the daemon spec written by 'kastl start' (actual VM settings).
func (p Paths) DaemonSpec() string { return filepath.Join(p.Runtime, "daemon.json") }

// DaemonWarnings returns the file the running daemon records its warnings in (daemon.ReadWarnings).
func (p Paths) DaemonWarnings() string { return filepath.Join(p.Runtime, "warnings.json") }

// VMMPIDFile returns the path of the cloud-hypervisor PID file.
func (p Paths) VMMPIDFile() string { return filepath.Join(p.Runtime, "vmm.pid") }

// SetupDoneFile returns the path of the file recording the daemon PID whose boot 'kastl start'
// completed (SSH, repository copy, run.onStart). A start interrupted after the boot leaves
// it stale, so the next 'kastl start' finishes the setup of the running VM.
func (p Paths) SetupDoneFile() string { return filepath.Join(p.Runtime, "setup.done") }

// SetupDone reports whether 'kastl start' completed the boot of the daemon pid. A missing
// or unreadable record means it did not.
func (p Paths) SetupDone(pid int) bool {
	data, err := os.ReadFile(p.SetupDoneFile())
	if err != nil {
		return false
	}
	recorded, err := strconv.Atoi(strings.TrimSpace(string(data)))
	return err == nil && recorded == pid
}

// RecordSetupDone records that 'kastl start' completed the boot of the daemon pid.
func (p Paths) RecordSetupDone(pid int) error {
	err := WriteFileAtomic(p.SetupDoneFile(), []byte(strconv.Itoa(pid)+"\n"), 0o600)
	if err != nil {
		return fmt.Errorf("record finished start: %w", err)
	}
	return nil
}

// CredentialsDir returns the directory of the logins of login credentials (Claude, Codex;
// egress.NewTokenStore), shared by all VMs: $XDG_DATA_HOME/kastl/credentials.
func (r Roots) CredentialsDir() string {
	return filepath.Join(filepath.Dir(r.Data), "credentials")
}
