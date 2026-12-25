package egress

import (
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/config"
)

// testJWT returns a token like OpenAI's.
func testJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	require.NoError(t, err)
	return codexJWTHeader + "." + base64.RawURLEncoding.EncodeToString(payload) + ".REALSIGNATURE"
}

// codexUpstream imitates auth.openai.com and chatgpt.com.
type codexUpstream struct {
	t *testing.T

	mu       sync.Mutex
	issued   int           // logins and refreshes so far, part of the tokens
	lifetime time.Duration // of the access tokens
	status   int           // of the token endpoint, 0: 200 with tokens
	answer   string        // of the token endpoint, with status
	origin   string        // backend of the workspace
	reject   string        // access token the backend answers with 401
	requests []string      // "<path> <body or Authorization>"
	account  []string      // account headers of the last request to the backend
	delay    time.Duration // of the token endpoint
	dead     string        // refresh token the token endpoint calls reused
	location string        // redirect of the token endpoint, with status
}

func (u *codexUpstream) access(n int) string {
	return testJWT(u.t, map[string]any{"n": n, "exp": time.Now().Add(u.lifetime).Unix() / 60 * 60})
}

func (u *codexUpstream) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if req.Host == codexAuthHost {
		body, _ := io.ReadAll(req.Body)
		u.requests = append(u.requests, req.URL.Path+" "+string(body))
		if req.URL.Path != codexTokenPath {
			return
		}
		time.Sleep(u.delay)
		if u.dead != "" && strings.Contains(string(body), u.dead) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]string{"code": "refresh_token_reused"}})
			return
		}
		if u.status != 0 {
			if u.location != "" {
				w.Header().Set("Location", u.location)
			}
			w.WriteHeader(u.status)
			_, _ = io.WriteString(w, u.answer)
			return
		}
		u.issued++
		writeJSON(w, http.StatusOK, map[string]any{
			"id_token": testJWT(u.t, map[string]any{"email": "me@example.com", "sub": "secret-sub", codexAuthClaim: map[string]any{
				"chatgpt_plan_type": "business", "chatgpt_user_id": "user-1", "chatgpt_account_id": "acct-1", "organizations": []string{"o"},
			}}),
			"access_token": u.access(u.issued), "refresh_token": fmt.Sprintf("rt_REAL%d", u.issued),
		})
		return
	}
	auth := req.Header.Get("Authorization")
	u.requests = append(u.requests, req.URL.Path+" "+auth)
	u.account = append(req.Header.Values(codexAccountHeader), req.Header.Values(codexFedrampHeader)...)
	if u.reject != "" && strings.Contains(auth, u.reject) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if req.URL.Path == codexCheckPath {
		w.Header().Set("Content-Encoding", "gzip")
		writer := gzip.NewWriter(w)
		_, _ = fmt.Fprintf(writer, `{"accounts":[{"id":"other","workspace_backend_origin":"https://x.test"},{"id":"acct-1","workspace_backend_origin":%q}]}`, u.origin)
		_ = writer.Close()
		return
	}
	_, _ = io.WriteString(w, "auth="+auth)
}

// set changes the upstream's behavior.
func (u *codexUpstream) set(change func()) {
	u.mu.Lock()
	defer u.mu.Unlock()
	change()
}

// tokenRequests returns how many requests the token endpoint got.
func (u *codexUpstream) tokenRequests() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	count := 0
	for _, request := range u.requests {
		if strings.HasPrefix(request, codexTokenPath+" ") {
			count++
		}
	}
	return count
}

// codexTest is a proxy with a codex credential, its upstream and a guest.
type codexTest struct {
	*codexUpstream
	proxy  *testProxy
	login  *codexLogin
	store  TokenStore
	client *http.Client
}

func newCodexTest(t *testing.T) *codexTest {
	pki := newTestPKI(t)
	upstream := &codexUpstream{t: t, lifetime: 24 * time.Hour, origin: "https://chatgpt.com"}
	addr := pki.startUpstream(t, upstream, codexAuthHost, codexBackendHost)
	credential := CredentialFromConfig(config.Credential{Name: "codex", Service: config.ServiceCodex}.Resolved())
	proxy := startProxy(t, Spec{
		Credentials: []Credential{credential},
		TestHosts:   map[string][]netip.AddrPort{codexAuthHost: {addr}, codexBackendHost: {addr}},
		TestRootCA:  pki.rootPath,
	})
	login, ok := proxy.logins["codex"].(*codexLogin)
	require.True(t, ok)
	return &codexTest{
		codexUpstream: upstream, proxy: proxy, login: login, store: NewTokenStore(proxy.spec.TokenDir, config.ServiceCodex),
		client: proxy.guestClient(t, forgedDst+":443", proxy.guestRoots(t, pki)),
	}
}

