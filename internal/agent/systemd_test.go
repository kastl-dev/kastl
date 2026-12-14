package agent

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeTestFile creates path with content, including parent directories.
func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func TestParseSysctlConf(t *testing.T) {
	got := parseSysctlConf(`
# comment
; also a comment
net.ipv4.ip_forward = 1
-kernel.missing=5
  vm.swappiness=10
net/ipv4/conf/eth0.1/rp_filter = 2
kernel.*.glob = 1
no-equals-sign
`)
	assert.Equal(t, []sysctlSetting{
		{key: "net.ipv4.ip_forward", value: "1"},
		{key: "kernel.missing", value: "5", ignoreErrors: true},
		{key: "vm.swappiness", value: "10"},
		{key: "net/ipv4/conf/eth0.1/rp_filter", value: "2"},
	}, got)
}

func TestSysctlPath(t *testing.T) {
	tests := []struct {
		key    string
		want   string
		wantOK bool
	}{
		{key: "fs.protected_hardlinks", want: "fs/protected_hardlinks", wantOK: true},
		{key: "net/ipv4/conf/eth0.1/rp_filter", want: "net/ipv4/conf/eth0.1/rp_filter", wantOK: true},
		{key: "/kernel/pid_max", want: "kernel/pid_max", wantOK: true},
		{key: "../etc/passwd", wantOK: false},
		{key: "kernel..x", wantOK: false},
		{key: "kernel.*", wantOK: false},
		{key: "", wantOK: false},
	}
	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			got, ok := sysctlPath(tt.key)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestSysctlFiles(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "usr/lib/sysctl.d/50-default.conf"), "")
	writeTestFile(t, filepath.Join(root, "usr/lib/sysctl.d/10-early.conf"), "")
	writeTestFile(t, filepath.Join(root, "etc/sysctl.d/50-default.conf"), "")
	writeTestFile(t, filepath.Join(root, "etc/sysctl.d/README"), "")
	writeTestFile(t, filepath.Join(root, "run/sysctl.d/99-run.conf"), "")
	writeTestFile(t, filepath.Join(root, "etc/sysctl.conf"), "")

	assert.Equal(t, []string{
		filepath.Join(root, "usr/lib/sysctl.d/10-early.conf"),
		filepath.Join(root, "etc/sysctl.d/50-default.conf"), // Masks the /usr/lib file.
		filepath.Join(root, "run/sysctl.d/99-run.conf"),
		filepath.Join(root, "etc/sysctl.conf"),
	}, sysctlFiles(root))
}

func TestApplySysctls(t *testing.T) {
	root, procSys := t.TempDir(), t.TempDir()
	for _, s := range defaultSysctls() {
		rel, ok := sysctlPath(s.key)
		require.True(t, ok)
		writeTestFile(t, filepath.Join(procSys, rel), "0\n")
	}
	// A larger current value must not be lowered.
	writeTestFile(t, filepath.Join(procSys, "fs/inotify/max_user_watches"), "1000000\n")
	writeTestFile(t, filepath.Join(procSys, "vm/swappiness"), "60\n")
	// A directory instead of a parameter file makes the write fail with another error.
	require.NoError(t, os.MkdirAll(filepath.Join(procSys, "kernel/broken"), 0o755))
	writeTestFile(t, filepath.Join(root, "etc/sysctl.d/90-image.conf"),
		"vm.swappiness = 10\nfs.protected_fifos = 2\n-kernel.ignored = 1\nkernel.missing = 1\nkernel.broken = 1\n")

	warnings := applySysctls(root, procSys)

	read := func(rel string) string {
		data, err := os.ReadFile(filepath.Join(procSys, rel))
		require.NoError(t, err)
		return strings.TrimSpace(string(data))
	}
	assert.Equal(t, "1", read("fs/protected_hardlinks"))
	assert.Equal(t, "2", read("fs/protected_fifos"), "image files override defaults")
	assert.Equal(t, "0 2147483647", read("net/ipv4/ping_group_range"))
	assert.Equal(t, "1000000", read("fs/inotify/max_user_watches"))
	assert.Equal(t, "10", read("vm/swappiness"), "image files override the zram default")
	assert.Equal(t, "0", read("vm/page-cluster"))
	require.Len(t, warnings, 1, "keys missing in the kernel are ignored for image files, other errors are reported")
	assert.Contains(t, warnings[0], "kernel.broken")
	assert.Equal(t, 1, strings.Count(warnings[0], "kernel/broken"), "the path is named once")
}

