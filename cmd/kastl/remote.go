package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/desertbit/grumble"
	"golang.org/x/crypto/ssh"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/daemon"
	"github.com/kastl-dev/kastl/internal/seed"
	"github.com/kastl-dev/kastl/internal/sshcfg"
	"github.com/kastl-dev/kastl/internal/state"
	"github.com/kastl-dev/kastl/internal/termsafe"
	"github.com/kastl-dev/kastl/internal/vsock"
)

// Access from another computer (a laptop) to the VMs of this one (the desktop): the laptop
// logs in to the desktop with SSH, runs 'kastl __proxy <vm>.<desktop> <desktop> <user>' there as ProxyCommand,
// and speaks SSH end to end with the sshd of the VM through its vsock socket. The SSH
// login on the desktop is the trust boundary: who may log in there reaches every VM anyway.

// authorizeArg is the hidden kastl command that adds the public key of another computer
// (read from stdin) to remoteAuthorizedKeysFile and reports back as JSON (authorizeReply).
const authorizeArg = "__remote-authorize"

// remoteAuthorizedKeysFile holds the keys of other computers, below $XDG_CONFIG_HOME/kastl,
// which no mount can expose to a VM (kastlDirs). kastl start adds them to every VM.
const remoteAuthorizedKeysFile = "authorized_keys"

// maxPublicKeySize bounds the public key read from stdin and each line of
// remoteAuthorizedKeysFile (RSA 16384 is about 2.8 KiB).
const maxPublicKeySize = 16 << 10

// defaultRemoteUser is the VM login user 'kastl remote add' assumes for all VMs if the other
// computer knows none (no VM started there yet), and prefers on a tie.
const defaultRemoteUser = "dev"

// authorizeScript runs the authorization on the other computer in the login shell, so a
// kastl in ~/.local/bin is found (see remoteUIScript).
const authorizeScript = `"$SHELL" -lc 'exec kastl ` + authorizeArg + `'`

// keyCommentRe matches the comments kept in remoteAuthorizedKeysFile; others are dropped.
var keyCommentRe = regexp.MustCompile(`^[A-Za-z0-9@._-]{1,64}$`)

// authorizeReply is the answer of authorizeArg.
type authorizeReply struct {
	// Kastl is the absolute path of kastl on the desktop: SSH commands run without a login
	// shell, whose PATH often lacks ~/.local/bin.
	Kastl string `json:"kastl"`
	// Added is false if the key was already authorized.
	Added bool `json:"added"`
	// Restart lists the running VMs, which get a newly added key only with their next start.
	Restart []string `json:"restart"`
	// Users maps the VMs to their login user, for those started at least once.
	Users map[string]string `json:"users"`
}

// registerRemote adds the remote command.
func registerRemote(app *grumble.App) {
	remote := &grumble.Command{
		Name:      "remote",
		Help:      "reach the VMs of another computer from this one (see 'remote add')",
		HelpGroup: groupSetup,
	}
	remote.AddCommand(&grumble.Command{
		Name: "add",
		Help: "make the VMs of another computer reachable here as <vm>.<host> (ssh, Zed)",
		LongHelp: "Creates a key of this computer, authorizes it on <host> (a host of ~/.ssh/config, " +
			"reached with ssh) for all VMs there and writes ~/.ssh/config.d/kastl-remote@<host>.conf. " +
			"The login user of each VM is taken from there. Running VMs there accept the key after " +
			"their next start. Run it again to update the users of new VMs.",
		Args: func(a *grumble.Args) {
			a.String("host", "SSH host of the other computer")
		},
		Run: func(c *grumble.Context) error {
			ctx, cancel := signalContext()
			defer cancel()
			return addRemote(ctx, c.Args.String("host"))
		},
	})
	app.AddCommand(remote)
}