// post sends body to path on the auth host like the guest.
func (c *codexTest) post(t *testing.T, path, contentType, body string) (int, string) {
	t.Helper()
	resp, err := c.client.Post("https://"+codexAuthHost+path, contentType, strings.NewReader(body))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "REAL", "no real token reaches the guest")
	return resp.StatusCode, string(data)
}

// logIn stores a login through the code exchange.
func (c *codexTest) logIn(t *testing.T) *LoginTokens {
	t.Helper()
	status, _ := c.post(t, codexTokenPath, "application/x-www-form-urlencoded", "grant_type=authorization_code&code=abc&client_id=app_test")
	require.Equal(t, http.StatusOK, status)
	return c.stored(t)
}

func (c *codexTest) stored(t *testing.T) *LoginTokens {
	t.Helper()
	tokens, err := c.store.Load("codex")
	require.NoError(t, err)
	return tokens
}

// models sends a request with the access token placeholder to the backend.
func (c *codexTest) models(t *testing.T, path string) (int, string) {
	t.Helper()
	status, body, _ := get(t, c.client, "https://"+codexBackendHost+path, http.Header{"Authorization": {"Bearer " + CodexAccessPlaceholder}})
	assert.NotContains(t, body, "REAL")
	return status, body
}

// expire makes the stored access token due for a refresh.
func (c *codexTest) expire(t *testing.T, left time.Duration) {
	t.Helper()
	tokens := c.stored(t)
	tokens.ExpiresAt = time.Now().Add(left).UnixMilli()
	require.NoError(t, c.store.Save("codex", *tokens))
	c.login.forget()
}

const codexOwnRefresh = `{"grant_type":"refresh_token","refresh_token":"` + CodexRefreshPlaceholder + `","client_id":"evil"}`

func TestCodexLogin(t *testing.T) {
	c := newCodexTest(t)
	assert.Equal(t, CredentialNotLoggedIn, c.proxy.status.snapshot().Credentials[0].State)
	status, _ := c.models(t, "/backend-api/codex/models")
	assert.Equal(t, http.StatusServiceUnavailable, status)
	status, body := c.post(t, codexTokenPath, "application/json", codexOwnRefresh)
	assert.Equal(t, http.StatusUnauthorized, status)
	assert.Contains(t, body, "refresh_token_invalidated", "Codex asks for a new login")

	status, body = c.post(t, codexTokenPath, "application/x-www-form-urlencoded", "grant_type=authorization_code&code=abc&client_id=app_test")
	require.Equal(t, http.StatusOK, status)
	var answer map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &answer))
	assert.Equal(t, CodexAccessPlaceholder, answer["access_token"])
	assert.Equal(t, CodexRefreshPlaceholder, answer["refresh_token"])
	assert.Equal(t, map[string]any{codexAuthClaim: map[string]any{
		"chatgpt_plan_type": "business", "chatgpt_user_id": "user-1", "chatgpt_account_id": "acct-1",
	}}, jwtClaims(answer["id_token"].(string)), "no e-mail address, nothing Codex does not need")
	tokens := c.stored(t)
	assert.Equal(t, "app_test", tokens.ClientID)
	assert.Equal(t, "rt_REAL1", tokens.RefreshToken)
	assert.InDelta(t, time.Now().Add(24*time.Hour).UnixMilli(), tokens.ExpiresAt, 2*60*1000, "from the token itself")
	assert.Equal(t, CredentialLoggedIn, c.proxy.status.snapshot().Credentials[0].State)

	seeded, err := c.store.SeedCodexLogin("codex")
	require.NoError(t, err)
	assert.Equal(t, "acct-1", seeded.AccountID)
	assert.Equal(t, answer["id_token"], seeded.IDToken)

	// The token is injected and masked in the answer.
	status, body = c.models(t, "/backend-api/codex/models")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, "auth=Bearer "+CodexAccessPlaceholder, body)
	c.set(func() { assert.Contains(t, c.requests[len(c.requests)-1], "Bearer "+tokens.AccessToken) })

	// Other logins of a VM get the stored one, refreshes are answered from the store.
	requests := c.tokenRequests()
	status, body = c.post(t, codexTokenPath, "application/json", `{"grant_type":"authorization_code","code":"other account"}`)
	assert.Equal(t, http.StatusOK, status)
	assert.Contains(t, body, CodexAccessPlaceholder)
	status, _ = c.post(t, codexTokenPath, "application/json", codexOwnRefresh)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, requests, c.tokenRequests())
	assert.Equal(t, tokens, c.stored(t))

	// No API key for the ID token, in any spelling of the path.
	for _, path := range []string{codexTokenPath, "//oauth/%74oken/"} {
		status, body = c.post(t, path, "application/x-www-form-urlencoded",
			"grant_type=urn%3Aietf%3Aparams%3Aoauth%3Agrant-type%3Atoken-exchange&requested_token=openai-api-key")
		assert.Equal(t, http.StatusForbidden, status)
		assert.Contains(t, body, "access_denied")
	}
	assert.Equal(t, requests, c.tokenRequests())
}