func TestApplySysctlsReportsMissingDefaults(t *testing.T) {
	// kastl's own defaults are expected to exist, so a missing one is reported.
	warnings := applySysctls(t.TempDir(), t.TempDir())
	assert.Len(t, warnings, maxSysctlWarnings+1, "all defaults are missing: capped plus a summary")
}

func TestSummarizeSysctlErrors(t *testing.T) {
	errs := []string{"a", "b", "c", "d", "e", "f", "g"}
	got := summarizeSysctlErrors(errs)
	assert.Equal(t, []string{"a", "b", "c", "d", "e", "sysctl: 2 more errors"}, got)
	assert.Equal(t, []string{"a"}, summarizeSysctlErrors([]string{"a"}))
}

func TestSetupTmpfiles(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "etc"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "run"), 0o755))
	// An existing /var/run directory is left alone.
	require.NoError(t, os.MkdirAll(filepath.Join(root, "var/run"), 0o755))

	assert.Empty(t, setupTmpfiles(root, os.Getgid()))

	link, err := os.Readlink(filepath.Join(root, "etc/mtab"))
	require.NoError(t, err)
	assert.Equal(t, "../proc/self/mounts", link)

	link, err = os.Readlink(filepath.Join(root, "var/lock"))
	require.NoError(t, err)
	assert.Equal(t, "../run/lock", link)

	info, err := os.Lstat(filepath.Join(root, "var/run"))
	require.NoError(t, err)
	assert.True(t, info.IsDir())

	info, err = os.Stat(filepath.Join(root, "var/tmp"))
	require.NoError(t, err)
	assert.Equal(t, os.ModeDir|os.ModeSticky|0o777, info.Mode())

	info, err = os.Stat(filepath.Join(root, "run/utmp"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o664), info.Mode().Perm())
	assert.DirExists(t, filepath.Join(root, "var/log"))
	assert.DirExists(t, filepath.Join(root, "run/lock"))

	// Idempotent.
	assert.Empty(t, setupTmpfiles(root, os.Getgid()))
}

