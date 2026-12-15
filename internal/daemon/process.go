package daemon

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/kastl-dev/kastl/internal/state"
)

// Arg is the hidden first CLI argument that switches the kastl binary into daemon mode.
const Arg = "__daemon"

const (
	// NoSystemdEnv set to a non-empty value starts the daemon as detached process even if
	// a systemd user manager is available.
	NoSystemdEnv = "KASTL_NO_SYSTEMD"

	// unitPrefix is the name prefix of the systemd user units of the VM daemons.
	unitPrefix = "kastl-vm-"

	// unitStopTimeout bounds the stop of a daemon unit before systemd kills the rest of it.
	// It covers the daemon's own shutdown, 50 s at most: the guest repository status
	// (shutdownRepoStatusTimeout, 5 s), the guest (guestShutdownTimeout, 30 s), the VMM
	// (vmmShutdownTimeout, 10 s) and the helpers, stopped concurrently (helperStopTimeout,
	// 5 s). It stays below the 90 s systemd grants the user manager when the host shuts
	// down.
	unitStopTimeout = 60 * time.Second
	// unitGoneTimeout bounds waiting for the unit of an earlier run to disappear.
	unitGoneTimeout = 10 * time.Second

	// lingerDir holds a file per user whose user manager keeps running after logout.
	lingerDir = "/var/lib/systemd/linger"

	// environmentFileName is the file in the VM's runtime directory (next to the spec)
	// that passes the caller's environment to the daemon unit (see writeEnvironmentFile).
	environmentFileName = "daemon.env"
)

// SpawnResult describes how the daemon was started.
type SpawnResult struct {
	// Unit is the systemd user unit the daemon runs in, "" for a detached process.
	Unit string
	// Fallback is set if starting the unit failed and the daemon was started as detached
	// process instead.
	Fallback error
	// SkippedEnv names the environment variables the unit did not get: systemd cannot
	// represent their name or value (control characters, invalid UTF-8).
	SkippedEnv []string
}

// UnitName returns the systemd user unit of the daemon of the VM name.
func UnitName(name string) string {
	return unitPrefix + name + ".service"
}

// Spawn starts the daemon of the VM name in the background, reading spec from specPath and
// appending its output to logPath.
//
// With a systemd user manager the daemon runs in its own transient user unit, so it shuts the
// VM down cleanly when the host shuts down or the user manager stops: KillMode=mixed sends
// SIGTERM only to the daemon, which stops the guest, cloud-hypervisor and its helpers itself.
// As a detached process in the login session, systemd would send SIGTERM to cloud-hypervisor
// at the same time, which then exits at once like a pulled plug. Without systemd (or with
// NoSystemdEnv) the daemon is started as detached process.
//
// specPath must lie in the directory of the VM's PID file: RunningPID and Stop identify the
// daemon of the VM by the directory of the spec path in its command line.
func Spawn(executable, specPath, logPath, name string) (SpawnResult, error) {
	specPath, err := filepath.Abs(specPath)
	if err != nil {
		return SpawnResult{}, fmt.Errorf("resolve daemon spec path: %w", err)
	}

	// One left behind by a daemon that ended before it removed it (or a crash of this
	// process right after systemd-run failed).
	err = removeStaleEnvironmentFile(filepath.Dir(specPath))
	if err != nil {
		return SpawnResult{}, err
	}

	if !systemdAvailable(os.Getenv("XDG_RUNTIME_DIR")) {
		return SpawnResult{}, spawnDetached(executable, specPath, logPath)
	}

	unit := UnitName(name)
	skipped, err := spawnUnit(unit, executable, specPath, logPath)
	if err == nil {
		return SpawnResult{Unit: unit, SkippedEnv: skipped}, nil
	}
	return SpawnResult{Fallback: err}, spawnDetached(executable, specPath, logPath)
}

// systemdAvailable reports whether a systemd user manager can start units for this user.
func systemdAvailable(runtimeDir string) bool {
	if os.Getenv(NoSystemdEnv) != "" || runtimeDir == "" {
		return false
	}
	_, err := exec.LookPath("systemd-run")
	if err != nil {
		return false
	}
	// The private socket of the user manager, used by systemd-run --user.
	_, err = os.Stat(filepath.Join(runtimeDir, "systemd", "private"))
	return err == nil
}

