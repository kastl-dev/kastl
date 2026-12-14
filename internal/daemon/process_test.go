package daemon

import (
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUnitArgs(t *testing.T) {
	args := unitArgs("kastl-vm-proj.service", "/usr/bin/kastl", "/run/kastl/proj/daemon.json", "/run/kastl/proj/daemon.log",
		"/run/kastl/proj/daemon.env")

	assert.Equal(t, []string{
		"--user",
		"--unit=kastl-vm-proj.service",
		"--description=kastl VM proj",
		"--collect",
		"--quiet",
		"--property=KillMode=mixed",
		"--property=TimeoutStopSec=60",
		"--property=StandardOutput=append:/run/kastl/proj/daemon.log",
		"--property=StandardError=append:/run/kastl/proj/daemon.log",
		"--property=EnvironmentFile=/run/kastl/proj/daemon.env",
		"--",
		"/usr/bin/kastl", Arg, "/run/kastl/proj/daemon.json",
	}, args)
}

func TestEncodeEnvironment(t *testing.T) {
	tests := []struct {
		name        string
		environ     []string
		want        string
		wantSkipped []string
	}{
		{
			name:    "plain",
			environ: []string{"PATH=/usr/bin:/bin", "EMPTY=", "KASTL_CLOUD_HYPERVISOR=/opt/ch"},
			want:    "PATH=\"/usr/bin:/bin\"\nEMPTY=\"\"\nKASTL_CLOUD_HYPERVISOR=\"/opt/ch\"\n",
		},
		{
			name:    "special characters are escaped",
			environ: []string{`TOKEN=a "b" \c $d ` + "`e`" + ` 'f' #g`, "SPACES=  x  "},
			want:    `TOKEN="a \"b\" \\c \$d ` + "\\`e\\`" + ` 'f' #g"` + "\n" + `SPACES="  x  "` + "\n",
		},
		{
			name:    "newlines and tabs are kept",
			environ: []string{"MULTI=line\nvalue\\\nend\t."},
			want:    "MULTI=\"line\nvalue\\\\\nend\t.\"\n",
		},
		{
			name:    "unit variables and broken entries are left out",
			environ: []string{"NOTIFY_SOCKET=/run/notify", "INVOCATION_ID=abc", "=broken", "noequals"},
			want:    "",
		},
		{
			name: "unrepresentable ones are skipped",
			environ: []string{
				"CTRL=a\x01b", "NUL=a\x00b", "CR=a\rb", "BAD_UTF8=\xff", "BASH_FUNC_f%%=() { :; }", "1X=y", "OK=ü",
			},
			want:        "OK=\"ü\"\n",
			wantSkipped: []string{"CTRL", "NUL", "CR", "BAD_UTF8", "BASH_FUNC_f%%", "1X"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, skipped := encodeEnvironment(tt.environ)
			assert.Equal(t, tt.want, string(data))
			assert.Equal(t, tt.wantSkipped, skipped)
		})
	}
}

func TestWriteEnvironmentFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.env")
	// A leftover (or planted) symlink is replaced, never followed.
	target := filepath.Join(dir, "target")
	require.NoError(t, os.Symlink(target, path))

	skipped, err := writeEnvironmentFile(path, []string{"A=1", "B=\x01"})
	require.NoError(t, err)
	assert.Equal(t, []string{"B"}, skipped)
	assert.NoFileExists(t, target)
	info, err := os.Lstat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode())
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "A=\"1\"\n", string(data))

	_, err = writeEnvironmentFile(filepath.Join(dir, "missing", "daemon.env"), nil)
	assert.Error(t, err)
}

func TestUnitFromCgroup(t *testing.T) {
	tests := []struct {
		name   string
		cgroup string
		want   string
	}{
		{
			name:   "daemon unit",
			cgroup: "0::/user.slice/user-1000.slice/user@1000.service/app.slice/kastl-vm-proj.service\n",
			want:   "kastl-vm-proj.service",
		},
		{
			name:   "login session",
			cgroup: "0::/user.slice/user-1000.slice/session-3.scope\n",
		},
		{
			name:   "other service",
			cgroup: "0::/user.slice/user-1000.slice/user@1000.service/app.slice/kastl-vm-proj.scope\n",
		},
		{
			name:   "cgroup v1 lines are skipped",
			cgroup: "12:pids:/user.slice\n1:name=systemd:/user.slice/kastl-vm-x.service\n0::/user.slice/user@1000.service/app.slice/kastl-vm-x.service\n",
			want:   "kastl-vm-x.service",
		},
		{
			name: "empty",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, unitFromCgroup([]byte(tt.cgroup)))
		})
	}
}