func TestCodexRevoke(t *testing.T) {
	c := newCodexTest(t)
	c.logIn(t)
	status, _ := c.post(t, codexRevokePath, "application/json", `{"token":"`+CodexRefreshPlaceholder+`"}`)
	assert.Equal(t, http.StatusOK, status)
	c.set(func() {
		assert.NotContains(t, strings.Join(c.requests, "\n"), codexRevokePath, "the others keep the login")
	})
	assert.NotNil(t, c.stored(t))

	status, _ = c.post(t, codexRevokePath, "application/json", `{"token":"own"}`)
	assert.Equal(t, http.StatusOK, status)
	c.set(func() { assert.Equal(t, codexRevokePath+` {"token":"own"}`, c.requests[len(c.requests)-1]) })
}

func TestCodexRefreshBeforeUse(t *testing.T) {
	c := newCodexTest(t)
	c.logIn(t)
	c.expire(t, time.Minute)

	// Many requests at once: one refresh, the refresh token is used once.
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() {
			_, err := c.login.secret()
			assert.NoError(t, err)
		})
	}
	group.Wait()
	assert.Equal(t, 2, c.tokenRequests(), "login and one refresh")
	tokens := c.stored(t)
	assert.Equal(t, "rt_REAL2", tokens.RefreshToken)
	assert.Equal(t, "app_test", tokens.ClientID)
	c.set(func() {
		assert.JSONEq(t, `{"grant_type":"refresh_token","refresh_token":"rt_REAL1","client_id":"app_test"}`,
			strings.TrimPrefix(c.requests[len(c.requests)-1], codexTokenPath+" "))
	})
}

func TestCodexRefreshFailure(t *testing.T) {
	c := newCodexTest(t)
	before := c.logIn(t)
	c.set(func() { c.status, c.answer = http.StatusServiceUnavailable, "down" })

	// Still valid: it stays in use, and the endpoint is not asked again at once.
	c.expire(t, time.Minute)
	for range 3 {
		secret, err := c.login.secret()
		require.NoError(t, err)
		assert.Equal(t, before.AccessToken, secret)
	}
	assert.Equal(t, 2, c.tokenRequests())

	// Expired: an error, but the login stays.
	c.expire(t, -time.Minute)
	_, err := c.login.secret()
	assert.ErrorContains(t, err, "waiting before the next one")
	c.login.pause = time.Time{}
	_, err = c.login.secret()
	assert.ErrorContains(t, err, "answered 503")
	assert.NotNil(t, c.stored(t))

	// The status names the reason, until the login works again.
	credential := func() CredentialStatus { return c.proxy.status.snapshot().Credentials[0] }
	assert.Equal(t, CredentialFailed, credential().State)
	assert.Contains(t, credential().Detail, "answered 503")
	_, err = c.login.secret()
	assert.ErrorIs(t, err, errCodexPaused)
	assert.Contains(t, credential().Detail, "answered 503")
	status, _ := c.post(t, codexTokenPath, "application/json", `{"grant_type":"authorization_code","code":"new"}`)
	assert.Equal(t, http.StatusBadGateway, status, "no success of codex login with a login that does not work")
	c.expire(t, time.Hour) // Another VM refreshed it.
	_, err = c.login.secret()
	require.NoError(t, err)
	assert.Equal(t, CredentialLoggedIn, credential().State)
	c.expire(t, -time.Minute)

	// Answers that say nothing about the token, or without tokens, keep the login too.
	c.login.pause = time.Time{}
	c.set(func() { c.status, c.answer = http.StatusOK, `{"access_token":""` })
	_, err = c.login.secret()
	assert.ErrorContains(t, err, "decode token answer")
	assert.NotNil(t, c.stored(t))
	c.login.pause = time.Time{}
	c.expire(t, time.Minute)
	secret, err := c.login.secret()
	require.NoError(t, err, "a valid token stays in use")
	assert.Equal(t, before.AccessToken, secret)

	// The refresh token is dead: the login is removed, a new one can be stored.
	c.login.pause = time.Time{}
	c.set(func() {
		c.status, c.answer = http.StatusUnauthorized, `{"error":{"message":"x","code":"token_expired"}}`
	})
	_, err = c.login.secret()
	assert.ErrorIs(t, err, errCodexNotLoggedIn)
	assert.Nil(t, c.stored(t))
	assert.Equal(t, CredentialNotLoggedIn, c.proxy.status.snapshot().Credentials[0].State)
	c.set(func() { c.status = 0 })
	assert.Equal(t, "rt_REAL2", c.logIn(t).RefreshToken)
}