// spawnUnit starts the daemon as transient systemd user unit. It returns the names of the
// environment variables the unit could not get.
func spawnUnit(unit, executable, specPath, logPath string) ([]string, error) {
	// Create the log with private permissions; systemd only appends to it.
	logFile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open daemon log %s: %w", logPath, err)
	}
	err = logFile.Close()
	if err != nil {
		return nil, fmt.Errorf("close daemon log %s: %w", logPath, err)
	}

	// The unit of an earlier run blocks the name while systemd still stops it (restart right
	// after the daemon exited), or if it failed (--collect usually prevents that).
	waitUnitInactive(unit, unitGoneTimeout)
	_ = exec.Command("systemctl", "--user", "reset-failed", unit).Run() // Fails if there is none.

	envPath := filepath.Join(filepath.Dir(specPath), environmentFileName)
	skipped, err := writeEnvironmentFile(envPath, os.Environ())
	if err != nil {
		return nil, err
	}
	// The daemon removes it once it runs, i.e. after systemd read it (see
	// removeEnvironmentFile): systemd-run may return before (Type=exec, which would wait,
	// needs systemd 240). It holds the caller's secrets, so it does not stay.
	args := unitArgs(unit, executable, specPath, logPath, envPath)
	out, err := exec.Command("systemd-run", args...).CombinedOutput()
	if err != nil {
		_ = os.Remove(envPath) // No daemon will read it; private to the user anyway.
		return nil, fmt.Errorf("start systemd user unit %s: %w: %s", unit, err, strings.TrimSpace(string(out)))
	}
	return skipped, nil
}

// waitUnitInactive waits up to timeout until unit is neither active nor changing state.
// Afterwards systemd-run fails with a clear error if the unit is still there.
func waitUnitInactive(unit string, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for {
		// is-active exits non-zero for every state but active; the state is on stdout.
		out, _ := exec.Command("systemctl", "--user", "is-active", unit).Output() // State is in out.
		if !unitBusy(strings.TrimSpace(string(out))) || time.Now().After(deadline) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// unitBusy reports whether a unit in state (systemctl is-active) blocks starting a new unit
// with the same name.
func unitBusy(state string) bool {
	switch state {
	case "active", "activating", "deactivating", "reloading", "refreshing":
		return true
	}
	return false
}

// unitArgs returns the systemd-run arguments that start the daemon in unit with the
// environment of envFile (see writeEnvironmentFile). The environment is never put on the
// command line: other local users can read it in /proc/<pid>/cmdline.
func unitArgs(unit, executable, specPath, logPath, envFile string) []string {
	name := strings.TrimSuffix(strings.TrimPrefix(unit, unitPrefix), ".service")
	return []string{
		"--user",
		"--unit=" + unit,
		"--description=kastl VM " + name,
		"--collect",
		"--quiet",
		// No Type=exec (systemd 240): the daemon removes envFile itself.
		"--property=KillMode=mixed",
		"--property=TimeoutStopSec=" + strconv.Itoa(int(unitStopTimeout/time.Second)),
		"--property=StandardOutput=append:" + logPath,
		"--property=StandardError=append:" + logPath,
		"--property=EnvironmentFile=" + envFile,
		"--", executable, Arg, specPath,
	}
}

// writeEnvironmentFile writes environ to path (private to the user) for the daemon unit:
// the daemon gets the caller's environment (PATH for passt, virtiofsd and podman, KASTL_*
// overrides), not the one of the user manager. Variables that systemd sets for a unit
// itself are left out. It returns the names of the variables that cannot be passed (see
// encodeEnvironment).
func writeEnvironmentFile(path string, environ []string) ([]string, error) {
	data, skipped := encodeEnvironment(environ)
	// Created anew, so neither a symlink nor the permissions of an old file apply.
	err := os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("remove old environment file %s: %w", path, err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create environment file %s: %w", path, err)
	}
	_, err = file.Write(data)
	closeErr := file.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(path) // Incomplete.
		return nil, fmt.Errorf("write environment file %s: %w", path, err)
	}
	return skipped, nil
}

// removeStaleEnvironmentFile removes the environment file of the daemon whose runtime
// directory is runtimeDir, if there is one.
func removeStaleEnvironmentFile(runtimeDir string) error {
	path := filepath.Join(runtimeDir, environmentFileName)
	err := os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale environment file %s: %w", path, err)
	}
	return nil
}

