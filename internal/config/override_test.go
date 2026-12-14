package config

import (
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseOverride(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    *Override
		wantErr string
	}{
		{name: "empty", input: "", want: &Override{}},
		{name: "template", input: OverrideTemplate, want: &Override{}},
		{
			name:  "all fields",
			input: "vm:\n  cpus: 8\n  memory: 16G\n  rootDisk: 40G\n  dataDisk: 100G\nssh:\n  port: 2299\nnetwork:\n  forwardPorts: [3000]\nenv:\n  A: b\n",
			want: &Override{
				VM:      OverrideVM{CPUs: 8, Memory: "16G", RootDisk: "40G", DataDisk: "100G"},
				SSH:     OverrideSSH{Port: 2299},
				Network: OverrideNetwork{ForwardPorts: []int{3000}},
				Env:     map[string]string{"A": "b"},
			},
		},
		{name: "project setting", input: "build:\n  context: ..\n", wantErr: "field build not found"},
		{name: "mount with relative source", input: "mounts:\n  - source: data\n    target: /data\n", wantErr: "must be an absolute path"},
		{name: "mount of the host root", input: "mounts:\n  - source: /\n    target: /data\n", wantErr: "host root"},
		{name: "mount with reserved target", input: "mounts:\n  - source: /srv/data\n    target: /etc/x\n", wantErr: "reserved guest path /etc"},
		{name: "mount with duplicate target", input: "mounts:\n  - {source: /a, target: /data}\n  - {source: /b, target: /data/}\n", wantErr: `override mounts[1].target: duplicate target "/data" (also used by override mounts[0])`},
		{name: "mount cannot set host", input: "mounts:\n  - {source: /a, target: /data, host: false}\n", wantErr: "field host not found"},
		{name: "negative cpus", input: "vm:\n  cpus: -1\n", wantErr: "vm.cpus"},
		{name: "invalid size", input: "vm:\n  memory: lots\n", wantErr: "vm.memory"},
		{name: "invalid env key", input: "env:\n  \"A B\": x\n", wantErr: `env: invalid variable name "A B"`},
		{name: "env value with NUL", input: "env:\n  A: \"x\\0y\"\n", wantErr: "NUL"},
		{name: "unknown key is neutralized", input: "\"\\e]52;c;x\\a\": 1\n", wantErr: "␛]52;c;x␇"},
		{
			name:  "allow private destinations",
			input: "network:\n  allowPrivate: [100.64.12.34, 192.168.1.7/24, \"fd00::/64\"]\n",
			want:  &Override{Network: OverrideNetwork{AllowPrivate: []string{"100.64.12.34", "192.168.1.7/24", "fd00::/64"}}},
		},
		{name: "allow private: invalid entry", input: "network:\n  allowPrivate: [git_intern]\n", wantErr: `network.allowPrivate[0]: "git_intern" is neither an IP address, a CIDR prefix nor a host name`},
		{
			name:  "allow private: host names",
			input: "network:\n  allowPrivate: [Git.Intern, gitserver, git.intern., 10.0.0.1]\n",
			want:  &Override{Network: OverrideNetwork{AllowPrivate: []string{"Git.Intern", "gitserver", "git.intern.", "10.0.0.1"}}},
		},
		{name: "allow private: two trailing dots", input: "network:\n  allowPrivate: [git.intern..]\n", wantErr: "neither an IP address"},
		{name: "allow private: wildcard", input: "network:\n  allowPrivate: [\"*.intern\"]\n", wantErr: "neither an IP address, a CIDR prefix nor a host name"},
		{name: "allow private: mistyped IPv4", input: "network:\n  allowPrivate: [10.0.0.300]\n", wantErr: "neither an IP address"},
		{name: "allow private: label with hyphen at the end", input: "network:\n  allowPrivate: [git-.intern]\n", wantErr: "neither an IP address"},
		{
			name:  "allow private: public and IPv4-mapped addresses",
			input: "network:\n  allowPrivate: [\"2a02:8070:1:2::/64\", \"::ffff:10.1.2.3\"]\n",
			want:  &Override{Network: OverrideNetwork{AllowPrivate: []string{"2a02:8070:1:2::/64", "::ffff:10.1.2.3"}}},
		},
		{name: "allow private: IPv4-mapped too wide", input: "network:\n  allowPrivate: [\"::ffff:0:0/90\"]\n", wantErr: "not an IPv4-mapped prefix"},
		{name: "allow private: too wide", input: "network:\n  allowPrivate: [10.0.0.0/7]\n", wantErr: "too wide (at most /8)"},
		{name: "allow private: too wide IPv6", input: "network:\n  allowPrivate: [\"fc00::/7\"]\n", wantErr: "too wide (at most /16)"},
		{name: "allow private: zone", input: "network:\n  allowPrivate: [\"fe80::1%eth0\"]\n", wantErr: "zones are not supported"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseOverride([]byte(tt.input))
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestOverrideApply(t *testing.T) {
	repo, err := Parse([]byte("name: proj\nvm:\n  cpus: 2\nnetwork:\n  forwardPorts: [8080]\nenv:\n  A: repo\n  B: repo\n"))
	require.NoError(t, err)

	tests := []struct {
		name     string
		override Override
		check    func(t *testing.T, cfg *Config)
		wantErr  string
	}{
		{
			name:     "resources",
			override: Override{VM: OverrideVM{CPUs: 8, Memory: "16G"}},
			check: func(t *testing.T, cfg *Config) {
				assert.Equal(t, 8, cfg.VM.CPUs)
				assert.Equal(t, "16G", cfg.VM.Memory)
				assert.Equal(t, DefaultDataDisk, cfg.VM.DataDisk, "unset fields keep the project value")
			},
		},
		{
			name:     "ports and env are merged",
			override: Override{Network: OverrideNetwork{ForwardPorts: []int{8080, 3000}}, Env: map[string]string{"B": "local", "C": "local"}},
			check: func(t *testing.T, cfg *Config) {
				assert.Equal(t, Ports{8080, 3000}, cfg.Network.ForwardPorts, "existing ports are not duplicated")
				assert.Equal(t, map[string]string{"A": "repo", "B": "local", "C": "local"}, cfg.Env)
			},
		},
		{
			name:     "ssh port",
			override: Override{SSH: OverrideSSH{Port: 2299}},
			check: func(t *testing.T, cfg *Config) {
				assert.Equal(t, 2299, cfg.SSH.Port)
			},
		},
		{name: "conflicting port", override: Override{Network: OverrideNetwork{ForwardPorts: []int{GuestSSHPort}}}, wantErr: "guest sshd"},
		{name: "ssh port used by a forward", override: Override{SSH: OverrideSSH{Port: 8080}}, wantErr: "conflicts with ssh.port"},
		{
			name:     "allow private",
			override: Override{Network: OverrideNetwork{AllowPrivate: []string{"100.64.12.34", "Git.Intern", "192.168.1.7/24", "::ffff:10.1.2.3", "git.intern."}}},
			check: func(t *testing.T, cfg *Config) {
				assert.Equal(t, []netip.Prefix{netip.MustParsePrefix("100.64.12.34/32"), netip.MustParsePrefix("192.168.1.0/24"), netip.MustParsePrefix("10.1.2.3/32")}, cfg.Network.AllowPrivate)
				assert.Equal(t, []string{"git.intern"}, cfg.Network.AllowHosts, "lower case, without trailing dot and duplicates")
			},
		},
		{name: "allow private: invalid", override: Override{Network: OverrideNetwork{AllowPrivate: []string{"10.0.0.0/7"}}}, wantErr: "too wide"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.override.Apply(repo)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			tt.check(t, got)
		})
	}

	// The repository config is never modified.
	assert.Equal(t, 2, repo.VM.CPUs)
	assert.Equal(t, Ports{8080}, repo.Network.ForwardPorts)
	assert.Equal(t, map[string]string{"A": "repo", "B": "repo"}, repo.Env)
}

func TestOverrideSummary(t *testing.T) {
	o := Override{
		VM:      OverrideVM{CPUs: 8, Memory: "16G", DataDisk: "100G"},
		SSH:     OverrideSSH{Port: 2299},
		Network: OverrideNetwork{ForwardPorts: []int{3000, 3001}, AllowPrivate: []string{"100.64.12.34"}},
		Env:     map[string]string{"Z": "1", "A": "2"},
	}
	assert.Equal(t, []string{"cpus 8", "memory 16G", "dataDisk 100G", "ssh port 2299", "+ports 3000-3001", "+allowPrivate 100.64.12.34", "+env A, Z"}, o.Summary())
	assert.Empty(t, (&Override{}).Summary())
}

func TestLoadEffective(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	ws := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(ws, Dir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, File), []byte("name: proj\n"), 0o644))
	overridePath := filepath.Join(configHome, "kastl/vms/proj-2.yaml")
	writeOverride := func(content string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(overridePath), 0o700))
		require.NoError(t, os.WriteFile(overridePath, []byte(content), 0o600))
	}

	// No override.
	cfg, override, path, err := LoadEffective(ws, "proj-2")
	require.NoError(t, err)
	assert.Nil(t, override)
	assert.Equal(t, overridePath, path, "the override is per VM ID, not per config name")
	assert.Equal(t, DefaultCPUs, cfg.VM.CPUs)

	// The untouched template sets nothing.
	writeOverride(OverrideTemplate)
	_, override, _, err = LoadEffective(ws, "proj-2")
	require.NoError(t, err)
	assert.Nil(t, override)

	// A valid override applies.
	writeOverride("vm:\n  cpus: 8\n")
	cfg, override, _, err = LoadEffective(ws, "proj-2")
	require.NoError(t, err)
	require.NotNil(t, override)
	assert.Equal(t, 8, cfg.VM.CPUs)

	// An invalid override returns the repository config with the error.
	writeOverride("vm:\n  cpu: 8\n")
	cfg, override, _, err = LoadEffective(ws, "proj-2")
	require.Error(t, err)
	assert.Contains(t, err.Error(), overridePath)
	assert.Nil(t, override)
	require.NotNil(t, cfg)
	assert.Equal(t, DefaultCPUs, cfg.VM.CPUs)

	_, err = OverridePath("../escape")
	assert.Error(t, err, "VM IDs are validated")
}

