package sshcfg

import (
	"bufio"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/state"
)

// remoteHostRe matches the SSH host of another computer kastl reaches VMs on: an alias of
// ~/.ssh/config. It becomes the domain of the VM aliases (<vm>.<host>), a file name and a
// word of ssh_config and of the ProxyCommand, so it cannot start with '-' and holds
// neither '@' nor whitespace, quotes, '%' or shell characters. ValidateRemoteHost also refuses dots:
// Host *.<host> would also catch other machines of a domain (nas.home.example.com for
// home.example.com) and the VMs of another remote (*.lan for desktop.lan).
var remoteHostRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// remoteKastlPathRe matches the absolute path of kastl on the other computer. It ends up in a
// ProxyCommand run by two shells (the local one and the remote login shell), so only
// characters neither of them interprets are allowed.
var remoteKastlPathRe = regexp.MustCompile(`^/[A-Za-z0-9_./+-]*$`)

// remoteFilePrefix starts the names of the files RemoteHost writes (kastl-remote@<host>.conf).
// No VM name contains "@", so the file can never be the config of a VM, and prune never
// takes it for the entry of a VM that is gone.
const remoteFilePrefix = "kastl-remote@"

// ValidateRemoteHost checks that host can be used as the SSH host of another computer.
func ValidateRemoteHost(host string) error {
	if !remoteHostRe.MatchString(host) {
		return fmt.Errorf("invalid SSH host %q: use an alias of ~/.ssh/config (letters, digits, '_', '-')", host)
	}
	if strings.Contains(host, ".") {
		return fmt.Errorf("SSH host %q contains a dot: <vm>.%s would also catch other hosts of that domain; "+
			"add an alias without dots to ~/.ssh/config (Host desktop / HostName %s) and use it", host, host, host)
	}
	return nil
}

// RemoteHost describes how this computer reaches the VMs of another computer: through an
// SSH login there and 'kastl __proxy' (see ProxyArg), which connects to the vsock of a VM.
type RemoteHost struct {
	// Host is the SSH host of the other computer (an alias of ~/.ssh/config).
	Host string
	// User is the login user of the VMs there, unless Users names another one.
	User string
	// Users maps VMs (by name) whose login user is not User to theirs.
	Users map[string]string
	// KastlPath is the absolute path of kastl there.
	KastlPath string
	// IdentityFile is the private key of this computer for the VMs.
	IdentityFile string
}

// ProxyArg is the hidden kastl command that connects stdin and stdout to the SSH server of a
// VM: kastl __proxy <vm>.<host> <host> <user>. The host tells where the VM name ends; the
// user is the one ssh logs in with, so a wrong one is explained instead of refused silently.
const ProxyArg = "__proxy"

// Config renders the ssh_config that reaches every VM of the other computer as
// <vm>.<host>: one block per VM in Users (ssh takes the first value of an option, so they
// come first), then the block for all. Host key checking is off: the outer SSH checks the
// other computer, and the way from there into the VM is a local Unix socket. Only who
// controls that computer could intercept, and they have the VM anyway.
func (r RemoteHost) Config() (string, error) {
	err := r.validate()
	if err != nil {
		return "", err
	}

	var sb strings.Builder
	sb.WriteString(GeneratedHeader)
	for _, name := range slices.Sorted(maps.Keys(r.Users)) {
		fmt.Fprintf(&sb, "\nHost %s.%s\n  User %s\n", name, r.Host, r.Users[name])
	}
	fmt.Fprintf(&sb, `
Host *.%s
  User %s
  ProxyCommand ssh -T -- %s %s %s %%n %s %%r
  IdentityFile %s
  IdentitiesOnly yes
  StrictHostKeyChecking no
  UserKnownHostsFile /dev/null
  ForwardAgent no
  ForwardX11 no
  ServerAliveInterval 30
  LogLevel ERROR
`, r.Host, r.User, r.Host, r.KastlPath, ProxyArg, r.Host, quotePath(r.IdentityFile))
	return sb.String(), nil
}

// validate checks that all fields can be embedded into ssh_config and the ProxyCommand.
func (r RemoteHost) validate() error {
	err := ValidateRemoteHost(r.Host)
	if err != nil {
		return err
	}
	err = config.ValidateUser(r.User)
	if err != nil {
		return fmt.Errorf("ssh config: %w", err)
	}
	for name, user := range r.Users {
		// Both end up in a Host line: no wildcards, whitespace or comments.
		err = config.ValidateName(name)
		if err != nil {
			return fmt.Errorf("ssh config: VM %w", err)
		}
		err = config.ValidateUser(user)
		if err != nil {
			return fmt.Errorf("ssh config: VM %s: %w", name, err)
		}
	}
	if !remoteKastlPathRe.MatchString(r.KastlPath) || strings.Contains(r.KastlPath, "/../") || strings.HasSuffix(r.KastlPath, "/..") {
		return fmt.Errorf("path of kastl on %s %q: must be absolute and contain only letters, digits and '/._+-'", r.Host, r.KastlPath)
	}
	if r.IdentityFile == "" || strings.ContainsFunc(r.IdentityFile, isUnsafePathRune) {
		return fmt.Errorf("ssh config: invalid identity file path %q", r.IdentityFile)
	}
	return nil
}

// ConfigPath returns ~/.ssh/config.d/kastl-remote@<host>.conf, which the Include of kastl
// (config.d/kastl-*.conf) covers.
func (r RemoteHost) ConfigPath() (string, error) {
	err := ValidateRemoteHost(r.Host)
	if err != nil {
		return "", err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".ssh", "config.d", remoteFilePrefix+r.Host+".conf"), nil
}

// WriteConfig writes the block to ConfigPath and returns the path. A file there that kastl
// did not write is left alone (error).
func (r RemoteHost) WriteConfig() (string, error) {
	cfg, err := r.Config()
	if err != nil {
		return "", err
	}
	path, err := r.ConfigPath()
	if err != nil {
		return "", err
	}

	err = os.MkdirAll(filepath.Dir(path), 0o700)
	if err != nil {
		return "", fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	generated, err := IsGenerated(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err == nil && !generated {
		return "", fmt.Errorf("%s exists but was not written by kastl (it does not start with %q); rename it",
			path, strings.TrimSpace(GeneratedHeader))
	}

	err = state.WriteFileAtomic(path, []byte(cfg), 0o600) // An interrupted write never leaves half a config.
	if err != nil {
		return "", fmt.Errorf("write %s: %w", path, err)
	}
	return path, nil
}

// ReadUser returns the login user of the VM config at path, written by Host.WriteFiles.
// The error wraps os.ErrNotExist if there is no such file (the VM never started).
func ReadUser(path string) (string, error) {
	generated, err := IsGenerated(path)
	if err != nil {
		return "", err
	}
	if !generated {
		return "", fmt.Errorf("%s was not written by kastl", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", path, err)
	}
	defer func() {
		_ = f.Close() // Read-only file.
	}()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 2 && fields[0] == "User" {
			return fields[1], nil
		}
	}
	err = scanner.Err()
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	return "", fmt.Errorf("%s names no user", path)
}
