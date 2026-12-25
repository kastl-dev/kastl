package main

import (
	"bytes"
	"context"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/daemon"
	"github.com/kastl-dev/kastl/internal/egress"
	"github.com/kastl-dev/kastl/internal/seed"
	"github.com/kastl-dev/kastl/internal/state"
)

// egressConfig parses a repository config and an override.
func egressConfig(t *testing.T, repo, override string) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte("name: test\n" + repo))
	require.NoError(t, err)
	if override != "" {
		parsed, err := config.ParseOverride([]byte(override))
		require.NoError(t, err)
		cfg, err = parsed.Apply(cfg)
		require.NoError(t, err)
	}
	return cfg
}

func egressWorkspace(t *testing.T, cfg *config.Config) *workspace {
	t.Helper()
	dir := t.TempDir()
	return &workspace{
		Cfg:   cfg,
		Paths: state.Paths{Data: filepath.Join(dir, "data"), Runtime: filepath.Join(dir, "run")},
		Roots: state.Roots{Data: filepath.Join(dir, "share", "kastl", "vms"), Runtime: filepath.Join(dir, "run")},
	}
}

func TestPrepareEgress(t *testing.T) {
	ctx := context.Background()

	t.Run("plain internet: no proxy", func(t *testing.T) {
		var warn bytes.Buffer
		setup, err := egressWorkspace(t, egressConfig(t, "", "")).prepareEgress(ctx, false, &warn)
		require.NoError(t, err)
		assert.Nil(t, setup)
	})

	t.Run("credentials without internet", func(t *testing.T) {
		var warn bytes.Buffer
		cfg := egressConfig(t, "network:\n  internet: false\n", "credentials:\n  gh:\n    service: github\n    file: /dev/null\n")
		setup, err := egressWorkspace(t, cfg).prepareEgress(ctx, false, &warn)
		require.NoError(t, err)
		assert.Nil(t, setup)
		assert.Contains(t, warn.String(), "credentials need network.internet")
	})

	t.Run("allowlist", func(t *testing.T) {
		var warn bytes.Buffer
		cfg := egressConfig(t, "network:\n  internet: [github.com, \"*.npmjs.org\"]\n  allowPrivate: [git.intern]\n", "")
		w := egressWorkspace(t, cfg)
		setup, err := w.prepareEgress(ctx, false, &warn)
		require.NoError(t, err)
		require.NotNil(t, setup)
		assert.Equal(t, [][]string{{"github.com", "*.npmjs.org"}}, setup.Spec.Hosts)
		assert.Equal(t, w.Paths.EgressConnectSocket(), setup.Spec.ConnectSocket)
		assert.Empty(t, setup.CA, "no credentials, no CA")
		assert.Contains(t, warn.String(), "git.intern: not on the list of network.internet")
	})

	t.Run("gitea names its server for tea", func(t *testing.T) {
		cfg := egressConfig(t, "", "credentials:\n  gitea:\n    service: gitea\n    hosts: [git.example.com]\n    file: /s\n")
		setup, err := egressWorkspace(t, cfg).prepareEgress(ctx, false, io.Discard)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{
			"GITEA_TOKEN":        "kastl_gitea_placeholder",
			"GITEA_INSTANCE_URL": "https://git.example.com",
		}, setup.Env)
		assert.Equal(t, []seed.RegistryLogin{{Host: "git.example.com", Username: "kastl", Password: "kastl_gitea_placeholder"}},
			setup.Registries, "podman and docker log in with the placeholder")
		assert.True(t, setup.Spec.Credentials[0].Registry)

		cfg = egressConfig(t, "", "env:\n  GITEA_INSTANCE_URL: https://git.example.com:3000\n"+
			"credentials:\n  gitea:\n    service: gitea\n    hosts: [git.example.com]\n    file: /s\n")
		setup, err = egressWorkspace(t, cfg).prepareEgress(ctx, false, io.Discard)
		require.NoError(t, err)
		assert.NotContains(t, setup.Env, "GITEA_INSTANCE_URL", "the user's env wins")

		cfg = egressConfig(t, "", "credentials:\n  gitea:\n    service: gitea\n    hosts: [a.example.com, b.example.com]\n    file: /s\n")
		setup, err = egressWorkspace(t, cfg).prepareEgress(ctx, false, io.Discard)
		require.NoError(t, err)
		assert.NotContains(t, setup.Env, "GITEA_INSTANCE_URL", "two hosts: which one is unclear")
	})

	t.Run("credentials", func(t *testing.T) {
		t.Setenv(egress.TestHostsEnv, "api.github.com=10.0.0.1:8443")
		var warn bytes.Buffer
		cfg := egressConfig(t, "", "env:\n  ANTHROPIC_API_KEY: x\ncredentials:\n"+
			"  gh:\n    service: github\n    command: [sh, -c, \"exit 1\"]\n"+
			"  claude:\n    service: claude\n")
		w := egressWorkspace(t, cfg)
		setup, err := w.prepareEgress(ctx, true, &warn)
		require.NoError(t, err)
		require.NotNil(t, setup)
		assert.Contains(t, setup.CA, "BEGIN CERTIFICATE")
		assert.FileExists(t, w.Paths.EgressCAKey())
		assert.Nil(t, setup.Claude, "not logged in yet")
		assert.Equal(t, map[string]string{"GH_TOKEN": "kastl_gh_placeholder", "GITHUB_TOKEN": "kastl_gh_placeholder"}, setup.Env)
		require.Len(t, setup.Sources, 1)
		assert.Equal(t, "gh", setup.Sources[0].Name)
		assert.Len(t, setup.Spec.Credentials, 2)
		assert.Equal(t, w.Roots.CredentialsDir(), setup.Spec.TokenDir)
		assert.Equal(t, map[string][]netip.AddrPort{"api.github.com": {netip.MustParseAddrPort("10.0.0.1:8443")}}, setup.Spec.TestHosts)
		assert.Contains(t, warn.String(), "credential gh", "the failing command is reported")
		assert.Contains(t, warn.String(), "env ANTHROPIC_API_KEY: Claude Code prefers it")

		// A login on the host goes into the seed as placeholders.
		require.NoError(t, egress.TokenStore{Dir: w.Roots.CredentialsDir()}.Save("claude", egress.LoginTokens{
			AccessToken: "sk-ant-oat01-real", RefreshToken: "sk-ant-ort01-real", ExpiresAt: 99,
		}))
		setup, err = w.prepareEgress(ctx, false, &warn)
		require.NoError(t, err)
		require.NotNil(t, setup.Claude)
		assert.Equal(t, egress.ClaudeAccessPlaceholder, setup.Claude.AccessToken)
		assert.Equal(t, int64(99), setup.Claude.ExpiresAt)
	})

	t.Run("bad test hosts", func(t *testing.T) {
		t.Setenv(egress.TestHostsEnv, "nonsense")
		cfg := egressConfig(t, "network:\n  internet: [github.com]\n", "")
		_, err := egressWorkspace(t, cfg).prepareEgress(ctx, false, &bytes.Buffer{})
		assert.Error(t, err)
	})
}