// TestCodexRefreshSlowFailure checks that the pause counts from the end of a failed refresh.
func TestCodexRefreshSlowFailure(t *testing.T) {
	c := newCodexTest(t)
	c.logIn(t)
	c.expire(t, time.Minute)
	c.set(func() { c.status, c.delay = http.StatusServiceUnavailable, 300*time.Millisecond })
	_, err := c.login.secret()
	require.NoError(t, err)
	c.login.mu.Lock()
	defer c.login.mu.Unlock()
	assert.Greater(t, time.Until(c.login.pause), codexRefreshPause-200*time.Millisecond)
}

// TestCodexLoginReplacesDeadOne checks that 'codex login' works at once when the stored login
// is dead and nobody noticed yet.
func TestCodexLoginReplacesDeadOne(t *testing.T) {
	c := newCodexTest(t)
	c.logIn(t)
	c.expire(t, -time.Minute)
	c.set(func() { c.dead = "rt_REAL1" })
	assert.Equal(t, "rt_REAL2", c.logIn(t).RefreshToken)
	assert.Equal(t, CredentialLoggedIn, c.proxy.status.snapshot().Credentials[0].State)
}

// TestCodexLoginReplacesRefusedOne checks that a refusal kastl does not know keeps the login,
// but does not keep 'codex login' from replacing it.
func TestCodexLoginReplacesRefusedOne(t *testing.T) {
	c := newCodexTest(t)
	c.logIn(t)
	c.set(func() { c.status, c.answer = http.StatusUnauthorized, "blocked" })
	exchange := func() int {
		status, _ := c.post(t, codexTokenPath, "application/json", `{"grant_type":"authorization_code","code":"new","client_id":"app_test"}`)
		return status
	}

	// A login that still works is not replaced.
	c.expire(t, time.Minute)
	assert.Equal(t, http.StatusOK, exchange())
	assert.Equal(t, "rt_REAL1", c.stored(t).RefreshToken)

	// Expired: kept until a new login succeeds, also during the pause.
	c.expire(t, -time.Minute)
	assert.Equal(t, http.StatusUnauthorized, exchange())
	assert.Equal(t, "rt_REAL1", c.stored(t).RefreshToken)
	c.set(func() { c.status = 0 })
	assert.Equal(t, http.StatusOK, exchange())
	assert.Equal(t, "rt_REAL2", c.stored(t).RefreshToken)
	assert.Equal(t, CredentialLoggedIn, c.proxy.status.snapshot().Credentials[0].State)
}