func TestParseOverrideMounts(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	got, err := ParseOverride([]byte("mounts:\n  - source: ~/datasets/\n    target: /data\n  - source: /srv/cache\n    target: build/cache\n    readonly: false\n"))
	require.NoError(t, err)
	readWrite := false
	assert.Equal(t, []Mount{
		{Source: filepath.Join(home, "datasets"), Target: "/data", Host: true},
		{Source: "/srv/cache", Target: "build/cache", ReadOnly: &readWrite, Host: true},
	}, got.Mounts)
	assert.Equal(t, []string{"+mounts " + filepath.Join(home, "datasets") + ", /srv/cache"}, got.Summary())

	// ~user is not expanded and stays relative.
	_, err = ParseOverride([]byte("mounts:\n  - {source: ~other/x, target: /data}\n"))
	require.ErrorContains(t, err, "must be an absolute path")
}

func TestOverrideApplyMounts(t *testing.T) {
	repo, err := Parse([]byte("name: proj\nmounts:\n  - {source: bin, target: bin}\n"))
	require.NoError(t, err)

	override, err := ParseOverride([]byte("mounts:\n  - {source: /srv/data, target: /data}\n"))
	require.NoError(t, err)
	got, err := override.Apply(repo)
	require.NoError(t, err)
	require.Len(t, got.Mounts, 2)
	assert.False(t, got.Mounts[0].Host, "repository mounts stay relative to the workspace")
	assert.Equal(t, Mount{Source: "/srv/data", Target: "/data", Host: true}, got.Mounts[1])
	assert.Len(t, repo.Mounts, 1, "the repository config is not modified")

	override, err = ParseOverride([]byte("mounts:\n  - {source: /srv/data, target: bin}\n"))
	require.NoError(t, err)
	_, err = override.Apply(repo)
	require.ErrorContains(t, err, `override mounts[0].target: duplicate target "bin" (also used by mounts[0])`)
}