// removeEnvironmentFile removes the environment file that passed the caller's environment
// to the daemon unit (see spawnUnit), next to pidFile in the VM's runtime directory. The
// daemon runs, so systemd read it already. A failure is only logged: the file is private
// to the user and removed by the next Spawn.
func removeEnvironmentFile(pidFile string, logger *slog.Logger) {
	err := removeStaleEnvironmentFile(filepath.Dir(pidFile))
	if err != nil {
		logger.Warn("remove environment file of the daemon unit failed", "err", err)
	}
}

// encodeEnvironment encodes environ in the format of systemd's EnvironmentFile=: one
// KEY="value" per line, in the value only `"`, `\`, "`" and `$` escaped with a backslash
// (systemd removes those backslashes and keeps all others, newlines included). systemd
// drops assignments with names that are no shell variable names and values with control
// characters other than tab and newline or invalid UTF-8; those are returned as skipped.
// Variables that systemd sets for a unit itself and entries without a name are left out
// silently.
func encodeEnvironment(environ []string) (data []byte, skipped []string) {
	var buf bytes.Buffer
	for _, kv := range environ {
		key, value, ok := strings.Cut(kv, "=")
		if !ok || key == "" || isUnitManagedEnv(key) {
			continue
		}
		if !isEnvironmentName(key) || !isEnvironmentValue(value) {
			skipped = append(skipped, key)
			continue
		}
		buf.WriteString(key)
		buf.WriteString(`="`)
		for _, r := range value {
			if strings.ContainsRune("\"\\`$", r) {
				buf.WriteByte('\\')
			}
			buf.WriteRune(r)
		}
		buf.WriteString("\"\n")
	}
	return buf.Bytes(), skipped
}

// isEnvironmentName reports whether name is a shell variable name ([A-Za-z_][A-Za-z0-9_]*),
// which every systemd version accepts.
func isEnvironmentName(name string) bool {
	for i, r := range name {
		letter := r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z'
		if !letter && (i == 0 || r < '0' || r > '9') {
			return false
		}
	}
	return name != ""
}

// isEnvironmentValue reports whether systemd accepts value: valid UTF-8 without ASCII control
// characters other than tab and newline.
func isEnvironmentValue(value string) bool {
	if !utf8.ValidString(value) {
		return false
	}
	return !strings.ContainsFunc(value, func(r rune) bool {
		return r != '\t' && r != '\n' && (r < 0x20 || r == 0x7f)
	})
}

// isUnitManagedEnv reports whether systemd sets the environment variable for a unit itself,
// or it describes the caller's own unit; such variables are not copied into the daemon unit.
func isUnitManagedEnv(key string) bool {
	switch key {
	case "INVOCATION_ID", "JOURNAL_STREAM", "LISTEN_FDNAMES", "LISTEN_FDS", "LISTEN_PID",
		"MAINPID", "MANAGERPID", "NOTIFY_SOCKET", "SYSTEMD_EXEC_PID", "WATCHDOG_PID",
		"WATCHDOG_USEC", "SERVICE_RESULT", "EXIT_CODE", "EXIT_STATUS",
		"MONITOR_EXIT_CODE", "MONITOR_EXIT_STATUS":
		return true
	}
	return false
}

// UnitOf returns the kastl daemon unit the process pid runs in, "" if it runs in none.
func UnitOf(pid int) string {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return "" // Process gone or no cgroups: treated as no unit.
	}
	return unitFromCgroup(data)
}

// unitFromCgroup extracts the kastl daemon unit from the content of /proc/<pid>/cgroup.
func unitFromCgroup(data []byte) string {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		// cgroup v2: "0::/user.slice/user-1000.slice/user@1000.service/app.slice/kastl-vm-x.service"
		_, cgroupPath, ok := strings.Cut(scanner.Text(), "::")
		if !ok {
			continue
		}
		unit := path.Base(cgroupPath)
		if strings.HasPrefix(unit, unitPrefix) && strings.HasSuffix(unit, ".service") {
			return unit
		}
	}
	return ""
}

// LingerEnabled reports whether the user manager of the current user keeps running after
// the last logout (loginctl enable-linger). Without it, daemon units stop at logout.
func LingerEnabled() bool {
	current, err := user.Current()
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(lingerDir, current.Username))
	return err == nil
}