func TestUnitOfOwnProcess(t *testing.T) {
	// The test does not run in a kastl daemon unit.
	assert.Empty(t, UnitOf(os.Getpid()))
	assert.Empty(t, UnitOf(-1), "missing process")
}

func TestUnitBusy(t *testing.T) {
	for _, state := range []string{"active", "activating", "deactivating", "reloading", "refreshing"} {
		assert.True(t, unitBusy(state), state)
	}
	for _, state := range []string{"inactive", "failed", "unknown", ""} {
		assert.False(t, unitBusy(state), state)
	}
}

// fakeSystemd installs fake systemd-run and systemctl scripts in front of PATH and a user
// manager socket in a new XDG_RUNTIME_DIR. systemd-run writes its arguments, one per line,
// to <dir>/systemd-run.args and exits with runExit; systemctl prints the content of
// <dir>/state for is-active. It returns dir.
func fakeSystemd(t *testing.T, runExit int) string {
	t.Helper()
	dir := t.TempDir()
	writeScript(t, filepath.Join(dir, "systemd-run"),
		`printf '%s\n' "$@" > "`+dir+`/systemd-run.args"
for arg; do
	case "$arg" in --property=EnvironmentFile=*) cp "${arg#--property=EnvironmentFile=}" "`+dir+`/systemd-run.env";; esac
done
[ `+itoa(runExit)+` -eq 0 ] || echo "Failed to start transient service unit" >&2
exit `+itoa(runExit)+`
`)
	writeScript(t, filepath.Join(dir, "systemctl"),
		`echo "$@" >> "`+dir+`/systemctl.calls"
if [ "$2" = is-active ]; then cat "`+dir+`/state" 2>/dev/null || echo inactive; exit 3; fi
exit 0
`)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	runtimeDir := filepath.Join(dir, "run")
	require.NoError(t, os.MkdirAll(filepath.Join(runtimeDir, "systemd"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(runtimeDir, "systemd", "private"), nil, 0o600))
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	t.Setenv(NoSystemdEnv, "")
	return dir
}

// writeScript writes an executable shell script.
func writeScript(t *testing.T, path, body string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755))
}

// itoa formats a small integer for the scripts.
func itoa(n int) string {
	return string(rune('0' + n))
}

// fakeDaemon returns an executable that writes "<args>" to marker when started.
func fakeDaemon(t *testing.T, marker string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "kastl")
	writeScript(t, path, `echo "$@" > "`+marker+`"`+"\n")
	return path
}

func TestSystemdAvailable(t *testing.T) {
	dir := fakeSystemd(t, 0)
	runtimeDir := filepath.Join(dir, "run")

	assert.True(t, systemdAvailable(runtimeDir))
	assert.False(t, systemdAvailable(""), "no runtime directory")
	assert.False(t, systemdAvailable(t.TempDir()), "no user manager socket")

	t.Setenv(NoSystemdEnv, "1")
	assert.False(t, systemdAvailable(runtimeDir), "disabled by the user")
}

