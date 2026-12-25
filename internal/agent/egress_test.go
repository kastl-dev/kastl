package agent

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/dns/dnsmessage"

	"github.com/kastl-dev/kastl/internal/seed"
)

const testCA = "-----BEGIN CERTIFICATE-----\nMIIBtest\n-----END CERTIFICATE-----\n"

func TestSetupEgressCA(t *testing.T) {
	root := t.TempDir()
	bundle := filepath.Join(root, "/etc/ssl/certs/ca-certificates.crt")
	require.NoError(t, os.MkdirAll(filepath.Dir(bundle), 0o755))
	require.NoError(t, os.WriteFile(bundle, []byte("existing"), 0o644))
	logger := slog.New(slog.DiscardHandler)

	env, warnings := setupEgressCA(logger, nil, root, testCA)
	assert.Empty(t, warnings)
	assert.Equal(t, []string{
		"NODE_EXTRA_CA_CERTS=" + seed.EgressCAPath,
		"SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt",
		"REQUESTS_CA_BUNDLE=/etc/ssl/certs/ca-certificates.crt",
	}, env)
	installed, err := os.ReadFile(filepath.Join(root, seed.EgressCAPath))
	require.NoError(t, err)
	assert.Equal(t, testCA, string(installed))
	data, err := os.ReadFile(bundle)
	require.NoError(t, err)
	assert.Contains(t, string(data), "existing\n"+caBeginMarker+"\n")

	// Again (next boot): still once.
	_, _ = setupEgressCA(logger, nil, root, testCA)
	data, err = os.ReadFile(bundle)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(data), caBeginMarker))

	// Without credentials: removed.
	env, warnings = setupEgressCA(logger, nil, root, "")
	assert.Empty(t, env)
	assert.Empty(t, warnings)
	data, err = os.ReadFile(bundle)
	require.NoError(t, err)
	assert.Equal(t, "existing\n", string(data))
	assert.NoFileExists(t, filepath.Join(root, seed.EgressCAPath))

	t.Run("fedora anchors", func(t *testing.T) {
		root := t.TempDir()
		anchors := filepath.Join(root, "/etc/pki/ca-trust/source/anchors")
		require.NoError(t, os.MkdirAll(anchors, 0o755))
		_, _ = setupEgressCA(logger, nil, root, testCA)
		assert.FileExists(t, filepath.Join(anchors, "kastl-egress.crt"))

		// Removed also when only the anchor is left (the other copy deleted by hand).
		require.NoError(t, os.Remove(filepath.Join(root, seed.EgressCAPath)))
		_, _ = setupEgressCA(logger, nil, root, "")
		assert.NoFileExists(t, filepath.Join(anchors, "kastl-egress.crt"))
	})

	t.Run("no bundle", func(t *testing.T) {
		env, warnings := setupEgressCA(logger, nil, t.TempDir(), testCA)
		assert.Equal(t, []string{"NODE_EXTRA_CA_CERTS=" + seed.EgressCAPath}, env)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "install ca-certificates")
	})
}

func TestRemoveMarked(t *testing.T) {
	in := "a\n" + caBeginMarker + "\nX\n" + caEndMarker + "\nb\n" + caBeginMarker + "\nY\n" + caEndMarker + "\n"
	out, changed := removeMarked(in)
	assert.True(t, changed)
	assert.Equal(t, "a\nb\n", out)
	out, changed = removeMarked("plain")
	assert.False(t, changed)
	assert.Equal(t, "plain", out)
	out, changed = removeMarked("x " + caBeginMarker + " unterminated")
	assert.False(t, changed)
	assert.Equal(t, "x "+caBeginMarker+" unterminated", out)
}