// addRemote authorizes the key of this computer on host and writes the SSH config that
// reaches its VMs.
func addRemote(ctx context.Context, host string) error {
	err := sshcfg.ValidateRemoteHost(host)
	if err != nil {
		return err
	}

	keyPath, err := remoteKeyPath()
	if err != nil {
		return err
	}
	err = os.MkdirAll(filepath.Dir(keyPath), 0o700)
	if err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(keyPath), err)
	}
	pub, err := state.EnsureKey(keyPath, remoteKeyComment())
	if err != nil {
		return err
	}

	fmt.Printf("Authorizing the key of this computer on %s...\n", host)
	reply, err := authorizeOn(ctx, host, pub)
	if err != nil {
		return err
	}

	user, exceptions := remoteUsers(reply.Users)
	remote := sshcfg.RemoteHost{Host: host, User: user, Users: exceptions, KastlPath: reply.Kastl, IdentityFile: keyPath}
	path, err := remote.WriteConfig()
	if err != nil {
		return err
	}
	fmt.Printf("Wrote %s: login user %s", path, user)
	for _, name := range slices.Sorted(maps.Keys(exceptions)) {
		fmt.Printf(", %s for %s", exceptions[name], name)
	}
	fmt.Println(".")

	installed, err := sshcfg.IncludeInstalled()
	if err != nil {
		return err
	}
	if !installed {
		fmt.Println("~/.ssh/config does not include it yet: run 'kastl setup'.")
	}
	if !reply.Added {
		fmt.Printf("The key was already authorized on %s.\n", host)
	}
	if reply.Added && len(reply.Restart) > 0 {
		fmt.Printf("Running VMs on %s accept the key after their next start (kastl restart there):\n", host)
		for _, name := range reply.Restart {
			fmt.Printf("  %s\n", termsafe.Line(name)) // From the other computer.
		}
	}
	fmt.Printf("\nReach a VM <vm> of %s with: ssh <vm>.%s   (Zed: ssh://<vm>.%s/~/src/<repo>)\n", host, host, host)
	return nil
}

// remoteUsers picks the login user for all VMs of another computer, the most common one of
// users (VM → user), and returns the VMs with another user. On a tie defaultRemoteUser wins,
// else the first name. Entries that are no valid VM or user name are skipped with a warning:
// they come from the other computer and end up in ssh_config.
func remoteUsers(users map[string]string) (string, map[string]string) {
	valid := make(map[string]string)
	counts := make(map[string]int)
	for _, name := range slices.Sorted(maps.Keys(users)) {
		user := users[name]
		if config.ValidateName(name) != nil || config.ValidateUser(user) != nil {
			fmt.Fprintf(os.Stderr, "warning: skipping VM %q with user %q from the other computer\n", name, user)
			continue
		}
		valid[name] = user
		counts[user]++
	}

	common := defaultRemoteUser
	for _, user := range slices.Sorted(maps.Keys(counts)) {
		if counts[user] > counts[common] {
			common = user
		}
	}
	exceptions := make(map[string]string)
	for name, user := range valid {
		if user != common {
			exceptions[name] = user
		}
	}
	return common, exceptions
}

// remoteKeyPath returns the private key of this computer for the VMs of other computers:
// $XDG_DATA_HOME/kastl/remote/id_ed25519 (below kastlDirs, so no mount exposes it).
func remoteKeyPath() (string, error) {
	roots, err := state.NewRoots()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(roots.Data), "remote", "id_ed25519"), nil
}

// remoteKeyComment names this computer in the key, so the desktop's authorized_keys tells
// the devices apart; a host name that is no plain word is left out.
func remoteKeyComment() string {
	hostname, err := os.Hostname()
	if err != nil || !keyCommentRe.MatchString("kastl-remote@"+hostname) {
		return "kastl-remote"
	}
	return "kastl-remote@" + hostname
}

