package egress

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeRegistry answers like Gitea's container registry: /v2/ challenges, /v2/token trades
// Basic credentials with the right password for a token, manifests need that token.
type fakeRegistry struct {
	password string

	mu     sync.Mutex
	issued int
}

func (f *fakeRegistry) token() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return fmt.Sprintf("jwt-REAL-%d", f.issued)
}

func (f *fakeRegistry) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	switch {
	case req.URL.Path == "/v2/token" || req.URL.Path == "/token":
		_, password, ok := req.BasicAuth()
		if !ok || password != f.password {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		f.issued++
		f.mu.Unlock()
		if req.URL.Query().Has("text") {
			_, _ = fmt.Fprint(w, f.token()) // A token the proxy cannot parse.
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"token": f.token(), "access_token": f.token(), "expires_in": 300})
	case strings.HasPrefix(req.URL.Path, "/v2/demo/"):
		if req.Header.Get("Authorization") != "Bearer "+f.token() {
			w.Header().Set("Www-Authenticate", `Bearer realm="https://registry.test/v2/token",service="container_registry",scope="*"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		// Echoes the token, as an error page might.
		_, _ = fmt.Fprintf(w, `{"manifest":"ok","auth":%q}`, req.Header.Get("Authorization"))
	default: // /v2/
		w.Header().Set("Www-Authenticate", `Bearer realm="https://registry.test/v2/token",service="container_registry",scope="*"`)
		w.WriteHeader(http.StatusUnauthorized)
	}
}

func TestProxyRegistry(t *testing.T) {
	pki := newTestPKI(t)
	registry := &fakeRegistry{password: "gitea_REAL"}
	upstream := pki.startUpstream(t, registry, "registry.test", "plain.test")
	proxy := startProxy(t, Spec{
		Hosts: [][]string{{"github.com"}},
		Credentials: []Credential{
			{Name: "gitea", Hosts: []string{"registry.test"}, Placeholder: "kastl_gitea_placeholder", Registry: true},
			{Name: "plain", Hosts: []string{"plain.test"}, Placeholder: "kastl_plain_placeholder"},
		},
		TestHosts:  map[string][]netip.AddrPort{"registry.test": {upstream}, "plain.test": {upstream}},
		TestRootCA: pki.rootPath,
	})
	control, err := DialControl(proxy.spec.ControlSocket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = control.Close() })
	require.NoError(t, control.Send(SecretMessage{Name: "gitea", Secret: "gitea_REAL"}))
	require.NoError(t, control.Send(SecretMessage{Name: "plain", Secret: "gitea_REAL"}))
	require.Eventually(t, func() bool {
		secret, _ := proxy.byName["plain"].current()
		return secret != ""
	}, 5*time.Second, 10*time.Millisecond)
	client := proxy.guestClient(t, forgedDst+":443", proxy.guestRoots(t, pki))
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("kastl:kastl_gitea_placeholder"))

	// The client's flow: challenge, token for the credentials, manifest with the token.
	status, _, header := get(t, client, "https://registry.test/v2/", nil)
	require.Equal(t, http.StatusUnauthorized, status)
	assert.Contains(t, header.Get("Www-Authenticate"), `realm="https://registry.test/v2/token"`)

	status, body, _ := get(t, client, "https://registry.test/v2/token?scope=repository:demo:pull", http.Header{"Authorization": {basic}})
	require.Equal(t, http.StatusOK, status)
	assert.NotContains(t, body, "jwt-REAL", "the registry's token stays on the host")
	var answer map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &answer))
	token, _ := answer["token"].(string)
	assert.Regexp(t, `^kastl_gitea_registry[0-9a-f]{24}_placeholder$`, token)
	assert.Equal(t, token, answer["access_token"], "the same token gets the same placeholder")
	assert.EqualValues(t, 300, answer["expires_in"])

	status, body, _ = get(t, client, "https://registry.test/v2/demo/manifests/latest", http.Header{"Authorization": {"Bearer " + token}})
	assert.Equal(t, http.StatusOK, status)
	assert.Contains(t, body, `"manifest":"ok"`)
	assert.Contains(t, body, "Bearer "+token, "the echoed token is masked")
	assert.NotContains(t, body, "jwt-REAL")

	t.Run("an unknown token placeholder goes out unchanged", func(t *testing.T) {
		status, _, _ := get(t, client, "https://registry.test/v2/demo/manifests/latest",
			http.Header{"Authorization": {"Bearer kastl_gitea_registry000000000000000000000000_placeholder"}})
		assert.Equal(t, http.StatusUnauthorized, status)
	})

	t.Run("tokens of a registry go only to its hosts", func(t *testing.T) {
		status, body, _ := get(t, client, "https://plain.test/v2/demo/manifests/latest", http.Header{"Authorization": {"Bearer " + token}})
		assert.Equal(t, http.StatusUnauthorized, status)
		assert.NotContains(t, body, "jwt-REAL")
	})

	t.Run("a token request to a realm without challenge is swapped", func(t *testing.T) {
		// As after a proxy restart, with the realm from a cached challenge (GHCR: /token).
		status, body, _ := get(t, client, "https://registry.test/token?service=registry.test&scope=repository:demo:pull",
			http.Header{"Authorization": {basic}})
		require.Equal(t, http.StatusOK, status)
		assert.NotContains(t, body, "jwt-REAL")
		assert.Contains(t, body, "kastl_gitea_registry")
	})

	t.Run("a token answer that is not JSON is refused", func(t *testing.T) {
		status, body, _ := get(t, client, "https://registry.test/v2/token?text=1", http.Header{"Authorization": {basic}})
		assert.Equal(t, http.StatusBadGateway, status)
		assert.NotContains(t, body, "jwt-REAL")
	})

	t.Run("a credential without registry passes token answers", func(t *testing.T) {
		plain := "Basic " + base64.StdEncoding.EncodeToString([]byte("kastl:kastl_plain_placeholder"))
		status, body, _ := get(t, client, "https://plain.test/v2/token", http.Header{"Authorization": {plain}})
		assert.Equal(t, http.StatusOK, status)
		assert.Contains(t, body, "jwt-REAL", "only registry credentials swap tokens")
	})
}

func TestBearerRealm(t *testing.T) {
	tests := map[string]string{
		`Bearer realm="https://git.example.com/v2/token",service="container_registry",scope="*"`: "https://git.example.com/v2/token",
		`bearer service="a,b", realm="https://auth.example.com/token"`:                           "https://auth.example.com/token",
		`Basic realm="Gitea Container Registry"`:                                                 "",
		`Bearer service="x"`:                                                                     "",
		`Bearer`:                                                                                 "",
	}
	for challenge, want := range tests {
		assert.Equal(t, want, bearerRealm(challenge), challenge)
	}
}

func TestRegistryTokensLearnRealm(t *testing.T) {
	tokens := newRegistryTokens("gitea")
	hosts := []string{"git.example.com"}
	header := http.Header{"Www-Authenticate": {
		`Bearer realm="https://git.example.com/auth/token"`,
		`Bearer realm="https://evil.example.org/steal"`,
		`Bearer realm="http://git.example.com/plain"`,
		`Bearer realm="https://git.example.com:8443/other-port"`,
	}}
	tokens.learnRealm(header, hosts)
	assert.True(t, tokens.isRealm("git.example.com", "/auth/token", nil))
	assert.True(t, tokens.isRealm("git.example.com", defaultRealmPath, nil))
	assert.False(t, tokens.isRealm("evil.example.org", "/steal", nil), "realms only on the credential's hosts")
	assert.False(t, tokens.isRealm("git.example.com", "/plain", nil))
	assert.False(t, tokens.isRealm("git.example.com", "/other-port", nil))
	assert.True(t, tokens.isRealm("git.example.com", "/token", url.Values{"service": {"ghcr.io"}}), "a token request to a realm not seen yet")
}

func TestRegistryTokensExpireAndBound(t *testing.T) {
	tokens := newRegistryTokens("gitea")
	now := time.Now()
	answer, err := tokens.swap([]byte(`{"token":"a","expires_in":60}`), now)
	require.NoError(t, err)
	var parsed map[string]any
	require.NoError(t, json.Unmarshal(answer, &parsed))
	header := http.Header{"Authorization": {"Bearer " + parsed["token"].(string)}}
	assert.Len(t, tokens.inject(header.Clone(), defaultSecretHeaders(), now), 1)
	assert.Empty(t, tokens.inject(header.Clone(), defaultSecretHeaders(), now.Add(2*time.Minute)), "expired")

	for i := range maxRegistryTokens + 10 {
		_, err := tokens.swap(fmt.Appendf(nil, `{"token":"t%d"}`, i), now)
		require.NoError(t, err)
	}
	assert.LessOrEqual(t, len(tokens.tokens), maxRegistryTokens)

	unchanged, err := tokens.swap([]byte(`{"other":"x"}`), now)
	require.NoError(t, err)
	assert.JSONEq(t, `{"other":"x"}`, string(unchanged))
	_, err = tokens.swap([]byte(`not json`), now)
	assert.Error(t, err)
}