func TestEnvOverrides(t *testing.T) {
	assert.Equal(t, map[string]string{}, envOverrides(nil, nil))
	assert.Equal(t, map[string]string{"A": "1", "GH_TOKEN": "p"},
		envOverrides(map[string]string{"A": "1"}, &egressSetup{Env: map[string]string{"GH_TOKEN": "p"}}))
	assert.Equal(t, map[string]string{"GH_TOKEN": "p"},
		envOverrides(map[string]string{"GH_TOKEN": "from a commit"}, &egressSetup{Env: map[string]string{"GH_TOKEN": "p"}}), "the placeholder wins")
}

func TestEgressStatusLines(t *testing.T) {
	cfg := egressConfig(t, "", "network:\n  hostPorts: [11434]\ncredentials:\n  gh:\n    service: github\n    file: /dev/null\n")
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	assert.Equal(t, []string{
		"Inject:    gh → api.github.com, github.com, uploads.github.com",
		"Host port: host.kastl.internal:11434 → 127.0.0.1 of this computer",
	}, egressStatusLines(configCredentials(cfg), cfg.Network.HostPorts, nil, now))

	status := &egress.Status{
		Blocked:     []egress.BlockedHost{{Host: "evil\x1b[31m.com", Count: 3, Last: now.Add(-time.Minute)}},
		Credentials: []egress.CredentialStatus{{Name: "gh", State: egress.CredentialReady, Used: 2}},
	}
	lines := egressStatusLines(configCredentials(cfg), cfg.Network.HostPorts, status, now)
	require.Len(t, lines, 3)
	assert.NotContains(t, lines[0], "\x1b", "status strings are neutralized")
	assert.Contains(t, lines[0], "(3×, 1m0s ago)")
	assert.Equal(t, "Inject:    gh → api.github.com, github.com, uploads.github.com (ready, used 2×)", lines[1])

	for range 10 {
		status.Blocked = append(status.Blocked, egress.BlockedHost{Host: "x", Count: 1, Last: now})
	}
	assert.Contains(t, egressStatusLines(configCredentials(cfg), cfg.Network.HostPorts, status, now)[maxBlockedLines], "and 6 more")

	offline := egressConfig(t, "", "network:\n  internet: false\n  hostPorts: [11434]\ncredentials:\n  gh:\n    service: github\n    file: /dev/null\n")
	assert.Equal(t, []string{"Host port: host.kastl.internal:11434 → 127.0.0.1 of this computer"},
		egressStatusLines(configCredentials(offline), offline.Network.HostPorts, nil, now),
		"without internet no credential is injected, host ports still work")
}