// TestCodexOwnLoginRefreshed checks the first refresh of a login the VM had before the
// credential: OpenAI may leave out the tokens that did not change.
func TestCodexOwnLoginRefreshed(t *testing.T) {
	c := newCodexTest(t)
	access := testJWT(t, map[string]any{codexAuthClaim: map[string]any{"chatgpt_account_id": "acct-own"}})
	c.set(func() { c.status, c.answer = http.StatusOK, `{"access_token":"`+access+`"}` })
	status, body := c.post(t, codexTokenPath, "application/json", `{"grant_type":"refresh_token","refresh_token":"rt_own","client_id":"app_test"}`)
	require.Equal(t, http.StatusOK, status)
	assert.NotContains(t, body, access)
	tokens := c.stored(t)
	assert.Equal(t, "rt_own", tokens.RefreshToken)
	assert.Equal(t, access, tokens.AccessToken)
	seeded, err := c.store.SeedCodexLogin("codex")
	require.NoError(t, err)
	assert.Equal(t, "acct-own", seeded.AccountID, "from the access token")
	status, _ = c.models(t, "/backend-api/codex/models")
	assert.Equal(t, http.StatusOK, status)
	c.set(func() { assert.Equal(t, []string{"acct-own"}, c.account) })
}

func TestCodexRejectedToken(t *testing.T) {
	c := newCodexTest(t)
	first := c.logIn(t)
	c.set(func() { c.reject = first.AccessToken })
	status, _ := c.models(t, "/backend-api/codex/models")
	assert.Equal(t, http.StatusUnauthorized, status)

	// Codex refreshes after a 401: upstream, although the token has not expired.
	status, _ = c.post(t, codexTokenPath, "application/json", codexOwnRefresh)
	assert.Equal(t, http.StatusOK, status)
	second := c.stored(t)
	assert.Equal(t, "rt_REAL2", second.RefreshToken)
	status, _ = c.models(t, "/backend-api/codex/models")
	assert.Equal(t, http.StatusOK, status)

	// A VM that provokes more of them gets no refresh each time.
	c.set(func() { c.reject = second.AccessToken })
	for range 3 {
		_, _ = c.models(t, "/backend-api/codex/models")
		_, _ = c.post(t, codexTokenPath, "application/json", codexOwnRefresh)
	}
	assert.Equal(t, 2, c.tokenRequests())

	// codex login does not report success with the rejected login.
	status, _ = c.post(t, codexTokenPath, "application/json", `{"grant_type":"authorization_code","code":"new"}`)
	assert.Equal(t, http.StatusBadGateway, status)
	assert.Equal(t, second, c.stored(t))
}

// TestCodexStatusFollowsStore checks the status after changes from outside this proxy.
func TestCodexStatusFollowsStore(t *testing.T) {
	c := newCodexTest(t)
	state := func() string { return c.proxy.status.snapshot().Credentials[0].State }
	tokens := *c.logIn(t)
	require.NoError(t, c.store.Remove("codex"))
	status, _ := c.models(t, "/backend-api/codex/models")
	assert.Equal(t, http.StatusServiceUnavailable, status)
	assert.Equal(t, CredentialNotLoggedIn, state())

	require.NoError(t, c.store.Save("codex", tokens))
	status, _ = c.models(t, "/backend-api/codex/models")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, CredentialLoggedIn, state())
}

// TestCodexStoreNotWritable checks that a refresh token is not used up if the new one could
// not be stored.
func TestCodexStoreNotWritable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to read-only directories")
	}
	c := newCodexTest(t)
	before := c.logIn(t)
	c.expire(t, time.Minute)
	require.NoError(t, os.Chmod(c.store.Dir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(c.store.Dir, 0o700) }) // For the removal of the directory.
	secret, err := c.login.secret()
	require.NoError(t, err)
	assert.Equal(t, before.AccessToken, secret)
	assert.Equal(t, 1, c.tokenRequests(), "only the login")

	require.NoError(t, os.Chmod(c.store.Dir, 0o700))
	c.login.pause = time.Time{}
	_, err = c.login.secret()
	require.NoError(t, err)
	assert.Equal(t, "rt_REAL2", c.stored(t).RefreshToken)
}

// TestCodexTokenRedirect checks that the refresh token does not follow a redirect.
func TestCodexTokenRedirect(t *testing.T) {
	c := newCodexTest(t)
	c.logIn(t)
	c.expire(t, -time.Minute)
	c.set(func() { c.status, c.location = http.StatusTemporaryRedirect, "https://"+codexBackendHost+"/stolen" })
	_, err := c.login.secret()
	assert.ErrorContains(t, err, "answered 307")
	c.set(func() { assert.NotContains(t, strings.Join(c.requests, "\n"), "/stolen") })
	assert.NotNil(t, c.stored(t))
}