func TestWriteMachineID(t *testing.T) {
	const hostID = "0123456789abcdef0123456789abcdef"
	tests := []struct {
		name     string
		existing string
		id       string
		want     string
	}{
		{name: "host id replaces baked-in id", existing: "ffffffffffffffffffffffffffffffff\n", id: hostID, want: hostID},
		{name: "valid existing id kept without host id", existing: "ffffffffffffffffffffffffffffffff\n", want: "ffffffffffffffffffffffffffffffff"},
		{name: "empty existing id regenerated"},
		{name: "invalid host id ignored", existing: "uninitialized\n", id: "../x"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "etc/machine-id")
			writeTestFile(t, path, tt.existing)
			require.NoError(t, os.Chmod(path, 0o444))

			require.NoError(t, writeMachineID(root, tt.id))

			data, err := os.ReadFile(path)
			require.NoError(t, err)
			got := strings.TrimSpace(string(data))
			assert.Regexp(t, machineIDRe, got)
			if tt.want != "" {
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func TestSetTimezone(t *testing.T) {
	hostData := []byte("TZif2 host zone")
	tests := []struct {
		name      string
		tz        string
		data      []byte
		wantLink  string
		wantFile  string
		wantErr   string
		untouched bool
	}{
		{name: "zone in the image", tz: "Europe/Vienna", data: hostData, wantLink: "/usr/share/zoneinfo/Europe/Vienna"},
		{name: "zone missing, host data", tz: "Europe/Berlin", data: hostData, wantFile: string(hostData)},
		{name: "zone missing, no host data", tz: "Europe/Berlin", wantErr: "install tzdata"},
		{name: "zone missing, invalid host data", tz: "Europe/Berlin", data: []byte("nope"), wantErr: "install tzdata"},
		{name: "directory, not a zone file", tz: "Europe", data: hostData, wantErr: "not a zoneinfo file"},
		{name: "invalid name", tz: "../etc/passwd", data: hostData, wantErr: "invalid time zone"},
		{name: "empty keeps the image setting", tz: "", untouched: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			writeTestFile(t, filepath.Join(root, "usr/share/zoneinfo/Europe/Vienna"), "TZif")
			writeTestFile(t, filepath.Join(root, "etc/localtime"), "old")
			localtime := filepath.Join(root, "etc/localtime")

			err := setTimezone(root, tt.tz, tt.data)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			if tt.untouched {
				data, err := os.ReadFile(localtime)
				require.NoError(t, err)
				assert.Equal(t, "old", string(data))
				return
			}

			if tt.wantLink != "" {
				link, err := os.Readlink(localtime)
				require.NoError(t, err)
				assert.Equal(t, tt.wantLink, link)
			} else {
				info, err := os.Lstat(localtime)
				require.NoError(t, err)
				assert.True(t, info.Mode().IsRegular(), "host data is written as a regular file")
				data, err := os.ReadFile(localtime)
				require.NoError(t, err)
				assert.Equal(t, tt.wantFile, string(data))
			}
			data, err := os.ReadFile(filepath.Join(root, "etc/timezone"))
			require.NoError(t, err)
			assert.Equal(t, tt.tz+"\n", string(data))
		})
	}
}

func TestValidTimezone(t *testing.T) {
	tests := []struct {
		tz   string
		want bool
	}{
		{tz: "UTC", want: true},
		{tz: "Europe/Vienna", want: true},
		{tz: "Etc/GMT+1", want: true},
		{tz: "America/Argentina/Buenos_Aires", want: true},
		{tz: "../etc/passwd", want: false},
		{tz: "/etc/passwd", want: false},
		{tz: "Europe//Vienna", want: false},
		{tz: "Europe/Vienna ", want: false},
		{tz: "", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.tz, func(t *testing.T) {
			assert.Equal(t, tt.want, validTimezone(tt.tz))
		})
	}
}

func TestParseEnvironmentFile(t *testing.T) {
	got := parseEnvironmentFile(`
# comment
PATH="/usr/local/bin:/usr/bin"
EDITOR='vim'
export LANG=de_AT.UTF-8
PLAIN=value with spaces
1BAD=x
NOEQUALS
`)
	assert.Equal(t, []string{
		"PATH=/usr/local/bin:/usr/bin",
		"EDITOR=vim",
		"LANG=de_AT.UTF-8",
		"PLAIN=value with spaces",
	}, got)
}

func TestSessionEnv(t *testing.T) {
	tests := []struct {
		name   string
		etcEnv []string
		seed   []string
		want   []string
	}{
		{
			name:   "seed overrides /etc/environment",
			etcEnv: []string{"EDITOR=nano", "PAGER=less"},
			seed:   []string{"EDITOR=vim"},
			want:   []string{"EDITOR=vim", "PAGER=less", "LANG=C.UTF-8", "XDG_RUNTIME_DIR=/run/user/1000"},
		},
		{
			name:   "LANG from /etc/environment kept",
			etcEnv: []string{"LANG=de_AT.UTF-8"},
			want:   []string{"LANG=de_AT.UTF-8", "XDG_RUNTIME_DIR=/run/user/1000"},
		},
		{
			name: "XDG_RUNTIME_DIR is always ours",
			seed: []string{"XDG_RUNTIME_DIR=/tmp/x", "LANG=en_US.UTF-8"},
			want: []string{"XDG_RUNTIME_DIR=/run/user/1000", "LANG=en_US.UTF-8"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, sessionEnv(tt.etcEnv, tt.seed, "/run/user/1000"))
		})
	}
}

func TestEnsureRuntimeDir(t *testing.T) {
	base := filepath.Join(t.TempDir(), "run", "user")
	uid, gid := os.Getuid(), os.Getgid()

	require.NoError(t, ensureRuntimeDir(base, uid, gid))
	require.NoError(t, ensureRuntimeDir(base, uid, gid), "idempotent")

	info, err := os.Stat(filepath.Join(base, runtimeDirName(uid)))
	require.NoError(t, err)
	assert.Equal(t, os.ModeDir|0o700, info.Mode())
}

// runtimeDirName returns the base name of the runtime directory of uid.
func runtimeDirName(uid int) string {
	return filepath.Base(runtimeDir(uid))
}

func TestSetupCgroups(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "cgroup.controllers"), "cpu memory pids\n")
	writeTestFile(t, filepath.Join(root, "cgroup.subtree_control"), "")
	// The kernel creates these files in new cgroups; pre-create them for the fake tree.
	for _, dir := range []string{userCgroup, filepath.Join(userCgroup, sessionCgroup)} {
		writeTestFile(t, filepath.Join(root, dir, "cgroup.controllers"), "cpu memory pids\n")
		for _, name := range delegatedFiles() {
			writeTestFile(t, filepath.Join(root, dir, name), "")
		}
	}

	f, err := setupCgroups(root, os.Getuid(), os.Getgid())
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, f.Close())
	})
	assert.Equal(t, filepath.Join(root, userCgroup, sessionCgroup), f.Name())

	// Regular files are overwritten in place by each write; the last controller comes first.
	data, err := os.ReadFile(filepath.Join(root, userCgroup, "cgroup.subtree_control"))
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(data), "+pids"), "got %q", data)
}