func TestSetupClaudeLogin(t *testing.T) {
	home := t.TempDir()
	user := &guestUser{Name: "dev", UID: os.Getuid(), GID: os.Getgid(), Home: home}
	login := &seed.ClaudeLogin{AccessToken: "sk-ant-oat01-kastl-placeholder", RefreshToken: "sk-ant-ort01-kastl-placeholder", ExpiresAt: 42, Scopes: []string{"user:inference"}}
	path := filepath.Join(home, claudeCredentialsFile)

	assert.Empty(t, setupClaudeLogin(user, nil))
	assert.NoFileExists(t, path)

	assert.Empty(t, setupClaudeLogin(user, login))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var parsed map[string]claudeOAuth
	require.NoError(t, json.Unmarshal(data, &parsed))
	assert.Equal(t, claudeOAuth{AccessToken: login.AccessToken, RefreshToken: login.RefreshToken, ExpiresAt: 42, Scopes: login.Scopes}, parsed[claudeLoginKey])
	assert.NotContains(t, string(data), "subscriptionType", "not known")
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	// A login of the VM itself is kept, with a warning.
	require.NoError(t, os.WriteFile(path, []byte(`{"claudeAiOauth":{"accessToken":"sk-ant-oat01-own"}}`), 0o600))
	warnings := setupClaudeLogin(user, login)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "remove it")
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), "sk-ant-oat01-own")

	// A symlinked credentials file is replaced, its target untouched.
	target := filepath.Join(t.TempDir(), "elsewhere")
	require.NoError(t, os.WriteFile(target, []byte("other"), 0o644))
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Symlink(target, path))
	assert.Empty(t, setupClaudeLogin(user, login))
	info, err = os.Lstat(path)
	require.NoError(t, err)
	assert.True(t, info.Mode().IsRegular())
	data, err = os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "other", string(data))
}

func TestSetupClaudeLoginPlan(t *testing.T) {
	const tokens = `"accessToken":"sk-ant-oat01-kastl-placeholder","refreshToken":"sk-ant-ort01-kastl-placeholder","expiresAt":42,"scopes":["user:inference"]`
	tests := []struct {
		name     string
		existing string
		plan     string
		known    bool
		want     string
	}{
		{"plan of the host", "", "team", true, `{"claudeAiOauth":{` + tokens + `,"subscriptionType":"team"}}`},
		{"plan of the file while the host knows none",
			`{"claudeAiOauth":{"accessToken":"sk-ant-oat01-kastl-placeholder","expiresAt":1,"subscriptionType":"max"}}`, "", false,
			`{"claudeAiOauth":{` + tokens + `,"subscriptionType":"max"}}`},
		{"the host's plan wins, account IDs go",
			`{"claudeAiOauth":{"accessToken":"sk-ant-oat01-kastl-placeholder","subscriptionType":"pro","accountUuid":"old"}}`, "team", true,
			`{"claudeAiOauth":{` + tokens + `,"subscriptionType":"team"}}`},
		{"the host knows that there is none",
			`{"claudeAiOauth":{"accessToken":"sk-ant-oat01-kastl-placeholder","subscriptionType":"max"}}`, "", true,
			`{"claudeAiOauth":{` + tokens + `}}`},
		{"other entries stay",
			`{"claudeAiOauth":{"accessToken":"sk-ant-oat01-kastl-placeholder"},"mcpOAuth":{"server":{"n":1}}}`, "", false,
			`{"claudeAiOauth":{` + tokens + `},"mcpOAuth":{"server":{"n":1}}}`},
		{"login of another type", `{"claudeAiOauth":"kastl-placeholder"}`, "", false, `{"claudeAiOauth":{` + tokens + `}}`},
		{"not JSON", `kastl-placeholder {`, "", false, `{"claudeAiOauth":{` + tokens + `}}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			user := &guestUser{Name: "dev", UID: os.Getuid(), GID: os.Getgid(), Home: home}
			path := filepath.Join(home, claudeCredentialsFile)
			require.NoError(t, os.Mkdir(filepath.Dir(path), 0o700))
			if test.existing != "" {
				require.NoError(t, os.WriteFile(path, []byte(test.existing), 0o600))
			}
			assert.Empty(t, setupClaudeLogin(user, &seed.ClaudeLogin{
				AccessToken: "sk-ant-oat01-kastl-placeholder", RefreshToken: "sk-ant-ort01-kastl-placeholder",
				ExpiresAt: 42, Scopes: []string{"user:inference"}, SubscriptionType: test.plan, PlanKnown: test.known,
			}))
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.JSONEq(t, test.want, string(data))
		})
	}

	entries, plan := parseClaudeCredentials([]byte("null"))
	assert.NotNil(t, entries)
	assert.Empty(t, plan)
}

func TestSetupCodexLogin(t *testing.T) {
	home := t.TempDir()
	user := &guestUser{Name: "dev", UID: os.Getuid(), GID: os.Getgid(), Home: home}
	path := filepath.Join(home, codexCredentialsFile)
	login := &seed.CodexLogin{IDToken: "a.b.kastl-placeholder", AccessToken: "c.d.kastl-placeholder", RefreshToken: "rt_kastl-placeholder", AccountID: "acct"}
	assert.Empty(t, setupCodexLogin(user, nil))
	assert.NoDirExists(t, filepath.Dir(path))

	assert.Empty(t, setupCodexLogin(user, login))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var written map[string]any
	require.NoError(t, json.Unmarshal(data, &written))
	refreshed, err := time.Parse(time.RFC3339, written["last_refresh"].(string))
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now(), refreshed, time.Minute)
	delete(written, "last_refresh")
	assert.Equal(t, map[string]any{
		"auth_mode": "chatgpt", "OPENAI_API_KEY": nil,
		"tokens": map[string]any{
			"id_token": login.IDToken, "access_token": login.AccessToken, "refresh_token": login.RefreshToken, "account_id": "acct",
		},
	}, written)
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	// Placeholders of another account are replaced, a login of the VM's own stays.
	login.AccountID = "other"
	assert.Empty(t, setupCodexLogin(user, login))
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"account_id":"other"`)
	require.NoError(t, os.WriteFile(path, []byte(`{"tokens":{"access_token":"own"}}`), 0o600))
	warnings := setupCodexLogin(user, login)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "~/.codex/auth.json holds a Codex login of the VM itself")
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, `{"tokens":{"access_token":"own"}}`, string(data))
}