// authorizeOn runs authorizeArg on host with pub on stdin and returns its reply.
func authorizeOn(ctx context.Context, host, pub string) (authorizeReply, error) {
	var stdout bytes.Buffer
	cmd := exec.CommandContext(ctx, "ssh", "-T", "--", host, authorizeScript)
	cmd.Stdin = strings.NewReader(pub + "\n")
	cmd.Stdout = &stdout
	cmd.Stderr = os.Stderr

	err := cmd.Run()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == commandNotFoundExit {
		return authorizeReply{}, fmt.Errorf("kastl not found on %s: it must be in the PATH of the login shell there", host)
	}
	if err != nil {
		return authorizeReply{}, fmt.Errorf("authorize on %s: %w", host, err)
	}
	return parseAuthorizeReply(stdout.Bytes())
}

// parseAuthorizeReply decodes the reply of authorizeArg. The login shell may print to
// stdout before kastl runs (a profile with echo), so the last line counts.
func parseAuthorizeReply(out []byte) (authorizeReply, error) {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	var reply authorizeReply
	err := json.Unmarshal([]byte(lines[len(lines)-1]), &reply)
	if err != nil {
		return reply, fmt.Errorf("unexpected answer of kastl on the other computer (same kastl version there?): %w", err)
	}
	if reply.Kastl == "" {
		return reply, errors.New("unexpected answer of kastl on the other computer: no path of kastl")
	}
	return reply, nil
}

// runAuthorize implements authorizeArg: it reads one public key from stdin, adds it to
// remoteAuthorizedKeysFile and writes the reply to stdout.
func runAuthorize(stdin io.Reader, stdout io.Writer) error {
	data, err := io.ReadAll(io.LimitReader(stdin, maxPublicKeySize+1))
	if err != nil {
		return fmt.Errorf("read public key: %w", err)
	}
	if len(data) > maxPublicKeySize {
		return fmt.Errorf("public key longer than %d bytes", maxPublicKeySize)
	}
	line, err := parsePublicKeyLine(string(data))
	if err != nil {
		return err
	}

	path, err := remoteAuthorizedKeysPath()
	if err != nil {
		return err
	}
	added, err := addRemoteAuthorizedKey(path, line)
	if err != nil {
		return err
	}

	self, err := kastlPath()
	if err != nil {
		return err
	}
	// The key is in by now: failing here would leave the other computer without its SSH
	// config, and a second run would no longer list the VMs to restart. Both lists only
	// inform, so a failure is a warning (stderr reaches the other computer).
	reply := authorizeReply{Kastl: self, Added: added}
	reply.Users, err = vmUsers()
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: login users of the VMs unknown: %v\n", err)
	}
	if added {
		reply.Restart, err = runningVMs()
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: running VMs unknown, restart them to use the key: %v\n", err)
		}
	}
	return json.NewEncoder(stdout).Encode(reply)
}

// remoteAuthorizedKeysPath returns $XDG_CONFIG_HOME/kastl/authorized_keys.
func remoteAuthorizedKeysPath() (string, error) {
	overrideDir, err := config.OverrideDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(overrideDir), remoteAuthorizedKeysFile), nil
}

// parsePublicKeyLine checks that text is exactly one plain public key, without options
// (command=, from=, restrict …: kastl decides what a key may do), and returns it normalized:
// type, key and a comment if it is a plain word.
func parsePublicKeyLine(text string) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", errors.New("no public key given")
	}
	if strings.ContainsAny(text, "\r\n") {
		return "", errors.New("more than one line given, expected a single public key")
	}
	key, comment, options, rest, err := ssh.ParseAuthorizedKey([]byte(text))
	if err != nil {
		return "", fmt.Errorf("parse public key: %w", err)
	}
	if len(options) > 0 {
		return "", fmt.Errorf("public key with options (%s): only plain keys are accepted", strings.Join(options, ","))
	}
	if len(bytes.TrimSpace(rest)) > 0 {
		return "", errors.New("more than one public key given")
	}
	_, isCert := key.(*ssh.Certificate)
	if isCert {
		return "", errors.New("certificates are not accepted, give the plain public key")
	}

	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	if keyCommentRe.MatchString(comment) {
		line += " " + comment
	}
	return line, nil
}