func TestSetupCgroupsWithoutCgroupFS(t *testing.T) {
	_, err := setupCgroups(t.TempDir(), os.Getuid(), os.Getgid())
	assert.Error(t, err)
}

func TestParseSyslog(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  syslogMessage
	}{
		{name: "with priority", input: "<30>Dec  3 10:00:00 sshd[1]: hello\n", want: syslogMessage{facility: 3, severity: 6, text: "Dec  3 10:00:00 sshd[1]: hello"}},
		{name: "error severity", input: "<11>boom", want: syslogMessage{facility: 1, severity: 3, text: "boom"}},
		{name: "no priority", input: "plain", want: syslogMessage{facility: 1, severity: 5, text: "plain"}},
		{name: "invalid priority", input: "<999>x", want: syslogMessage{facility: 1, severity: 5, text: "<999>x"}},
		{name: "unterminated", input: "<12", want: syslogMessage{facility: 1, severity: 5, text: "<12"}},
		{name: "nul terminated", input: "<14>msg\x00", want: syslogMessage{facility: 1, severity: 6, text: "msg"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, parseSyslog([]byte(tt.input)))
		})
	}
}

func TestSyslogLevel(t *testing.T) {
	assert.Equal(t, slog.LevelError, syslogMessage{severity: 0}.level())
	assert.Equal(t, slog.LevelError, syslogMessage{severity: 3}.level())
	assert.Equal(t, slog.LevelWarn, syslogMessage{severity: 4}.level())
	assert.Equal(t, slog.LevelInfo, syslogMessage{severity: 6}.level())
	assert.Equal(t, slog.LevelDebug, syslogMessage{severity: 7}.level())
}

func TestTokenBucket(t *testing.T) {
	start := time.Unix(1000, 0)
	b := newTokenBucket(10, 3, start)

	for range 3 {
		assert.True(t, b.allow(start))
	}
	assert.False(t, b.allow(start), "burst exhausted")
	assert.True(t, b.allow(start.Add(100*time.Millisecond)), "one token refilled")
	assert.False(t, b.allow(start.Add(100*time.Millisecond)))

	later := start.Add(time.Hour)
	for range 3 {
		assert.True(t, b.allow(later))
	}
	assert.False(t, b.allow(later), "refill is capped at burst")
}

func TestStartSyslog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	require.NoError(t, startSyslog(logger, path))
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o666), info.Mode().Perm())
	assert.NotZero(t, info.Mode()&os.ModeSocket)
}

