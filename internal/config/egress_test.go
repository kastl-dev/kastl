package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseInternet(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		enabled bool
		hosts   [][]string
		proxy   bool
		err     string
	}{
		{name: "default", yaml: "", enabled: true},
		{name: "true", yaml: "network:\n  internet: true\n", enabled: true},
		{name: "false", yaml: "network:\n  internet: false\n", enabled: false},
		{
			name:    "list",
			yaml:    "network:\n  internet: [github.com, \"*.npmjs.org\"]\n",
			enabled: true,
			hosts:   [][]string{{"github.com", "*.npmjs.org"}},
			proxy:   true,
		},
		{name: "empty list", yaml: "network:\n  internet: []\n", err: "the list of hosts is empty"},
		{name: "ip", yaml: "network:\n  internet: [10.0.0.1]\n", err: "is not a host name"},
		{name: "inner wildcard", yaml: "network:\n  internet: [a.*.com]\n", err: "only allowed as the first label"},
		{name: "tld wildcard", yaml: "network:\n  internet: [\"*.com\"]\n", err: "too wide"},
		{name: "bad scalar", yaml: "network:\n  internet: maybe\n", err: "expected true, false or a list"},
		{name: "map", yaml: "network:\n  internet: {a: b}\n", err: "expected true, false or a list"},
		{name: "too many", yaml: "network:\n  internet: [" + hostList(MaxInternetHosts+1, 10) + "]\n", err: "more than 1000 hosts"},
		{name: "too long together", yaml: "network:\n  internet: [" + hostList(600, 60) + "]\n", err: "longer than 32768 bytes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Parse([]byte("name: demo\n" + tt.yaml))
			if tt.err != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.enabled, cfg.Network.InternetEnabled())
			assert.Equal(t, tt.hosts, cfg.Network.InternetHosts)
			assert.Equal(t, tt.proxy, cfg.ProxyMode())
		})
	}
}

func TestMatchHostPattern(t *testing.T) {
	tests := []struct {
		pattern, host string
		match         bool
	}{
		{"github.com", "github.com", true},
		{"github.com", "GitHub.com.", true},
		{"github.com", "api.github.com", false},
		{"github.com", "evilgithub.com", false},
		{"*.github.com", "api.github.com", true},
		{"*.github.com", "a.b.github.com", true},
		{"*.github.com", "github.com", false},
		{"*.github.com", "evilgithub.com", false},
		{"*.GitHub.com", "x.github.COM", true},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.match, MatchHostPattern(tt.pattern, tt.host), "%s ~ %s", tt.pattern, tt.host)
	}
}

func TestOverrideInternetAndHostPorts(t *testing.T) {
	repo, err := Parse([]byte("name: demo\nnetwork:\n  internet: [github.com, \"*.example.com\"]\n"))
	require.NoError(t, err)

	override, err := ParseOverride([]byte("network:\n  internet: [github.com]\n  hostPorts: [11434, \"8080-8081\"]\n"))
	require.NoError(t, err)
	out, err := override.Apply(repo)
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"github.com", "*.example.com"}, {"github.com"}}, out.Network.InternetHosts)
	assert.Equal(t, Ports{11434, 8080, 8081}, out.Network.HostPorts)
	assert.True(t, out.ProxyMode())
	assert.Contains(t, override.Summary(), "internet only github.com")
	assert.Contains(t, override.Summary(), "hostPorts 11434, 8080-8081")
	// The repository config stays untouched.
	assert.Len(t, repo.Network.InternetHosts, 1)

	off, err := ParseOverride([]byte("network:\n  internet: false\n"))
	require.NoError(t, err)
	out, err = off.Apply(repo)
	require.NoError(t, err)
	assert.False(t, out.Network.InternetEnabled())
	assert.False(t, out.ProxyMode())

	on, err := ParseOverride([]byte("network:\n  internet: true\n"))
	require.NoError(t, err)
	out, err = on.Apply(repo)
	require.NoError(t, err)
	assert.Equal(t, repo.Network.InternetHosts, out.Network.InternetHosts, "true does not lift the repository list")

	_, err = ParseOverride([]byte("network:\n  hostPorts: [80, 80]\n"))
	assert.ErrorContains(t, err, "duplicate port 80")
	_, err = ParseOverride([]byte("network:\n  hostPorts: [0]\n"))
	assert.ErrorContains(t, err, `invalid port "0"`)
}

