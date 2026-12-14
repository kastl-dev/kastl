package agent

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRenderEnvProfile(t *testing.T) {
	got := renderEnvProfile([]string{
		"PATH=/usr/local/go/bin:/usr/bin",
		"MSG=it's fine",
		"1BAD=x",
		"NOEQUALS",
	})
	assert.Contains(t, got, "export PATH=/usr/local/go/bin:/usr/bin\n")
	assert.Contains(t, got, `export MSG='it'\''s fine'`+"\n")
	assert.NotContains(t, got, "1BAD")
	assert.NotContains(t, got, "NOEQUALS")
}

func TestValidEnvKey(t *testing.T) {
	tests := []struct {
		key  string
		want bool
	}{
		{key: "PATH", want: true},
		{key: "_x1", want: true},
		{key: "1A", want: false},
		{key: "A-B", want: false},
		{key: "", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			assert.Equal(t, tt.want, validEnvKey(tt.key))
		})
	}
}

func TestUnlockShadow(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		want        string
		wantChanged bool
	}{
		{
			name:        "locked user",
			input:       "root:*:1::::::\ndev:!:19000:0:99999:7:::\n",
			want:        "root:*:1::::::\ndev:*:19000:0:99999:7:::\n",
			wantChanged: true,
		},
		{
			name:        "locked with hash",
			input:       "dev:!$6$abc:1::::::",
			want:        "dev:*:1::::::",
			wantChanged: true,
		},
		{
			name:  "already unlocked",
			input: "dev:*:1::::::",
			want:  "dev:*:1::::::",
		},
		{
			name:  "other user locked",
			input: "devx:!:1::::::",
			want:  "devx:!:1::::::",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, changed := unlockShadow(tt.input, "dev")
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantChanged, changed)
		})
	}
}

func TestRenderSSHDConfig(t *testing.T) {
	tests := []struct {
		name     string
		user     string
		env      []string
		contains []string
		excludes []string
	}{
		{
			name:     "regular user",
			user:     "dev",
			env:      []string{"PATH=/a:/b", "BAD=a\nb", `Q="x\"`},
			contains: []string{"AllowUsers dev\n", "PermitRootLogin no\n", "ListenAddress 127.0.0.1\n", `SetEnv "PATH=/a:/b" "Q=\"x\\\""`},
			excludes: []string{"BAD"},
		},
		{
			name:     "root user without env",
			user:     "root",
			contains: []string{"PermitRootLogin prohibit-password\n"},
			excludes: []string{"SetEnv"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := renderSSHDConfig(tt.user, "/k", "/a", tt.env)
			for _, c := range tt.contains {
				assert.Contains(t, got, c)
			}
			for _, e := range tt.excludes {
				assert.NotContains(t, got, e)
			}
		})
	}
}

func TestCopyTree(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(src, "dev", ".config"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(src, "dev", ".profile"), []byte("x"), 0o640))
	require.NoError(t, os.Chmod(filepath.Join(src, "dev", ".profile"), 0o640)) // Independent of umask.
	require.NoError(t, os.Symlink(".profile", filepath.Join(src, "dev", "link")))

	require.NoError(t, copyTree(src, dst))

	data, err := os.ReadFile(filepath.Join(dst, "dev", ".profile"))
	require.NoError(t, err)
	assert.Equal(t, "x", string(data))

	info, err := os.Stat(filepath.Join(dst, "dev", ".profile"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o640), info.Mode().Perm())

	link, err := os.Readlink(filepath.Join(dst, "dev", "link"))
	require.NoError(t, err)
	assert.Equal(t, ".profile", link)

	assert.DirExists(t, filepath.Join(dst, "dev", ".config"))
}

func TestCopyTreeMissingSource(t *testing.T) {
	assert.NoError(t, copyTree(filepath.Join(t.TempDir(), "missing"), t.TempDir()))
}

func TestNormalizeSerial(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{name: "nul padded", input: "kastl-seed\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\n", want: "kastl-seed"},
		{name: "space padded", input: "kastl-data          \n", want: "kastl-data"},
		{name: "plain", input: "kastl-root", want: "kastl-root"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, normalizeSerial([]byte(tt.input)))
		})
	}
}

func TestRenderPodmanConf(t *testing.T) {
	got := renderPodmanConf()
	for _, want := range []string{
		`firewall_driver = "nftables"`,
		`cgroup_manager = "cgroupfs"`,
		`events_logger = "file"`,
		`log_driver = "k8s-file"`,
		"[engine]",
		"[containers]",
	} {
		assert.Contains(t, got, want)
	}
}

func TestRenderSSHDConfigWithRealSSHD(t *testing.T) {
	sshd, err := exec.LookPath("sshd")
	if err != nil {
		sshd = "/usr/sbin/sshd"
		_, err = os.Stat(sshd)
	}
	if err != nil {
		t.Skip("sshd not installed")
	}
	dir := t.TempDir()
	hostKey := filepath.Join(dir, "hk")
	out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", hostKey).CombinedOutput()
	require.NoError(t, err, "%s", out)

	env := []string{`A=a\`, `B=x\\y`, `C=say "hi"`, `D=it's`, "E=sp ace#x", `F=\"`}
	config := filepath.Join(dir, "sshd_config")
	require.NoError(t, os.WriteFile(config, []byte(renderSSHDConfig("dev", hostKey, "/a", env)), 0o600))

	out, err = exec.Command(sshd, "-T", "-f", config).CombinedOutput()
	require.NoError(t, err, "sshd refuses the config: %s", out)
	// sshd -T prints one line per variable, values unquoted: they arrive unchanged.
	for _, kv := range env {
		assert.Contains(t, string(out), "\nsetenv "+kv+"\n")
	}
}

func TestBudgetWait(t *testing.T) {
	now := time.Unix(1000, 0)
	tests := []struct {
		name     string
		deadline time.Time
		limit    time.Duration
		reserve  time.Duration
		want     time.Duration
	}{
		{name: "limit", deadline: now.Add(22 * time.Second), limit: 10 * time.Second, reserve: 9 * time.Second, want: 10 * time.Second},
		{name: "reserve", deadline: now.Add(12 * time.Second), limit: 10 * time.Second, reserve: 9 * time.Second, want: 3 * time.Second},
		{name: "used up", deadline: now.Add(5 * time.Second), limit: 10 * time.Second, reserve: 9 * time.Second, want: 0},
		{name: "past", deadline: now.Add(-time.Second), limit: 10 * time.Second, want: 0},
		{name: "no reserve", deadline: now.Add(time.Second), limit: 2 * time.Second, want: time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, budgetWait(now, tt.deadline, tt.limit, tt.reserve))
		})
	}
}

func TestShutdownBudget(t *testing.T) {
	steps := containerStopTimeout + sshdStopTimeout + processStopTimeout + killWaitTimeout
	assert.LessOrEqual(t, steps, shutdownBudget, "all steps fit into the budget")
	assert.GreaterOrEqual(t, daemonShutdownTimeout-shutdownBudget, 8*time.Second, "the final sync keeps its reserve")
	assert.Less(t, containerStopGrace*time.Second, containerStopTimeout, "podman kills containers before the agent gives up")
}