func TestFsckResult(t *testing.T) {
	tests := []struct {
		code        int
		wantInfo    bool
		wantWarning []string
		notWarning  []string
	}{
		{code: 0},
		{code: 1, wantInfo: true},
		{code: 2, wantWarning: []string{"reboot"}},
		{code: 3, wantWarning: []string{"reboot"}},
		{code: 4, wantWarning: []string{"uncorrected", "exit code 4", "do this"}},
		{code: 6, wantWarning: []string{"uncorrected", "exit code 6", "do this"}},
		{code: 8, wantWarning: []string{"e2fsck failed", "operational error", "exit code 8"}, notWarning: []string{"uncorrected", "do this", "corrected"}},
		{code: 9, wantWarning: []string{"e2fsck failed", "operational error", "some errors were corrected", "exit code 9"}, notWarning: []string{"uncorrected", "do this"}},
		{code: 10, wantWarning: []string{"e2fsck failed", "some errors were corrected", "exit code 10"}, notWarning: []string{"uncorrected"}},
		{code: 12, wantWarning: []string{"e2fsck failed", "operational error", "uncorrected errors remain, do this", "exit code 12"}, notWarning: []string{"were corrected"}},
		{code: 15, wantWarning: []string{"e2fsck failed", "some errors were corrected", "uncorrected errors remain, do this", "exit code 15"}},
		{code: 16, wantWarning: []string{"e2fsck failed", "usage", "exit code 16"}, notWarning: []string{"uncorrected", "do this"}},
		{code: 32, wantWarning: []string{"e2fsck failed", "cancelled", "exit code 32"}, notWarning: []string{"uncorrected", "do this"}},
		{code: 128, wantWarning: []string{"e2fsck failed", "library", "exit code 128"}, notWarning: []string{"uncorrected", "do this"}},
		{code: 40, wantWarning: []string{"operational error, cancelled", "exit code 40"}},
		{code: 64, wantWarning: []string{"unexpected exit code 64"}},
	}
	for _, tt := range tests {
		t.Run(strconv.Itoa(tt.code), func(t *testing.T) {
			info, warning := fsckResult(tt.code, "do this")
			assert.Equal(t, tt.wantInfo, info != "")
			for _, unwanted := range tt.notWarning {
				assert.NotContains(t, warning, unwanted)
			}
			if len(tt.wantWarning) == 0 {
				assert.Empty(t, warning)
				return
			}
			for _, want := range tt.wantWarning {
				assert.Contains(t, warning, want)
			}
		})
	}
}

func TestRootFsckError(t *testing.T) {
	tests := []struct {
		code int
		// want are substrings of the error; empty means the boot continues.
		want []string
	}{
		{code: 0},
		{code: 1},
		{code: 2, want: []string{"repaired the mounted root disk /dev/vda (exit code 2)", "start it again"}},
		{code: 3, want: []string{"repaired the mounted root disk", "start it again"}},
		{code: 4, want: []string{"could not correct (exit code 4)", "kastl restart --rebuild"}},
		{code: 5, want: []string{"could not correct", "kastl restart --rebuild"}},
		{code: 6, want: []string{"but errors remain (exit code 6)", "kastl restart --rebuild"}},
		{code: 7, want: []string{"but errors remain", "kastl restart --rebuild"}},
		{code: 8},
		{code: 9, want: []string{"changed the mounted root disk", "operational error", "kastl restart --rebuild"}},
		{code: 10, want: []string{"repaired the mounted root disk", "operational error", "start it again"}},
		{code: 11, want: []string{"repaired the mounted root disk", "operational error"}},
		{code: 12, want: []string{"could not correct", "operational error", "kastl restart --rebuild"}},
		{code: 13, want: []string{"could not correct", "operational error"}},
		{code: 14, want: []string{"but errors remain", "operational error", "kastl restart --rebuild"}},
		{code: 15, want: []string{"but errors remain", "operational error"}},
		{code: 16},
		{code: 17, want: []string{"changed the mounted root disk", "usage"}},
		{code: 32},
		{code: 33, want: []string{"changed the mounted root disk", "cancelled"}},
		{code: 34, want: []string{"repaired the mounted root disk", "cancelled", "start it again"}},
		{code: 36, want: []string{"could not correct", "cancelled"}},
		{code: 40},
		{code: 128},
		{code: 129, want: []string{"changed the mounted root disk", "library"}},
		{code: 132, want: []string{"could not correct", "library"}},
		{code: 64},
	}
	for _, tt := range tests {
		t.Run(strconv.Itoa(tt.code), func(t *testing.T) {
			err := rootFsckError("/dev/vda", tt.code)
			if len(tt.want) == 0 {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, want := range tt.want {
				assert.Contains(t, err.Error(), want)
			}
		})
	}
}

func TestClockCorrection(t *testing.T) {
	guest := time.Unix(1000, 0)
	tests := []struct {
		name   string
		host   time.Time
		needed bool
	}{
		{name: "in sync", host: guest.Add(50 * time.Millisecond)},
		{name: "guest behind after host suspend", host: guest.Add(2 * time.Hour), needed: true},
		{name: "guest ahead", host: guest.Add(-time.Second), needed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			offset, needed := clockCorrection(tt.host, guest)
			assert.Equal(t, tt.needed, needed)
			assert.Equal(t, tt.host.Sub(guest), offset)
		})
	}
}