func TestOverrideCredentials(t *testing.T) {
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	repo, err := Parse([]byte("name: demo\n"))
	require.NoError(t, err)

	override, err := ParseOverride([]byte(`
credentials:
  claude:
    service: claude
  github:
    service: github
  internal:
    hosts: [api.internal.example, API.internal.example.]
    env: [INTERNAL_TOKEN]
    headers: [Private-Token]
    file: ~/.secrets/internal
    refresh: 5m
`))
	require.NoError(t, err)
	out, err := override.Apply(repo)
	require.NoError(t, err)
	require.Len(t, out.Credentials, 3)
	assert.True(t, out.ProxyMode())

	claude := out.Credentials[0]
	assert.Equal(t, "claude", claude.Name)
	assert.True(t, claude.Login())
	assert.Contains(t, claude.Hosts, "platform.claude.com")
	assert.Empty(t, claude.Env)

	github := out.Credentials[1]
	assert.Equal(t, []string{"gh", "auth", "token"}, github.Command)
	assert.Equal(t, []string{"GH_TOKEN", "GITHUB_TOKEN"}, github.Env)
	assert.Equal(t, time.Hour, github.RefreshInterval())

	internal := out.Credentials[2]
	assert.Equal(t, []string{"api.internal.example"}, internal.Hosts)
	assert.Equal(t, filepath.Join(home, ".secrets/internal"), internal.File)
	assert.Equal(t, 5*time.Minute, internal.RefreshInterval())
	assert.Contains(t, override.Summary(), "credentials claude, github, internal")
	assert.Equal(t, "kastl_github_placeholder", Placeholder("github"))
}

func TestOverrideCredentialErrors(t *testing.T) {
	tests := []struct {
		name, yaml, err string
	}{
		{"unknown service", "credentials:\n  x:\n    service: nope\n", `unknown service "nope"`},
		{"no hosts", "credentials:\n  x:\n    env: [A]\n    file: /s\n", "no hosts"},
		{"gitea without server", "credentials:\n  x:\n    service: gitea\n    file: /s\n", "service gitea needs the host names of your server"},
		{"gitea without secret", "credentials:\n  x:\n    service: gitea\n    hosts: [git.example.com]\n", "no secret"},
		{"wildcard host", "credentials:\n  x:\n    hosts: [\"*.a.com\"]\n    env: [A]\n    file: /s\n", "no wildcards"},
		{"no source", "credentials:\n  x:\n    hosts: [a.com]\n    env: [A]\n", "no secret"},
		{"both sources", "credentials:\n  x:\n    hosts: [a.com]\n    env: [A]\n    file: /s\n    command: [cat]\n", "either file or command"},
		{"relative file", "credentials:\n  x:\n    hosts: [a.com]\n    env: [A]\n    file: s\n", "must be absolute"},
		{"no env", "credentials:\n  x:\n    hosts: [a.com]\n    file: /s\n", "set env"},
		{"bad env", "credentials:\n  x:\n    hosts: [a.com]\n    env: [A-B]\n    file: /s\n", "invalid environment variable"},
		{"bad header", "credentials:\n  x:\n    hosts: [a.com]\n    headers: [\"a b\"]\n    file: /s\n", "invalid header name"},
		{"bad name", "credentials:\n  X_Y:\n    service: github\n", "invalid name"},
		{"claude with file", "credentials:\n  c:\n    service: claude\n    file: /s\n", "takes no file or command"},
		{"claude with env", "credentials:\n  c:\n    service: claude\n    env: [A]\n", "sets no environment variables"},
		{"short refresh", "credentials:\n  x:\n    service: github\n    refresh: 1s\n", "at least 10s"},
		{"bad refresh", "credentials:\n  x:\n    service: github\n    refresh: soon\n", "refresh"},
		{"env twice", "credentials:\n  a:\n    service: github\n  b:\n    service: github\n", "is set by credentials.a too"},
		{"two claude logins", "credentials:\n  claude:\n    service: claude\n  work:\n    service: claude\n", "only one credential may use service claude (credentials.claude does)"},
		{"two codex logins", "credentials:\n  claude:\n    service: claude\n  codex:\n    service: codex\n  work:\n    service: codex\n", "only one credential may use service codex (credentials.codex does)"},
		{"codex with file", "credentials:\n  c:\n    service: codex\n    file: /s\n", "takes no file or command"},
		{"unknown key", "credentials:\n  x:\n    service: github\n    token: abc\n", "field token not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseOverride([]byte(tt.yaml))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.err)
		})
	}

	repo, err := Parse([]byte("name: demo\n"))
	require.NoError(t, err)
	override, err := ParseOverride([]byte("env:\n  GH_TOKEN: x\ncredentials:\n  github:\n    service: github\n"))
	require.NoError(t, err)
	_, err = override.Apply(repo)
	assert.ErrorContains(t, err, "GH_TOKEN is also set in env of the override")

	// The repo config (a commit) cannot block the override's credential.
	repo, err = Parse([]byte("name: demo\nenv:\n  GH_TOKEN: x\n"))
	require.NoError(t, err)
	override, err = ParseOverride([]byte("credentials:\n  github:\n    service: github\n"))
	require.NoError(t, err)
	_, err = override.Apply(repo)
	assert.NoError(t, err)
}

func TestRepoConfigCannotSetCredentialsOrHostPorts(t *testing.T) {
	_, err := Parse([]byte("name: demo\ncredentials:\n  x:\n    service: github\n"))
	assert.ErrorContains(t, err, "field credentials not found")
	_, err = Parse([]byte("name: demo\nnetwork:\n  hostPorts: [80]\n"))
	assert.ErrorContains(t, err, "field hostPorts not found")
}