func TestSpawnStartsUnit(t *testing.T) {
	dir := fakeSystemd(t, 0)
	t.Setenv("KASTL_E2E_MARK", "passed through")
	t.Setenv("KASTL_E2E_SECRET", "s3cr3t")
	t.Setenv("KASTL_E2E_CTRL", "a\x01b")
	logPath := filepath.Join(t.TempDir(), "daemon.log")
	runtimeDir := t.TempDir()
	specPath := filepath.Join(runtimeDir, "daemon.json")

	result, err := Spawn("/usr/bin/kastl", specPath, logPath, "proj")
	require.NoError(t, err)
	assert.Equal(t, SpawnResult{Unit: "kastl-vm-proj.service", SkippedEnv: []string{"KASTL_E2E_CTRL"}}, result)

	data, err := os.ReadFile(filepath.Join(dir, "systemd-run.args"))
	require.NoError(t, err)
	assert.NotContains(t, string(data), "s3cr3t", "the environment is not on the command line")
	args := strings.Split(strings.TrimSpace(string(data)), "\n")
	assert.Contains(t, args, "--unit=kastl-vm-proj.service")
	assert.Contains(t, args, "--property=KillMode=mixed")
	assert.Contains(t, args, "--property=EnvironmentFile="+filepath.Join(runtimeDir, environmentFileName))
	assert.Equal(t, []string{"--", "/usr/bin/kastl", Arg, specPath}, args[len(args)-4:])

	env, err := os.ReadFile(filepath.Join(dir, "systemd-run.env"))
	require.NoError(t, err)
	assert.Contains(t, string(env), "KASTL_E2E_MARK=\"passed through\"\n")
	assert.Contains(t, string(env), "KASTL_E2E_SECRET=\"s3cr3t\"\n")
	// systemd-run may return before systemd read it (no Type=exec): the daemon removes it.
	info, err := os.Stat(filepath.Join(runtimeDir, environmentFileName))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	calls, err := os.ReadFile(filepath.Join(dir, "systemctl.calls"))
	require.NoError(t, err)
	assert.Contains(t, string(calls), "--user reset-failed kastl-vm-proj.service")

	info, err = os.Stat(logPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "log created private before systemd appends")
}

func TestSpawnRemovesStaleEnvironmentFile(t *testing.T) {
	t.Setenv(NoSystemdEnv, "1")
	runtimeDir := t.TempDir()
	stale := filepath.Join(runtimeDir, environmentFileName)
	require.NoError(t, os.WriteFile(stale, []byte("SECRET=\"x\"\n"), 0o600))
	marker := filepath.Join(t.TempDir(), "started")

	_, err := Spawn(fakeDaemon(t, marker), filepath.Join(runtimeDir, "daemon.json"), filepath.Join(t.TempDir(), "daemon.log"), "proj")
	require.NoError(t, err)
	assert.NoFileExists(t, stale, "left behind by a daemon that died before removing it")

	// It cannot be removed: nothing is started.
	require.NoError(t, os.Mkdir(stale, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(stale, "f"), nil, 0o600))
	_, err = Spawn(fakeDaemon(t, marker), filepath.Join(runtimeDir, "daemon.json"), filepath.Join(t.TempDir(), "daemon.log"), "proj")
	assert.ErrorContains(t, err, "remove stale environment file")
}

func TestDaemonRemovesEnvironmentFile(t *testing.T) {
	runtimeDir := t.TempDir()
	envFile := filepath.Join(runtimeDir, environmentFileName)
	require.NoError(t, os.WriteFile(envFile, []byte("SECRET=\"x\"\n"), 0o600))
	var logs strings.Builder
	logger := slog.New(slog.NewTextHandler(&logs, nil))

	removeEnvironmentFile(filepath.Join(runtimeDir, "daemon.pid"), logger)
	assert.NoFileExists(t, envFile)
	removeEnvironmentFile(filepath.Join(runtimeDir, "daemon.pid"), logger)
	assert.Empty(t, logs.String(), "none is fine: a detached daemon")

	require.NoError(t, os.Mkdir(envFile, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(envFile, "f"), nil, 0o600))
	removeEnvironmentFile(filepath.Join(runtimeDir, "daemon.pid"), logger)
	assert.Contains(t, logs.String(), "remove environment file of the daemon unit failed", "logged, the VM starts")
}