func TestSetupClaudeLoginRefusesSymlinkedDirectory(t *testing.T) {
	home := t.TempDir()
	user := &guestUser{Name: "dev", UID: os.Getuid(), GID: os.Getgid(), Home: home}
	login := &seed.ClaudeLogin{AccessToken: "sk-ant-oat01-kastl-placeholder"}
	elsewhere := t.TempDir() // Stands for /etc/some.d.
	require.NoError(t, os.Symlink(elsewhere, filepath.Join(home, ".claude")))

	warnings := setupClaudeLogin(user, login)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "not a symlink")
	entries, err := os.ReadDir(elsewhere)
	require.NoError(t, err)
	assert.Empty(t, entries, "nothing is written through the symlink")
}

func TestWithDefaults(t *testing.T) {
	assert.Equal(t,
		[]string{"A=1", "SSL_CERT_FILE=/mine", "NODE_EXTRA_CA_CERTS=/ca"},
		withDefaults([]string{"A=1", "SSL_CERT_FILE=/mine"}, []string{"SSL_CERT_FILE=/sys", "NODE_EXTRA_CA_CERTS=/ca"}))
}

func TestTruncateDNS(t *testing.T) {
	msg := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: 7, Response: true},
		Questions: []dnsmessage.Question{{Name: dnsmessage.MustNewName("example.com."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}},
	}
	for i := range 60 {
		msg.Answers = append(msg.Answers, dnsmessage.Resource{
			Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName("example.com."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET},
			Body:   &dnsmessage.AResource{A: [4]byte{10, 0, 0, byte(i)}},
		})
	}
	packed, err := msg.Pack()
	require.NoError(t, err)
	require.Greater(t, len(packed), 512)

	truncated := truncateDNS(packed)
	var parsed dnsmessage.Message
	require.NoError(t, parsed.Unpack(truncated))
	assert.True(t, parsed.Truncated)
	assert.Equal(t, uint16(7), parsed.ID)
	assert.Len(t, parsed.Questions, 1)
	assert.Empty(t, parsed.Answers)

	assert.Equal(t, []byte{1}, truncateDNS([]byte{1}))
	assert.False(t, hasEDNS(make([]byte, 12)))
}