func TestValidHostName(t *testing.T) {
	for _, name := range []string{"gitserver", "git.intern", "a-b.c1", "x.netbird.cloud", "1password.com"} {
		assert.True(t, validHostName(name), name)
	}
	for _, name := range []string{"", "git.", ".git", "a..b", "-a", "a-", "a_b", "*.intern", "1.2.3", "a b", strings.Repeat("a", 64)} {
		assert.False(t, validHostName(name), name)
	}
}

func TestOverrideApplyAllowPrivate(t *testing.T) {
	repo, err := Parse([]byte("name: proj\nnetwork:\n  allowPrivate: [git.example.com, 10.1.2.3]\n"))
	require.NoError(t, err)

	override, err := ParseOverride([]byte("network:\n  allowPrivate: [Git.Example.Com, 10.1.2.3/32, gitserver, 192.168.1.0/24]\n"))
	require.NoError(t, err)
	got, err := override.Apply(repo)
	require.NoError(t, err)
	assert.Equal(t, []netip.Prefix{netip.MustParsePrefix("10.1.2.3/32"), netip.MustParsePrefix("192.168.1.0/24")}, got.Network.AllowPrivate)
	assert.Equal(t, []string{"git.example.com", "gitserver"}, got.Network.AllowHosts, "added to the repository's, without duplicates")
	assert.Equal(t, []string{"git.example.com"}, repo.Network.AllowHosts, "the repository config is not modified")
}