// readRemoteAuthorizedKeys returns the normalized keys of path, nil if it does not exist.
// Empty lines and comments are skipped; any other line that is not a plain public key
// is an error, so a broken file never silently locks devices out or lets options through.
func readRemoteAuthorizedKeys(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}

	var keys []string
	for i, raw := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if len(trimmed) > maxPublicKeySize {
			return nil, fmt.Errorf("%s line %d: longer than %d bytes", path, i+1, maxPublicKeySize)
		}
		line, err := parsePublicKeyLine(trimmed)
		if err != nil {
			return nil, fmt.Errorf("%s line %d: %w", path, i+1, err)
		}
		keys = append(keys, line)
	}
	return keys, nil
}

// keyIdentity returns type and key of a normalized line, without the comment.
func keyIdentity(line string) string {
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return line
	}
	return fields[0] + " " + fields[1]
}

// addRemoteAuthorizedKey appends line to path unless the key is already there. It reports
// whether it added the key. Concurrent calls are serialized with a lock file.
func addRemoteAuthorizedKey(path, line string) (bool, error) {
	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err != nil {
		return false, fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	lock, err := state.AcquireLock(path + ".lock")
	if err != nil {
		return false, err
	}
	defer func() {
		_ = lock.Release() // The kernel releases it at exit anyway.
	}()

	keys, err := readRemoteAuthorizedKeys(path)
	if err != nil {
		return false, err
	}
	for _, key := range keys {
		if keyIdentity(key) == keyIdentity(line) {
			return false, nil
		}
	}

	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("read %s: %w", path, err)
	}
	content := string(data)
	if content != "" && !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	err = state.WriteFileAtomic(path, []byte(content+line+"\n"), 0o600)
	if err != nil {
		return false, fmt.Errorf("write %s: %w", path, err)
	}
	return true, nil
}

// remoteAuthorizedKeys returns the keys of other computers that kastl start adds to a VM.
func remoteAuthorizedKeys() ([]string, error) {
	path, err := remoteAuthorizedKeysPath()
	if err != nil {
		return nil, err
	}
	return readRemoteAuthorizedKeys(path)
}

// runningVMs returns the names of the VMs whose daemon runs.
func runningVMs() ([]string, error) {
	roots, err := state.NewRoots()
	if err != nil {
		return nil, err
	}
	names, err := roots.Names()
	if err != nil {
		return nil, err
	}
	var running []string
	for _, name := range names {
		pid, err := daemon.RunningPID(roots.Paths(name).PIDFile())
		if err == nil && pid > 0 {
			running = append(running, name)
		}
	}
	return running, nil
}

// vmUsers returns the login user of every VM that started at least once: the user of the
// SSH config kastl writes on each start (sshcfg.Host.WriteFiles).
func vmUsers() (map[string]string, error) {
	roots, err := state.NewRoots()
	if err != nil {
		return nil, err
	}
	names, err := roots.Names()
	if err != nil {
		return nil, err
	}
	users := make(map[string]string)
	for _, name := range names {
		user, err := sshcfg.ReadUser(roots.Paths(name).SSHConfig())
		if err == nil {
			users[name] = user
		}
	}
	return users, nil
}

// vmNameFromAlias returns the VM name of an alias <vm>.<host>. host is given separately
// because VM names may contain dots. ssh matches host patterns case-sensitively, so the
// suffix is compared exactly.
func vmNameFromAlias(alias, host string) (string, error) {
	name, ok := strings.CutSuffix(alias, "."+host)
	if host == "" || !ok || name == "" {
		return "", fmt.Errorf("invalid alias %q: expected <vm>.%s", alias, host)
	}
	// The name becomes a path below the runtime directory: no separators or "..".
	err := config.ValidateName(name)
	if err != nil {
		return "", fmt.Errorf("alias %q: %w", alias, err)
	}
	return name, nil
}