func TestInternetSummaryHosts(t *testing.T) {
	on := &config.Internet{Enabled: true}
	assert.Equal(t, "only github.com, *.npmjs.org (private networks blocked)",
		internetSummary(config.Network{Internet: on, InternetHosts: [][]string{{"github.com", "*.npmjs.org"}}}))
	assert.Equal(t, "only a, b, c, d, e, f and 2 more (private networks blocked)",
		internetSummary(config.Network{Internet: on, InternetHosts: [][]string{{"a", "b", "c", "d", "e", "f", "g", "h"}}}))
	assert.Equal(t, "only hosts on both the repository's and the override's list (private networks blocked)",
		internetSummary(config.Network{Internet: on, InternetHosts: [][]string{{"a"}, {"a"}}}))
}

func TestEgressWarningsClaudeAPIKey(t *testing.T) {
	cfg := egressConfig(t, "", "credentials:\n  claude:\n    service: claude\n  api:\n    service: anthropic\n    file: /dev/null\n")
	assert.Contains(t, strings.Join(egressWarnings(cfg), "\n"),
		"credential api sets ANTHROPIC_API_KEY: Claude Code prefers it over the login of credential claude")

	alone := egressConfig(t, "", "credentials:\n  claude:\n    service: claude\n")
	assert.Empty(t, egressWarnings(alone))
}

func TestNeededAgentLevel(t *testing.T) {
	tests := []struct {
		name, repo, override string
		want                 int
	}{
		{name: "nothing", want: 0},
		{name: "host ports without internet", override: "network:\n  internet: false\n  hostPorts: [11434]\n", want: seed.EgressAgentLevel},
		{name: "host list", repo: "network:\n  internet: [github.com]\n", want: seed.EgressAgentLevel},
		{name: "credential", override: "credentials:\n  gh:\n    service: github\n", want: seed.EgressAgentLevel},
		{name: "registry", override: "credentials:\n  gitea:\n    service: gitea\n    hosts: [git.example.com]\n    file: /dev/null\n", want: seed.RegistryAgentLevel},
		{name: "credentials without internet are unused", override: "network:\n  internet: false\ncredentials:\n  gitea:\n    service: gitea\n    hosts: [git.example.com]\n    file: /dev/null\n", want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, neededAgentLevel(egressConfig(t, tt.repo, tt.override)))
		})
	}
}