func TestTimeHandler(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tests := []struct {
		name     string
		body     string
		setErr   error
		wantCode int
		wantTime time.Time
	}{
		{name: "valid", body: `{"unixNano":1700000000000000000}`, wantCode: http.StatusNoContent, wantTime: time.Unix(0, 1700000000000000000)},
		{name: "malformed", body: `{`, wantCode: http.StatusBadRequest},
		{name: "zero", body: `{"unixNano":0}`, wantCode: http.StatusBadRequest},
		{name: "too large", body: `{"unixNano":1,"pad":"` + strings.Repeat("x", 2048) + `"}`, wantCode: http.StatusBadRequest},
		{name: "set fails", body: `{"unixNano":1}`, setErr: errors.New("eperm"), wantCode: http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got time.Time
			handler := timeHandler(logger, func(host time.Time) error {
				got = host
				return tt.setErr
			})

			rec := httptest.NewRecorder()
			handler(rec, httptest.NewRequest(http.MethodPost, "/v1/time", strings.NewReader(tt.body)))

			assert.Equal(t, tt.wantCode, rec.Code)
			if !tt.wantTime.IsZero() {
				assert.True(t, tt.wantTime.Equal(got))
			}
		})
	}
}

func TestUserCommandEnv(t *testing.T) {
	u := &guestUser{Name: "dev", UID: 1000, GID: 1000, Home: "/home/dev"}
	got := userCommandEnv(u, []string{"PATH=/custom/bin", "LANG=C.UTF-8"})
	assert.Equal(t, []string{
		"PATH=" + systemPath,
		"HOME=/home/dev",
		"USER=dev",
		"LOGNAME=dev",
		"XDG_RUNTIME_DIR=/run/user/1000",
		"PATH=/custom/bin", // Later entries win in os/exec.
		"LANG=C.UTF-8",
	}, got)
}

func TestLookPath(t *testing.T) {
	dir1, dir2 := t.TempDir(), t.TempDir()
	writeTestFile(t, filepath.Join(dir1, "podman"), "")
	writeTestFile(t, filepath.Join(dir2, "podman"), "#!/bin/sh\n")
	require.NoError(t, os.Chmod(filepath.Join(dir2, "podman"), 0o755))

	assert.Equal(t, filepath.Join(dir2, "podman"), lookPath("podman", dir1+":"+dir2), "skips non-executable")
	assert.Empty(t, lookPath("missing", dir1+":"+dir2))
}

func TestWarningList(t *testing.T) {
	var w warningList
	w.add("a %d", 1)
	w.addAll([]string{"b", "c"})

	snapshot := w.snapshot()
	w.add("d")
	assert.Equal(t, []string{"a 1", "b", "c"}, snapshot, "snapshot is a copy")
	assert.Len(t, w.snapshot(), 4)
}