// runProxy implements sshcfg.ProxyArg: it connects stdin and stdout to the sshd of the VM
// named by alias (<vm>.<host>) through its vsock socket. A VM that is not running is an
// error, not a start: Zed would wait silently through build and boot. user is the user ssh
// logs in with; if the VM has another one, the error names it (sshd would only refuse).
func runProxy(alias, host, user string, stdin io.Reader, stdout io.Writer) error {
	name, err := vmNameFromAlias(alias, host)
	if err != nil {
		return err
	}
	roots, err := state.NewRoots()
	if err != nil {
		return err
	}
	paths := roots.Paths(name)
	pid, err := daemon.RunningPID(paths.PIDFile())
	if err != nil {
		return err
	}
	if pid == 0 {
		// The ProxyCommand runs in a non-login shell: XDG variables set only in a login
		// profile are missing here, and kastl looks in other directories than 'kastl start'.
		hostname, _ := os.Hostname() // Only for the message.
		return fmt.Errorf("VM %q is not running on %s (start it there: kastl --vm %s start; kastl looked in %s, "+
			"set XDG_RUNTIME_DIR/XDG_DATA_HOME for non-login SSH sessions if 'kastl start' uses others)",
			name, hostname, name, roots.Runtime)
	}
	// Unknown (no config yet): sshd decides.
	vmUser, err := sshcfg.ReadUser(paths.SSHConfig())
	if err == nil && vmUser != user {
		return fmt.Errorf("VM %q uses the login user %q, not %q: ssh %s@%s, or run 'kastl remote add %s' again on your computer",
			name, vmUser, user, vmUser, alias, host)
	}

	conn, err := dialSSH(paths.VsockSocket())
	if err != nil {
		return fmt.Errorf("connect to the SSH server of VM %q: %w", name, err)
	}
	return pipeStdio(conn, stdin, stdout)
}

// dialSSH connects to the sshd of the VM. Ctrl-C and SIGTERM cancel only the dial: while
// the connection runs, they must end the process as usual.
func dialSSH(vsockSocket string) (net.Conn, error) {
	ctx, cancel := signalContext()
	defer cancel()
	return vsock.Dialer{SocketPath: vsockSocket}.DialContext(ctx, seed.VsockPort(sshGuestPort))
}

// pipeStdio copies stdin to conn and conn to stdout. It returns when the VM side ends;
// the end of stdin only half-closes conn, so the reply still arrives.
func pipeStdio(conn net.Conn, stdin io.Reader, stdout io.Writer) error {
	defer func() {
		_ = conn.Close() // Done with it either way.
	}()
	go func() {
		_, _ = io.Copy(conn, stdin) // Ends with stdin or the connection; nothing to report.
		cw, ok := conn.(interface{ CloseWrite() error })
		if ok {
			_ = cw.CloseWrite() // Signal EOF; failure only means the VM side is gone.
		}
	}()
	_, err := io.Copy(stdout, conn)
	if err != nil && !errors.Is(err, net.ErrClosed) {
		return fmt.Errorf("copy from the VM: %w", err)
	}
	return nil
}

// kastlPath returns the path the other computer should run kastl with: the "kastl" the login
// shell finds in PATH if that is this program, so a symlink (~/.local/bin/kastl pointing to a
// versioned install) keeps working after an update; else the running executable, whose
// path os.Executable reports with symlinks resolved.
func kastlPath() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("locate kastl executable: %w", err)
	}
	found, err := exec.LookPath("kastl")
	if err != nil {
		return self, nil
	}
	found, err = filepath.Abs(found)
	if err != nil {
		return self, nil
	}
	foundInfo, err := os.Stat(found)
	if err != nil {
		return self, nil
	}
	selfInfo, err := os.Stat(self)
	if err != nil || !os.SameFile(foundInfo, selfInfo) {
		return self, nil
	}
	return found, nil
}