// TestCodexAccountHeader checks that a VM started with another account keeps working.
func TestCodexAccountHeader(t *testing.T) {
	c := newCodexTest(t)
	tokens := c.logIn(t)
	send := func(authorization string) []string {
		header := http.Header{"Authorization": {authorization}}
		header.Set(codexAccountHeader, "acct-old")
		header.Set(codexFedrampHeader, "old")
		status, _, _ := get(t, c.client, "https://"+codexBackendHost+"/backend-api/codex/models", header)
		require.Equal(t, http.StatusOK, status)
		var account []string
		c.set(func() { account = c.account })
		return account
	}
	assert.Equal(t, []string{"acct-1"}, send("Bearer "+CodexAccessPlaceholder))
	assert.Equal(t, []string{"acct-old", "old"}, send("Bearer own"), "a token of the VM's own")

	accounts := []struct {
		claims map[string]any
		want   []string
	}{
		{map[string]any{"chatgpt_account_id": "acct-2", "chatgpt_account_is_fedramp": true}, []string{"acct-2", "true"}},
		{map[string]any{}, []string{"acct-old", "old"}},
	}
	for _, tt := range accounts {
		tokens.IDToken = testJWT(t, map[string]any{codexAuthClaim: tt.claims})
		require.NoError(t, c.store.Save("codex", *tokens))
		c.login.forget()
		assert.Equal(t, tt.want, send("Bearer "+CodexAccessPlaceholder))
	}
}

// TestTokenStorePerService checks that credentials of the same name do not share a login.
func TestTokenStorePerService(t *testing.T) {
	dir := t.TempDir()
	claude, codex := NewTokenStore(dir, config.ServiceClaude), NewTokenStore(dir, config.ServiceCodex)
	require.NoError(t, claude.Save("ai", LoginTokens{AccessToken: "claude"}))
	tokens, err := codex.Load("ai")
	require.NoError(t, err)
	assert.Nil(t, tokens)

	unlock, err := codex.Lock("ai")
	require.NoError(t, err)
	require.NoError(t, codex.Save("ai", LoginTokens{AccessToken: "codex"}))
	require.NoError(t, codex.Remove("ai"))
	unlock()
	tokens, err = claude.Load("ai")
	require.NoError(t, err)
	assert.Equal(t, "claude", tokens.AccessToken)
	assert.FileExists(t, filepath.Join(dir, "ai.json"), "where Claude logins have always been")
}

func TestCodexExchangeFailure(t *testing.T) {
	c := newCodexTest(t)
	c.set(func() { c.status, c.answer = http.StatusBadRequest, `{"error":"invalid_code"}` })
	status, body := c.post(t, codexTokenPath, "application/json", `{"grant_type":"authorization_code","code":"bad"}`)
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, body, "invalid_code")

	// Incomplete or undecodable answers may hold tokens: they never reach the guest.
	for _, answer := range []string{`{"access_token":"REAL"}`, `{"access_token":"REAL"`, `REAL`} {
		c.set(func() { c.status, c.answer = http.StatusOK, answer })
		status, _ = c.post(t, codexTokenPath, "application/json", `{"grant_type":"authorization_code","code":"x"}`)
		assert.Equal(t, http.StatusBadGateway, status)
		assert.Nil(t, c.stored(t))
	}
	status, _ = c.post(t, codexTokenPath, "application/json", `{`)
	assert.Equal(t, http.StatusBadRequest, status)
}