// spawnDetached starts the daemon as detached background process in a new session.
func spawnDetached(executable, specPath, logPath string) error {
	logFile, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open daemon log %s: %w", logPath, err)
	}
	defer func() {
		_ = logFile.Close() // The child holds its own descriptor.
	}()

	cmd := exec.Command(executable, Arg, specPath)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	err = cmd.Start()
	if err != nil {
		return fmt.Errorf("start daemon: %w", err)
	}

	// Reap the daemon if it exits while this kastl process still runs (e.g. 'kastl start' stops
	// it again after a failed or interrupted boot): an unreaped zombie would look alive to
	// Stop until this process exits. Output goes to a file, so Wait copies nothing.
	go func() {
		_ = cmd.Wait() // The exit status is in the daemon log; nobody else waits for it.
	}()
	return nil
}

// processGone reports whether the process pid has exited: it does not exist, or it is a
// zombie (exited, not reaped by its parent yet).
func processGone(pid int) bool {
	err := syscall.Kill(pid, 0)
	if errors.Is(err, syscall.ESRCH) {
		return true
	}
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	// The state follows the command name in parentheses, which may itself contain ")".
	end := bytes.LastIndexByte(stat, ')')
	return end >= 0 && end+2 < len(stat) && stat[end+2] == 'Z'
}

// RunningPID returns the PID of the running daemon or 0 if it is not running.
// A stale PID file (process gone or reused by another program) yields 0.
//
// The process must be the daemon of this VM: its spec path argument has to lie in the
// directory of pidFile (the VM's runtime directory, see Spawn). A PID reused by the
// daemon of another VM also yields 0, so Stop never signals a foreign VM.
func RunningPID(pidFile string) (int, error) {
	data, err := os.ReadFile(pidFile)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read pid file %s: %w", pidFile, err)
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, nil // Corrupt PID file is treated as not running.
	}

	cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return 0, nil // Process is gone.
	}
	runtimeDir, err := filepath.Abs(filepath.Dir(pidFile))
	if err != nil {
		return 0, fmt.Errorf("resolve pid file %s: %w", pidFile, err)
	}
	if !isDaemonCmdline(cmdline, runtimeDir) {
		return 0, nil // PID was reused by another program or the daemon of another VM.
	}
	return pid, nil
}

// Running reports whether the daemon of the VM with paths runs. A PID file that cannot be
// read counts as running: callers use it to keep the ports of running VMs apart
// (state.Roots.OtherVMPorts).
func Running(paths state.Paths) bool {
	pid, err := RunningPID(paths.PIDFile())
	return err != nil || pid != 0
}

// isDaemonCmdline reports whether a NUL separated /proc cmdline belongs to the kastl daemon
// whose spec file lies in runtimeDir (`kastl __daemon <runtimeDir>/<spec>`).
func isDaemonCmdline(cmdline []byte, runtimeDir string) bool {
	args := bytes.Split(bytes.TrimRight(cmdline, "\x00"), []byte{0})
	if len(args) != 3 || string(args[1]) != Arg {
		return false
	}
	specPath := string(args[2])
	if !filepath.IsAbs(specPath) || !filepath.IsAbs(runtimeDir) {
		return false // Relative paths depend on the working directory and cannot be compared.
	}
	return filepath.Dir(filepath.Clean(specPath)) == filepath.Clean(runtimeDir)
}

// Stop sends SIGTERM to the running daemon and waits until it exits.
// It returns false if the daemon was not running.
func Stop(pidFile string, timeout time.Duration) (bool, error) {
	pid, err := RunningPID(pidFile)
	if err != nil {
		return false, err
	}
	if pid == 0 {
		return false, nil
	}

	err = syscall.Kill(pid, syscall.SIGTERM)
	if err != nil {
		return false, fmt.Errorf("signal daemon %d: %w", pid, err)
	}

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if processGone(pid) {
			return true, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return true, fmt.Errorf("daemon %d did not exit within %s", pid, timeout)
}

// SystemdAvailable reports whether Spawn starts the daemon in a systemd user unit (unless
// that fails), i.e. with the groups and limits of the user manager.
func SystemdAvailable() bool {
	return systemdAvailable(os.Getenv("XDG_RUNTIME_DIR"))
}