func TestParseAllowPrivateIPv4Translation(t *testing.T) {
	tests := []struct {
		entry   string
		want    string // Parsed prefix.
		wantErr string
	}{
		{entry: "64:ff9b::/96", wantErr: "contains the IPv4 translation range 64:ff9b::/96"},
		{entry: "64::/16", wantErr: "contains the IPv4 translation range 64:ff9b::/96"},
		{entry: "64:ff9b::/32", wantErr: "contains the IPv4 translation range 64:ff9b::/96"},
		{entry: "64:ff9b:1::/48", wantErr: "contains the IPv4 translation range 64:ff9b:1::/48"},
		{entry: "64:ff9b:1::/56", wantErr: "wider than an IPv4 /8 (at most /104)"},
		{entry: "::/16", wantErr: "contains the IPv4 translation range ::ffff:0.0.0.0/96"},
		{entry: "::/80", wantErr: "contains the IPv4 translation range ::ffff:0.0.0.0/96"},
		{entry: "::ffff:0:0/96", wantErr: "too wide (at most /8)"},
		{entry: "64:ff9b::a00:0/100", wantErr: "wider than an IPv4 /8 (at most /104)"},
		{entry: "64:ff9b:1::/64", wantErr: "wider than an IPv4 /8 (at most /104)"},
		{entry: "64:ff9b::a00:0/104", want: "64:ff9b::a00:0/104"},
		{entry: "64:ff9b::a01:203", want: "64:ff9b::a01:203/128"},
		{entry: "64:ff9b:1::a01:203/120", want: "64:ff9b:1::a01:200/120"},
		{entry: "::ffff:10.0.0.0/104", want: "10.0.0.0/8"},
		{entry: "2002:a00::/24", want: "2002:a00::/24"}, // 6to4 is not blocked, its relays are on the internet.
		{entry: "fd00::/16", want: "fd00::/16"},
	}
	for _, tt := range tests {
		t.Run(tt.entry, func(t *testing.T) {
			prefixes, _, err := parseAllowPrivate([]string{tt.entry})
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Len(t, prefixes, 1)
			assert.Equal(t, tt.want, prefixes[0].String())
		})
	}
}

func TestOverrideOwnerKeepsWhitespace(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	workspace := "/ws/a "
	require.NoError(t, BindOverride("p", workspace))
	owner, err := OverrideOwner("p")
	require.NoError(t, err)
	assert.Equal(t, workspace, owner, "only the newline written is stripped")
}