func TestSpawnFallsBackToDetached(t *testing.T) {
	fakeSystemd(t, 1)
	marker := filepath.Join(t.TempDir(), "started")

	specPath := filepath.Join(t.TempDir(), "spec.json")
	result, err := Spawn(fakeDaemon(t, marker), specPath, filepath.Join(t.TempDir(), "daemon.log"), "proj")
	require.NoError(t, err)
	assert.Empty(t, result.Unit)
	require.Error(t, result.Fallback)
	assert.Contains(t, result.Fallback.Error(), "Failed to start transient service unit")
	assert.NoFileExists(t, filepath.Join(filepath.Dir(specPath), environmentFileName), "removed after a failure too")

	assert.Eventually(t, func() bool {
		data, err := os.ReadFile(marker)
		return err == nil && strings.TrimSpace(string(data)) == Arg+" "+specPath
	}, 5*time.Second, 20*time.Millisecond, "detached daemon not started")
}

func TestSpawnWithoutSystemd(t *testing.T) {
	dir := fakeSystemd(t, 0)
	t.Setenv(NoSystemdEnv, "1")
	marker := filepath.Join(t.TempDir(), "started")

	result, err := Spawn(fakeDaemon(t, marker), filepath.Join(t.TempDir(), "spec.json"), filepath.Join(t.TempDir(), "daemon.log"), "proj")
	require.NoError(t, err)
	assert.Equal(t, SpawnResult{}, result)
	assert.Eventually(t, func() bool {
		_, err := os.Stat(marker)
		return err == nil
	}, 5*time.Second, 20*time.Millisecond, "detached daemon not started")
	assert.NoFileExists(t, filepath.Join(dir, "systemd-run.args"), "systemd must not be used")
}

func TestWaitUnitInactive(t *testing.T) {
	dir := fakeSystemd(t, 0)
	state := filepath.Join(dir, "state")
	require.NoError(t, os.WriteFile(state, []byte("deactivating\n"), 0o600))

	go func() {
		time.Sleep(300 * time.Millisecond)
		_ = os.WriteFile(state, []byte("inactive\n"), 0o600) // The test fails on timeout otherwise.
	}()
	start := time.Now()
	waitUnitInactive("kastl-vm-proj.service", 5*time.Second)
	elapsed := time.Since(start)
	assert.GreaterOrEqual(t, elapsed, 300*time.Millisecond, "returned while the unit was still stopping")
	assert.Less(t, elapsed, 5*time.Second)

	// A unit that never stops does not block forever.
	require.NoError(t, os.WriteFile(state, []byte("active\n"), 0o600))
	start = time.Now()
	waitUnitInactive("kastl-vm-proj.service", 300*time.Millisecond)
	assert.Less(t, time.Since(start), 2*time.Second)
}

func TestProcessGone(t *testing.T) {
	assert.False(t, processGone(os.Getpid()))

	// An exited child that is not reaped yet is a zombie: gone, although kill(pid, 0) works.
	cmd := exec.Command("sh", "-c", "exit 0")
	require.NoError(t, cmd.Start())
	pid := cmd.Process.Pid
	require.Eventually(t, func() bool { return processGone(pid) }, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, syscall.Kill(pid, 0), "still a zombie")
	require.NoError(t, cmd.Wait())
	assert.True(t, processGone(pid))

	running := exec.Command("sleep", "30")
	require.NoError(t, running.Start())
	defer func() {
		_ = running.Process.Kill() // Test cleanup.
		_ = running.Wait()
	}()
	assert.False(t, processGone(running.Process.Pid))
}

func TestTimingFromEnv(t *testing.T) {
	tests := []struct {
		name          string
		env           map[string]string
		wantShutdown  time.Duration
		wantClockSync time.Duration
		wantErr       bool
	}{
		{name: "defaults", env: map[string]string{}},
		{name: "both", env: map[string]string{GuestShutdownTimeoutEnv: "5s", ClockSyncIntervalEnv: "2s"},
			wantShutdown: 5 * time.Second, wantClockSync: 2 * time.Second},
		{name: "invalid", env: map[string]string{GuestShutdownTimeoutEnv: "soon"}, wantErr: true},
		{name: "zero", env: map[string]string{ClockSyncIntervalEnv: "0s"}, wantErr: true},
		{name: "negative", env: map[string]string{ClockSyncIntervalEnv: "-1s"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			shutdown, clockSync, err := TimingFromEnv(func(key string) string { return tt.env[key] })
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantShutdown, shutdown)
			assert.Equal(t, tt.wantClockSync, clockSync)
		})
	}
}