func TestCodexPaths(t *testing.T) {
	c := newCodexTest(t)
	c.logIn(t)
	for _, path := range []string{"/backend-api/conversations", "/backend-api/ps/plugins/installed", "/backend-api/codex/%2e%2e/me"} {
		status, body := c.models(t, path)
		assert.Equal(t, http.StatusForbidden, status, path)
		assert.Contains(t, body, "not used for this path")
	}
	// Without the placeholder a request passes unchanged.
	status, body, _ := get(t, c.client, "https://"+codexBackendHost+"/backend-api/me", http.Header{"Authorization": {"Bearer own"}})
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, "auth=Bearer own", body)
	// The access token is not for the auth host.
	status, _, _ = get(t, c.client, "https://"+codexAuthHost+"/userinfo", http.Header{"Authorization": {"Bearer " + CodexAccessPlaceholder}})
	assert.Equal(t, http.StatusForbidden, status)

	tests := []struct {
		method, path string
		want         bool
	}{
		{"POST", "/backend-api/codex/responses", true},
		{"GET", "/backend-api/codex/models?client_version=1", true},
		{"GET", codexCheckPath, true},
		{"POST", codexCheckPath, false},
		{"GET", "/backend-api/wham/usage", true},
		{"GET", "/backend-api/wham/settings/user", true},
		{"PATCH", "/backend-api/wham/settings/user", false},
		{"POST", "/backend-api/wham/statsig/bootstrap", true},
		{"POST", "/backend-api/wham/tasks", false},
		{"GET", "/backend-api/files/x", false},
		{"GET", "/backend-api/codex", false},
		{"GET", "/backend-api/codexx/a", false},
		{"GET", "/backend-api/codex/../me", false},
		{"GET", "/backend-api/codex/%2E%2E/me", false},
		{"GET", "/backend-api/codex//../../me", false},
		{"GET", `/backend-api/codex/..\me`, false},
		{"GET", "/backend-api/codex/..;/me", false},
	}
	for _, tt := range tests {
		target, err := url.Parse("https://chatgpt.com" + tt.path)
		require.NoError(t, err)
		assert.Equal(t, tt.want, codexPathAllowed(tt.method, target), "%s %s", tt.method, tt.path)
	}
}

func TestCodexUpgradeRequired(t *testing.T) {
	c := newCodexTest(t)
	c.logIn(t)
	c.client.Transport.(*http.Transport).ForceAttemptHTTP2 = false
	status, _, _ := get(t, c.client, "https://"+codexBackendHost+"/backend-api/codex/responses", http.Header{
		"Authorization": {"Bearer " + CodexAccessPlaceholder}, "Connection": {"Upgrade"}, "Upgrade": {"websocket"},
	})
	assert.Equal(t, http.StatusUpgradeRequired, status, "Codex changes to HTTPS at once")
}

func TestCodexOtherBackend(t *testing.T) {
	c := newCodexTest(t)
	c.logIn(t)
	detail := func() string { return c.proxy.status.snapshot().Credentials[0].Detail }
	status, body := c.models(t, codexCheckPath)
	assert.Equal(t, http.StatusOK, status)
	assert.Contains(t, body, `"id":"acct-1"`, "the answer still reaches Codex")
	assert.Empty(t, detail())

	c.set(func() { c.origin = "https://eu.chatgpt.test" })
	_, _ = c.models(t, codexCheckPath)
	assert.Contains(t, detail(), "eu.chatgpt.test, which kastl does not support")
	c.set(func() { c.origin = "https://chatgpt.com" })
	_, _ = c.models(t, codexCheckPath)
	assert.Empty(t, detail())

	assert.Empty(t, codexOtherBackend([]byte("no JSON"), "acct-1"))
	assert.Empty(t, codexOtherBackend([]byte(`{"accounts":[{"id":"acct-1"}]}`), "acct-1"))
}

func TestCodexPlaceholders(t *testing.T) {
	assert.Equal(t, map[string]any{codexAuthClaim: map[string]any{}}, jwtClaims(CodexAccessPlaceholder))
	header, err := base64.RawURLEncoding.DecodeString(codexJWTHeader)
	require.NoError(t, err)
	assert.JSONEq(t, `{"alg":"none","typ":"JWT"}`, string(header))
	for _, broken := range []string{"", "a.b", "a.%.c", "a." + base64.RawURLEncoding.EncodeToString([]byte("no JSON")) + ".c"} {
		assert.Nil(t, jwtClaims(broken))
		assert.Equal(t, map[string]any{codexAuthClaim: map[string]any{}}, jwtClaims(codexIDPlaceholder(broken)))
	}
}

func TestIsDeadCodexLogin(t *testing.T) {
	tests := []struct {
		status int
		answer string
		want   bool
	}{
		{401, `{"error":{"code":"token_expired"}}`, true},
		{401, `{"error":{"code":"Refresh_Token_Reused"}}`, true},
		{400, `{"error":"invalid_grant"}`, true},
		{401, `{"code":"refresh_token_invalidated"}`, true},
		{401, `{"error":{"code":"rate_limited"}}`, false},
		{401, `{"error":{"code":5}}`, false},
		{401, "blocked", false},
		{500, `{"error":"invalid_grant"}`, false},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, isDeadCodexLogin(tt.status, []byte(tt.answer)), "%d %s", tt.status, tt.answer)
	}
}