func TestOldAgentLoginWarnings(t *testing.T) {
	const logins = "credentials:\n  claude:\n    service: claude\n  codex:\n    service: codex\n"
	level := func(level int) state.ImageInfo { return state.ImageInfo{AgentLevel: level} }

	both := oldAgentLoginWarnings(level(seed.ClaudePlanAgentLevel-1), egressConfig(t, "", logins))
	require.Len(t, both, 2)
	assert.Contains(t, both[0], "Claude login")
	assert.Contains(t, both[0], "kastl restart --rebuild")
	assert.Contains(t, both[1], "Codex login")
	codex := oldAgentLoginWarnings(level(seed.CodexAgentLevel-1), egressConfig(t, "", logins))
	require.Len(t, codex, 1)
	assert.Contains(t, codex[0], "Codex login")

	assert.Empty(t, oldAgentLoginWarnings(level(seed.AgentLevel), egressConfig(t, "", logins)))
	assert.Empty(t, oldAgentLoginWarnings(level(0), egressConfig(t, "", "credentials:\n  gh:\n    service: github\n    file: /dev/null\n")))
	assert.Empty(t, oldAgentLoginWarnings(level(0), egressConfig(t, "", "network:\n  internet: false\n"+logins)), "not used")
}

func TestEgressWarningsCodexAPIKey(t *testing.T) {
	cfg := egressConfig(t, "", "env:\n  CODEX_API_KEY: x\n  OPENAI_API_KEY: x\ncredentials:\n  codex:\n    service: codex\n")
	assert.Equal(t, []string{"env CODEX_API_KEY: Codex prefers it over the login of credential codex"}, egressWarnings(cfg))
}

func TestPrepareEgressCodexLogin(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	w := egressWorkspace(t, egressConfig(t, "", "credentials:\n  claude:\n    service: claude\n  codex:\n    service: codex\n"))
	require.NoError(t, w.Paths.Ensure())
	// Another VM's credential of the same name, but for Claude: its login is not this one's.
	require.NoError(t, egress.NewTokenStore(w.Roots.CredentialsDir(), config.ServiceClaude).Save("codex", egress.LoginTokens{
		AccessToken: "REAL", RefreshToken: "REAL",
	}))
	setup, err := w.prepareEgress(t.Context(), false, io.Discard)
	require.NoError(t, err)
	assert.Nil(t, setup.Codex, "not logged in yet")

	require.NoError(t, egress.NewTokenStore(w.Roots.CredentialsDir(), config.ServiceCodex).Save("codex", egress.LoginTokens{
		AccessToken: "REAL", RefreshToken: "REAL", IDToken: "REAL",
	}))
	setup, err = w.prepareEgress(t.Context(), false, io.Discard)
	require.NoError(t, err)
	assert.Nil(t, setup.Claude)
	require.NotNil(t, setup.Codex)
	assert.Equal(t, egress.CodexAccessPlaceholder, setup.Codex.AccessToken)
	assert.NotContains(t, setup.Codex.IDToken, "REAL")
}

func TestRequireHostPortsOutside(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	w := egressWorkspace(t, egressConfig(t, "network:\n  forwardPorts: [3000]\n", "network:\n  hostPorts: [8080, 11434]\n"))
	w.ID = "self"
	other := w.Roots.Paths("other")
	require.NoError(t, other.Ensure())

	require.NoError(t, w.requireHostPortsOutside(w.Cfg.Network.ForwardPorts))
	err := w.requireHostPortsOutside([]int{2222, 11434})
	assert.ErrorContains(t, err, "network.hostPorts 11434: kastl forwards this port into the VM itself")

	// The forwards of a stopped VM's last start are free; its SSH port stays reserved.
	require.NoError(t, state.WriteJSON(other.DaemonSpec(), daemon.Spec{Forwards: []daemon.Forward{{HostPort: 8080, GuestPort: 80}}}))
	require.NoError(t, w.requireHostPortsOutside(nil))
	require.NoError(t, os.WriteFile(other.SSHPortFile(), []byte("11434\n"), 0o600))
	err = w.requireHostPortsOutside(nil)
	assert.ErrorContains(t, err, "network.hostPorts 11434: an SSH or forwarded port of another kastl VM")

	none := egressWorkspace(t, egressConfig(t, "", ""))
	none.Roots.Data = filepath.Join(t.TempDir(), "missing", "file")
	assert.NoError(t, none.requireHostPortsOutside([]int{2222}), "nothing to check without host ports")
}