func TestOverrideTemplateUncommented(t *testing.T) {
	// Every example of the template is valid once its '#' is removed.
	var lines []string
	for i, line := range strings.Split(OverrideTemplate, "\n") {
		if i >= 3 && strings.HasPrefix(line, "#") { // After the header.
			line = line[1:]
		}
		lines = append(lines, line)
	}
	override, err := ParseOverride([]byte(strings.Join(lines, "\n")))
	require.NoError(t, err)
	assert.Len(t, override.Credentials, 6)
	assert.Equal(t, []string{"github.com", "*.githubusercontent.com"}, override.Network.Internet.Hosts)
}

func TestPlaceholdersDoNotContainEachOther(t *testing.T) {
	names := []string{"git", "github", "a", "x-a", "a-x", "kastl", "placeholder", "x-placeholder-a"}
	for _, outer := range names {
		for _, inner := range names {
			if outer != inner {
				assert.NotContains(t, Placeholder(outer), Placeholder(inner), "%s contains %s", outer, inner)
			}
		}
	}
}

func TestOverrideGiteaCredential(t *testing.T) {
	repo, err := Parse([]byte("name: demo\n"))
	require.NoError(t, err)
	override, err := ParseOverride([]byte(`
credentials:
  gitea:
    service: gitea
    hosts: [git.example.com]
    command: [pass, show, gitea]
`))
	require.NoError(t, err)
	out, err := override.Apply(repo)
	require.NoError(t, err)
	require.Len(t, out.Credentials, 1)
	gitea := out.Credentials[0]
	assert.Equal(t, []string{"git.example.com"}, gitea.Hosts)
	assert.Equal(t, []string{"GITEA_TOKEN"}, gitea.Env)
	assert.Equal(t, []string{"pass", "show", "gitea"}, gitea.Command)
}

func TestCredentialRegistry(t *testing.T) {
	override, err := ParseOverride([]byte(`
credentials:
  gitea:
    service: gitea
    hosts: [git.example.com]
    file: /s
  harbor:
    hosts: [harbor.example.com]
    registry: true
    username: robot$ci
    file: /s
`))
	require.NoError(t, err)
	repo, err := Parse([]byte("name: demo\n"))
	require.NoError(t, err)
	out, err := override.Apply(repo)
	require.NoError(t, err)
	byName := map[string]Credential{}
	for _, credential := range out.Credentials {
		byName[credential.Name] = credential
	}
	assert.True(t, byName["gitea"].RegistryLogin(), "the gitea preset logs registries in")
	assert.Equal(t, DefaultRegistryUsername, byName["gitea"].RegistryUsername())
	off, err := ParseOverride([]byte("credentials:\n  gitea:\n    service: gitea\n    hosts: [git.example.com]\n    registry: false\n    file: /s\n"))
	require.NoError(t, err)
	assert.False(t, off.Credentials["gitea"].RegistryLogin(), "registry: false wins over the preset")
	assert.True(t, byName["harbor"].RegistryLogin(), "registry alone carries the placeholder, no env needed")
	assert.Equal(t, "robot$ci", byName["harbor"].RegistryUsername())

	for yaml, want := range map[string]string{
		"credentials:\n  c:\n    service: claude\n    registry: true\n":                                 "is no container registry",
		"credentials:\n  x:\n    hosts: [a.com]\n    registry: true\n    username: a:b\n    file: /s\n": "not a valid user name",
		"credentials:\n  x:\n    hosts: [a.com]\n    file: /s\n":                                        "or registry: true",
	} {
		_, err := ParseOverride([]byte(yaml))
		assert.ErrorContains(t, err, want, yaml)
	}
}

// hostList returns count distinct valid host names of about length bytes, comma-separated.
func hostList(count, length int) string {
	hosts := make([]string, count)
	for i := range hosts {
		label := fmt.Sprintf("h%d", i)
		hosts[i] = label + strings.Repeat("a", max(1, length-len(label)-12)) + ".example.com"
	}
	return strings.Join(hosts, ", ")
}

func TestSampleOverride(t *testing.T) {
	// Keeps .kastl/override.sample.yaml valid and complete: it shows every override setting.
	data, err := os.ReadFile(filepath.Join("..", "..", Dir, "override.sample.yaml"))
	require.NoError(t, err)
	override, err := ParseOverride(data)
	require.NoError(t, err)
	assert.Len(t, override.Credentials, 6, "also one login per service: claude and codex")
	assert.True(t, override.Credentials["gitea"].RegistryLogin())

	// The sample and the template of 'kastl config edit' (also the c key of 'kastl ui') show
	// every setting.
	for name, text := range map[string]string{"override.sample.yaml": string(data), "OverrideTemplate": OverrideTemplate} {
		for _, schema := range []any{Override{}, OverrideVM{}, OverrideSSH{}, OverrideNetwork{}, Credential{}, Mount{}} {
			fields := reflect.TypeOf(schema)
			for i := range fields.NumField() {
				key, _, _ := strings.Cut(fields.Field(i).Tag.Get("yaml"), ",")
				if key == "" || key == "-" {
					continue
				}
				assert.Regexp(t, `(?m)^\s*(#\s*)*(- )?`+regexp.QuoteMeta(key)+`:`, text, "%s.%s is missing in %s", fields.Name(), key, name)
			}
		}
	}
}
