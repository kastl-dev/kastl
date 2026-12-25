package egress

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/netip"
	"net/textproto"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/dns/dnsmessage"
)

// echoHandler answers with the request's Authorization and Private-Token headers and
// repeats the query parameter echo (to test masking).
func echoHandler(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("X-Auth", req.Header.Get("Authorization"))
	_, _ = fmt.Fprintf(w, "auth=%s token=%s echo=%s host=%s", req.Header.Get("Authorization"),
		req.Header.Get("Private-Token"), req.URL.Query().Get("echo"), req.Host)
}

// forgedDst is the address a guest connects to; the proxy must ignore it for names.
const forgedDst = "203.0.113.7"

func get(t *testing.T, client *http.Client, rawURL string, header http.Header) (int, string, http.Header) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, rawURL, nil)
	require.NoError(t, err)
	for name, values := range header {
		req.Header[name] = values
	}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(body), resp.Header
}

func TestProxyAllowlist(t *testing.T) {
	pki := newTestPKI(t)
	upstream := pki.startUpstream(t, http.HandlerFunc(echoHandler), "allowed.test", "blocked.test")
	proxy := startProxy(t, Spec{
		Hosts:      [][]string{{"allowed.test", "*.wild.test"}},
		TestHosts:  map[string][]netip.AddrPort{"allowed.test": {upstream}, "blocked.test": {upstream}},
		TestRootCA: pki.rootPath,
	})
	client := proxy.guestClient(t, forgedDst+":443", proxy.guestRoots(t, pki))

	t.Run("allowed host passes unchanged, whatever address the guest used", func(t *testing.T) {
		status, body, _ := get(t, client, "https://allowed.test/", http.Header{"Authorization": {"Bearer mine"}})
		assert.Equal(t, http.StatusOK, status)
		assert.Contains(t, body, "auth=Bearer mine")
	})

	t.Run("blocked host is closed and reported", func(t *testing.T) {
		_, err := client.Get("https://blocked.test/")
		require.Error(t, err)
		assert.Contains(t, hostsOf(proxy.status.snapshot().Blocked), "blocked.test")
	})

	t.Run("TLS without server name is refused", func(t *testing.T) {
		conn := proxy.dialGuest(t, forgedDst+":443")
		err := tls.Client(conn, &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}).Handshake() //nolint:gosec // Only the missing SNI matters.
		assert.Error(t, err)
		assert.Contains(t, hostsOf(proxy.status.snapshot().Blocked), forgedDst+":443 (no TLS server name)")
	})

	t.Run("not TLS on another port is refused", func(t *testing.T) {
		conn := proxy.dialGuest(t, forgedDst+":22")
		_, _ = conn.Write([]byte("SSH-2.0-test\r\n"))
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, err := conn.Read(make([]byte, 1))
		assert.ErrorIs(t, err, io.EOF)
		assert.Contains(t, hostsOf(proxy.status.snapshot().Blocked), forgedDst+":22 (not TLS)")
	})

	t.Run("plain HTTP to a blocked host gets 403", func(t *testing.T) {
		plain := &http.Client{Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
			return proxy.dialGuest(t, forgedDst+":80"), nil
		}}}
		status, body, _ := get(t, plain, "http://blocked.test/", nil)
		assert.Equal(t, http.StatusForbidden, status)
		assert.Contains(t, body, "blocked.test is not allowed by network.internet")
	})

	t.Run("DNS answers allowed names only", func(t *testing.T) {
		answer := queryDNS(t, proxy, "allowed.test.", dnsmessage.TypeA)
		assert.Equal(t, dnsmessage.RCodeSuccess, answer.RCode)
		require.Len(t, answer.Answers, 1)
		assert.Equal(t, upstream.Addr().As4(), answer.Answers[0].Body.(*dnsmessage.AResource).A)

		answer = queryDNS(t, proxy, "allowed.test.", dnsmessage.TypeAAAA)
		assert.Equal(t, dnsmessage.RCodeSuccess, answer.RCode)
		assert.Empty(t, answer.Answers, "the guest has no IPv6")

		answer = queryDNS(t, proxy, "allowed.test.", dnsmessage.TypeTXT)
		assert.Equal(t, dnsmessage.RCodeSuccess, answer.RCode)
		assert.Empty(t, answer.Answers)

		answer = queryDNS(t, proxy, "evil.example.", dnsmessage.TypeA)
		assert.Equal(t, dnsmessage.RCodeNameError, answer.RCode)
		assert.Contains(t, hostsOf(proxy.status.snapshot().Blocked), "evil.example")
	})
}

func TestProxyOpenModeDialsDestination(t *testing.T) {
	// Open mode (credentials without host list): other ports go to the guest's address.
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = backend.Close() })
	go func() {
		conn, err := backend.Accept()
		if err != nil {
			return
		}
		_, _ = conn.Write([]byte("SSH-2.0-server\r\n")) // Server speaks first.
		_ = conn.Close()
	}()
	proxy := startProxy(t, Spec{})
	conn := proxy.dialGuest(t, backend.Addr().String())
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := io.ReadAll(conn)
	require.NoError(t, err)
	assert.Equal(t, "SSH-2.0-server\r\n", string(line))
}

func TestProxyCredentials(t *testing.T) {
	pki := newTestPKI(t)
	var mu sync.Mutex
	var unauthorized bool
	var beforeAnswer func() // runs while the request is upstream
	upstream := pki.startUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		deny := unauthorized
		hook := beforeAnswer
		mu.Unlock()
		if deny {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if hook != nil {
			hook()
		}
		switch req.URL.Path {
		case "/early": // Echoes the secret in a 103 Early Hints answer.
			w.Header().Set("X-Early", req.Header.Get("Authorization"))
			w.WriteHeader(http.StatusEarlyHints)
			w.Header().Del("X-Early")
			_, _ = io.WriteString(w, "final")
			return
		case "/trailer": // Echoes the secret in a trailer.
			w.Header().Set("Trailer", "X-Echo")
			_, _ = io.WriteString(w, "body")
			w.Header().Set("X-Echo", req.Header.Get("Authorization"))
			return
		}
		switch req.URL.Query().Get("encoding") {
		case "gzip": // Compressed although the request asked for nothing.
			w.Header().Set("Content-Encoding", "gzip")
			compressed := gzip.NewWriter(w)
			echoHandler(&writerTo{ResponseWriter: w, writer: compressed}, req)
			_ = compressed.Close()
			return
		case "br":
			w.Header().Set("Content-Encoding", "br")
		}
		echoHandler(w, req)
	}), "api.github.test", "gitlab.test")
	proxy := startProxy(t, Spec{
		Hosts: [][]string{{"api.github.test"}},
		Credentials: []Credential{
			{Name: "github", Hosts: []string{"api.github.test"}, Placeholder: "kastl_github_placeholder"},
			{Name: "gitlab", Hosts: []string{"gitlab.test"}, Headers: []string{"Private-Token"}, Placeholder: "kastl_gitlab_placeholder"},
		},
		TestHosts:  map[string][]netip.AddrPort{"api.github.test": {upstream}, "gitlab.test": {upstream}},
		TestRootCA: pki.rootPath,
	})
	client := proxy.guestClient(t, forgedDst+":443", proxy.guestRoots(t, pki))

	t.Run("waiting for the secret", func(t *testing.T) {
		status, body, _ := get(t, client, "https://api.github.test/", http.Header{"Authorization": {"Bearer kastl_github_placeholder"}})
		assert.Equal(t, http.StatusServiceUnavailable, status)
		assert.Contains(t, body, "credential github is not available")
		assert.NotContains(t, body, "waiting", "the host's error text stays on the host")
	})

	control, err := DialControl(proxy.spec.ControlSocket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = control.Close() })
	require.NoError(t, control.Send(SecretMessage{Name: "github", Secret: "ghp_REAL"}))
	require.NoError(t, control.Send(SecretMessage{Name: "gitlab", Secret: "glpat_REAL"}))
	require.Eventually(t, func() bool {
		secret, _ := proxy.byName["gitlab"].current()
		return secret != ""
	}, 5*time.Second, 10*time.Millisecond)

	t.Run("injected and masked", func(t *testing.T) {
		status, body, header := get(t, client, "https://api.github.test/?echo=ghp_REAL", http.Header{"Authorization": {"Bearer kastl_github_placeholder"}})
		assert.Equal(t, http.StatusOK, status)
		assert.NotContains(t, body, "ghp_REAL", "the guest never sees the secret")
		assert.Contains(t, body, "auth=Bearer kastl_github_placeholder")
		assert.Contains(t, body, "echo=kastl_github_placeholder")
		assert.Equal(t, "Bearer kastl_github_placeholder", header.Get("X-Auth"))
	})

	t.Run("1xx answers and trailers are masked", func(t *testing.T) {
		var early []string
		trace := &httptrace.ClientTrace{Got1xxResponse: func(code int, header textproto.MIMEHeader) error {
			early = append(early, fmt.Sprintf("%d %s", code, header.Get("X-Early")))
			return nil
		}}
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), http.MethodGet, "https://api.github.test/early", nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer kastl_github_placeholder")
		resp, err := client.Do(req)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		assert.Equal(t, []string{"103 Bearer kastl_github_placeholder"}, early)

		req, err = http.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.github.test/trailer", nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer kastl_github_placeholder")
		resp, err = client.Do(req)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, "body", string(body))
		assert.Equal(t, "Bearer kastl_github_placeholder", resp.Trailer.Get("X-Echo"))
	})

	t.Run("compressed answers are decoded and masked", func(t *testing.T) {
		status, body, header := get(t, client, "https://api.github.test/?encoding=gzip&echo=ghp_REAL", http.Header{"Authorization": {"Bearer kastl_github_placeholder"}})
		assert.Equal(t, http.StatusOK, status)
		assert.Empty(t, header.Get("Content-Encoding"))
		assert.Contains(t, body, "echo=kastl_github_placeholder")
		assert.NotContains(t, body, "ghp_REAL")
	})

	t.Run("answers in other encodings are refused", func(t *testing.T) {
		status, body, _ := get(t, client, "https://api.github.test/?encoding=br&echo=ghp_REAL", http.Header{"Authorization": {"Bearer kastl_github_placeholder"}})
		assert.Equal(t, http.StatusBadGateway, status)
		assert.NotContains(t, body, "ghp_REAL")
	})

	t.Run("upgrades with a secret are refused", func(t *testing.T) {
		status, _, _ := get(t, client, "https://api.github.test/", http.Header{
			"Authorization": {"Bearer kastl_github_placeholder"},
			"Connection":    {"Upgrade"},
			"Upgrade":       {"websocket"},
		})
		assert.Equal(t, http.StatusNotImplemented, status)
	})

	t.Run("basic auth (git)", func(t *testing.T) {
		basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:kastl_github_placeholder"))
		status, body, _ := get(t, client, "https://api.github.test/", http.Header{"Authorization": {basic}})
		assert.Equal(t, http.StatusOK, status)
		assert.Contains(t, body, "auth="+basic, "the answer is masked back to the placeholder")
	})

	t.Run("custom header, other credential's host", func(t *testing.T) {
		status, body, _ := get(t, client, "https://gitlab.test/", http.Header{
			"Private-Token": {"kastl_gitlab_placeholder"},
			"Authorization": {"Bearer kastl_github_placeholder"},
		})
		assert.Equal(t, http.StatusOK, status)
		assert.Contains(t, body, "token=kastl_gitlab_placeholder")
		assert.Contains(t, body, "auth=Bearer kastl_github_placeholder", "github's secret never goes to gitlab's host")
	})

	t.Run("host must match the connection", func(t *testing.T) {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://api.github.test/", nil)
		require.NoError(t, err)
		req.Host = "gitlab.test"
		resp, err := client.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusMisdirectedRequest, resp.StatusCode)
	})

	t.Run("401 asks the daemon for a fresh secret", func(t *testing.T) {
		mu.Lock()
		unauthorized = true
		mu.Unlock()
		status, _, _ := get(t, client, "https://api.github.test/", http.Header{"Authorization": {"Bearer kastl_github_placeholder"}})
		assert.Equal(t, http.StatusUnauthorized, status)
		name, err := control.NextRefresh()
		require.NoError(t, err)
		assert.Equal(t, "github", name)
	})

	t.Run("a secret replaced during the request is masked", func(t *testing.T) {
		mu.Lock()
		unauthorized = false
		beforeAnswer = func() { require.NoError(t, proxy.setSecret("github", "ghp_NEW", "")) }
		mu.Unlock()
		t.Cleanup(func() {
			mu.Lock()
			beforeAnswer = nil
			mu.Unlock()
			require.NoError(t, proxy.setSecret("github", "ghp_REAL", ""))
		})
		status, body, _ := get(t, client, "https://api.github.test/", http.Header{"Authorization": {"Bearer kastl_github_placeholder"}})
		assert.Equal(t, http.StatusOK, status)
		assert.NotContains(t, body, "ghp_REAL", "the secret sent, not the current one, is masked")
		assert.Contains(t, body, "auth=Bearer kastl_github_placeholder")
	})

	t.Run("status", func(t *testing.T) {
		states := map[string]CredentialStatus{}
		for _, credential := range proxy.status.snapshot().Credentials {
			states[credential.Name] = credential
		}
		assert.Equal(t, CredentialReady, states["github"].State)
		assert.Positive(t, states["github"].Used)
		assert.Equal(t, CredentialReady, states["gitlab"].State)
	})

	t.Run("failed refresh keeps the secret", func(t *testing.T) {
		require.NoError(t, control.Send(SecretMessage{Name: "github", Error: "gh: not logged in"}))
		require.Eventually(t, func() bool {
			_, errText := proxy.byName["github"].current()
			return errText != ""
		}, 5*time.Second, 10*time.Millisecond)
		secret, _ := proxy.byName["github"].current()
		assert.Equal(t, "ghp_REAL", secret)
		assert.Error(t, proxy.setSecret("unknown", "x", ""))
	})
}

func TestProxyClaudeLogin(t *testing.T) {
	pki := newTestPKI(t)
	var mu sync.Mutex
	var refreshTokensSeen []string
	var apiAuth string
	upstream := pki.startUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if req.URL.Path == claudeTokenPath {
			var body map[string]string
			_ = json.NewDecoder(req.Body).Decode(&body)
			switch body["grant_type"] {
			case "authorization_code":
				writeJSON(w, http.StatusOK, map[string]any{
					"access_token": "sk-ant-oat01-REAL1", "refresh_token": "sk-ant-ort01-REAL1",
					"expires_in": 3600, "scope": "user:inference user:profile", "token_type": "Bearer",
				})
			case "refresh_token":
				refreshTokensSeen = append(refreshTokensSeen, body["refresh_token"])
				if body["client_id"] != "claude-code" || body["refresh_token"] == "sk-ant-ort01-DEAD" {
					// Echoes the token, as OAuth error descriptions may.
					writeJSON(w, http.StatusBadRequest, map[string]string{
						"error": "invalid_grant", "error_description": "rejected " + body["refresh_token"],
					})
					return
				}
				writeJSON(w, http.StatusOK, map[string]any{
					"access_token": "sk-ant-oat01-REAL2", "refresh_token": "sk-ant-ort01-REAL2", "expires_in": 3600,
				})
			default:
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported_grant_type"})
			}
			return
		}
		apiAuth = req.Header.Get("Authorization")
		_, _ = fmt.Fprintf(w, `{"echo":%q}`, apiAuth)
	}), "api.anthropic.test", "platform.claude.test")
	proxy := startProxy(t, Spec{
		Hosts: [][]string{{"github.com"}},
		Credentials: []Credential{{
			Name: "claude", Service: "claude", Hosts: []string{"api.anthropic.test", "platform.claude.test"},
			Placeholder: ClaudeAccessPlaceholder, Login: true,
		}},
		TestHosts: map[string][]netip.AddrPort{
			"api.anthropic.test": {upstream}, "platform.claude.test": {upstream},
		},
		TestRootCA: pki.rootPath,
	})
	client := proxy.guestClient(t, forgedDst+":443", proxy.guestRoots(t, pki))
	store := TokenStore{Dir: proxy.spec.TokenDir}

	postJSON := func(rawURL string, body any) (int, map[string]any) {
		data, err := json.Marshal(body)
		require.NoError(t, err)
		resp, err := client.Post(rawURL, "application/json", strings.NewReader(string(data)))
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		var answer map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&answer))
		return resp.StatusCode, answer
	}

	t.Run("not logged in", func(t *testing.T) {
		assert.Equal(t, CredentialNotLoggedIn, proxy.status.snapshot().Credentials[0].State)
		login, err := store.SeedLogin("claude")
		require.NoError(t, err)
		assert.Nil(t, login)
		status, answer := postJSON("https://platform.claude.test/v1/oauth/token", map[string]string{
			"grant_type": "refresh_token", "refresh_token": ClaudeRefreshPlaceholder,
		})
		assert.Equal(t, http.StatusBadRequest, status)
		assert.Equal(t, "invalid_grant", answer["error"])
	})

	t.Run("login in the VM stores the tokens on the host", func(t *testing.T) {
		status, answer := postJSON("https://platform.claude.test/v1/oauth/token", map[string]string{
			"grant_type": "authorization_code", "code": "abc", "client_id": "claude-code",
		})
		assert.Equal(t, http.StatusOK, status)
		assert.Equal(t, ClaudeAccessPlaceholder, answer["access_token"])
		assert.Equal(t, ClaudeRefreshPlaceholder, answer["refresh_token"])
		tokens, err := store.Load("claude")
		require.NoError(t, err)
		require.NotNil(t, tokens)
		assert.Equal(t, "sk-ant-oat01-REAL1", tokens.AccessToken)
		assert.Equal(t, "sk-ant-ort01-REAL1", tokens.RefreshToken)
		assert.Equal(t, []string{"user:inference", "user:profile"}, tokens.Scopes)
		assert.Equal(t, CredentialLoggedIn, proxy.status.snapshot().Credentials[0].State)

		login, err := store.SeedLogin("claude")
		require.NoError(t, err)
		assert.Equal(t, ClaudeAccessPlaceholder, login.AccessToken)
		assert.Equal(t, tokens.ExpiresAt, login.ExpiresAt)
	})

	t.Run("API calls get the real token, answers are masked", func(t *testing.T) {
		status, body, _ := get(t, client, "https://api.anthropic.test/v1/messages", http.Header{"Authorization": {"Bearer " + ClaudeAccessPlaceholder}})
		assert.Equal(t, http.StatusOK, status)
		mu.Lock()
		assert.Equal(t, "Bearer sk-ant-oat01-REAL1", apiAuth)
		mu.Unlock()
		assert.NotContains(t, body, "REAL1")
		assert.Contains(t, body, ClaudeAccessPlaceholder)
	})

	t.Run("refresh while valid is answered locally", func(t *testing.T) {
		status, answer := postJSON("https://platform.claude.test/v1/oauth/token", map[string]string{
			"grant_type": "refresh_token", "refresh_token": ClaudeRefreshPlaceholder,
		})
		assert.Equal(t, http.StatusOK, status)
		assert.Equal(t, ClaudeAccessPlaceholder, answer["access_token"])
		mu.Lock()
		assert.Empty(t, refreshTokensSeen)
		mu.Unlock()
	})

	t.Run("refresh near expiry uses the real refresh token", func(t *testing.T) {
		tokens, err := store.Load("claude")
		require.NoError(t, err)
		tokens.ExpiresAt = time.Now().Add(time.Minute).UnixMilli()
		require.NoError(t, store.Save("claude", *tokens))

		status, answer := postJSON("https://platform.claude.test/v1/oauth/token", map[string]string{
			"grant_type": "refresh_token", "refresh_token": ClaudeRefreshPlaceholder,
		})
		assert.Equal(t, http.StatusOK, status)
		assert.Equal(t, ClaudeAccessPlaceholder, answer["access_token"])
		assert.Equal(t, ClaudeRefreshPlaceholder, answer["refresh_token"])
		mu.Lock()
		assert.Equal(t, []string{"sk-ant-ort01-REAL1"}, refreshTokensSeen)
		mu.Unlock()
		tokens, err = store.Load("claude")
		require.NoError(t, err)
		assert.Equal(t, "sk-ant-oat01-REAL2", tokens.AccessToken)
		assert.Equal(t, []string{"user:inference", "user:profile"}, tokens.Scopes, "kept from the login")

		_, _, _ = get(t, client, "https://api.anthropic.test/v1/messages", http.Header{"Authorization": {"Bearer " + ClaudeAccessPlaceholder}})
		mu.Lock()
		assert.Equal(t, "Bearer sk-ant-oat01-REAL2", apiAuth, "the new token is used")
		mu.Unlock()
	})

	t.Run("a second login cannot replace the stored one", func(t *testing.T) {
		before, err := store.Load("claude")
		require.NoError(t, err)
		status, answer := postJSON("https://platform.claude.test/v1/oauth/token", map[string]string{
			"grant_type": "authorization_code", "code": "attacker",
		})
		assert.Equal(t, http.StatusOK, status)
		assert.Equal(t, ClaudeAccessPlaceholder, answer["access_token"], "the VM gets the stored login")
		after, err := store.Load("claude")
		require.NoError(t, err)
		assert.Equal(t, before, after)
		status, _ = postJSON("https://platform.claude.test/v1/oauth/token", map[string]string{
			"grant_type": "refresh_token", "refresh_token": "sk-ant-ort01-OTHER",
		})
		assert.Equal(t, http.StatusOK, status)
		after, err = store.Load("claude")
		require.NoError(t, err)
		assert.Equal(t, before, after, "a refresh token of the VM's own changes nothing either")
	})

	t.Run("form encoded refresh", func(t *testing.T) {
		resp, err := client.PostForm("https://platform.claude.test/v1/oauth/token", url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {ClaudeRefreshPlaceholder},
		})
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	})

	t.Run("a VM cannot provoke the removal of the login", func(t *testing.T) {
		tokens, err := store.Load("claude")
		require.NoError(t, err)
		tokens.ExpiresAt = time.Now().UnixMilli() // Due: the refresh goes upstream.
		require.NoError(t, store.Save("claude", *tokens))
		status, answer := postJSON("https://platform.claude.test/v1/oauth/token", map[string]string{
			"grant_type": "refresh_token", "refresh_token": ClaudeRefreshPlaceholder,
			"client_id": "bogus", "extra": "x",
		})
		assert.Equal(t, http.StatusOK, status, "sent with the stored client, not the VM's")
		assert.Equal(t, ClaudeAccessPlaceholder, answer["access_token"])
		after, err := store.Load("claude")
		require.NoError(t, err)
		require.NotNil(t, after)
		assert.Equal(t, "claude-code", after.ClientID)
	})

	t.Run("a rejected refresh token removes the login, a new login stores again", func(t *testing.T) {
		require.NoError(t, store.Save("claude", LoginTokens{
			AccessToken: "sk-ant-oat01-OLD", RefreshToken: "sk-ant-ort01-DEAD", ExpiresAt: time.Now().UnixMilli(), ClientID: "claude-code",
		}))
		status, answer := postJSON("https://platform.claude.test/v1/oauth/token", map[string]string{
			"grant_type": "refresh_token", "refresh_token": ClaudeRefreshPlaceholder,
		})
		assert.Equal(t, http.StatusBadRequest, status)
		assert.Equal(t, "invalid_grant", answer["error"])
		assert.Equal(t, "rejected "+ClaudeRefreshPlaceholder, answer["error_description"], "the echoed real token is masked")
		tokens, err := store.Load("claude")
		require.NoError(t, err)
		assert.Nil(t, tokens)
		assert.Equal(t, CredentialNotLoggedIn, proxy.status.snapshot().Credentials[0].State)

		status, _ = postJSON("https://platform.claude.test/v1/oauth/token", map[string]string{
			"grant_type": "authorization_code", "code": "abc", "client_id": "claude-code",
		})
		assert.Equal(t, http.StatusOK, status)
		tokens, err = store.Load("claude")
		require.NoError(t, err)
		require.NotNil(t, tokens)
		assert.Equal(t, "sk-ant-oat01-REAL1", tokens.AccessToken)
	})

	t.Run("other hosts stay blocked", func(t *testing.T) {
		_, err := client.Get("https://evil.test/")
		assert.Error(t, err)
	})
}

// A refresh may replace the refresh token upstream: its answer is stored also when the guest
// closes its connection meanwhile, or the store would keep a dead token.
func TestProxyClaudeRefreshSurvivesGuestDisconnect(t *testing.T) {
	pki := newTestPKI(t)
	arrived := make(chan struct{})
	release := make(chan struct{})
	upstream := pki.startUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(arrived)
		<-release
		writeJSON(w, http.StatusOK, map[string]any{
			"access_token": "sk-ant-oat01-REAL2", "refresh_token": "sk-ant-ort01-REAL2", "expires_in": 3600,
		})
	}), "platform.claude.test")
	proxy := startProxy(t, Spec{
		Credentials: []Credential{{
			Name: "claude", Service: "claude", Hosts: []string{"platform.claude.test"},
			Placeholder: ClaudeAccessPlaceholder, Login: true,
		}},
		TestHosts:  map[string][]netip.AddrPort{"platform.claude.test": {upstream}},
		TestRootCA: pki.rootPath,
	})
	store := TokenStore{Dir: proxy.spec.TokenDir}
	require.NoError(t, store.Save("claude", LoginTokens{
		AccessToken: "sk-ant-oat01-REAL1", RefreshToken: "sk-ant-ort01-REAL1",
		ExpiresAt: time.Now().UnixMilli(), ClientID: "claude-code",
	}))
	client := proxy.guestClient(t, forgedDst+":443", proxy.guestRoots(t, pki))

	ctx, cancel := context.WithCancel(context.Background())
	failed := make(chan error, 1)
	go func() {
		body := `{"grant_type":"refresh_token","refresh_token":"` + ClaudeRefreshPlaceholder + `"}`
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://platform.claude.test/v1/oauth/token", strings.NewReader(body))
		if err != nil {
			failed <- err
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close() // Not expected: the request is cancelled.
		}
		failed <- err
	}()
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("the refresh did not reach the token endpoint")
	}
	cancel() // The guest goes away while the endpoint works.
	require.Error(t, <-failed)
	time.Sleep(100 * time.Millisecond) // Let the proxy notice.
	close(release)

	require.Eventually(t, func() bool {
		tokens, err := store.Load("claude")
		return err == nil && tokens != nil && tokens.RefreshToken == "sk-ant-ort01-REAL2"
	}, 5*time.Second, 20*time.Millisecond, "the new tokens are stored although the guest is gone")
}

// The proxy learns the plan of a login from the profile endpoint: after a login, after a
// refresh, and at its start for a login stored without one.
func TestProxyClaudePlan(t *testing.T) {
	pki := newTestPKI(t)
	var mu sync.Mutex
	organizationType := "claude_team"
	profileStatus := http.StatusOK
	compress := false
	var profileAuth []string
	upstream := pki.startUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if req.URL.Path == claudeProfilePath {
			profileAuth = append(profileAuth, req.Header.Get("Authorization"))
			if compress {
				w.Header().Set("Content-Encoding", "gzip")
				writer := gzip.NewWriter(w)
				_, _ = io.WriteString(writer, `{"organization":{"organization_type":"`+organizationType+`"}}`)
				_ = writer.Close()
				return
			}
			writeJSON(w, profileStatus, map[string]any{"organization": map[string]string{"organization_type": organizationType}})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"access_token": "sk-ant-oat01-REAL", "refresh_token": "sk-ant-ort01-REAL", "expires_in": 3600,
		})
	}), claudeProfileHost)
	start := func(t *testing.T, tokenDir string) *testProxy {
		return startProxy(t, Spec{
			Credentials: []Credential{{
				Name: "claude", Service: "claude", Hosts: []string{claudeProfileHost},
				Placeholder: ClaudeAccessPlaceholder, Login: true,
			}},
			TokenDir:   tokenDir,
			TestHosts:  map[string][]netip.AddrPort{claudeProfileHost: {upstream}},
			TestRootCA: pki.rootPath,
		})
	}
	planEventually := func(t *testing.T, store TokenStore, want string) {
		t.Helper()
		require.Eventually(t, func() bool {
			login, err := store.SeedLogin("claude")
			return err == nil && login != nil && login.PlanKnown && login.SubscriptionType == want
		}, 5*time.Second, 10*time.Millisecond)
	}
	tokenRequest := func(t *testing.T, proxy *testProxy, body string) {
		t.Helper()
		client := proxy.guestClient(t, forgedDst+":443", proxy.guestRoots(t, pki))
		resp, err := client.Post("https://"+claudeProfileHost+claudeTokenPath, "application/json", strings.NewReader(body))
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
	}

	t.Run("after a login and a refresh", func(t *testing.T) {
		proxy := start(t, "")
		store := TokenStore{Dir: proxy.spec.TokenDir}
		tokenRequest(t, proxy, `{"grant_type":"authorization_code","code":"abc","client_id":"claude-code"}`)
		planEventually(t, store, "team")
		mu.Lock()
		assert.Contains(t, profileAuth, "Bearer sk-ant-oat01-REAL")
		organizationType = "claude_max"
		mu.Unlock()

		tokens, err := store.Load("claude")
		require.NoError(t, err)
		assert.Equal(t, "sk-ant-ort01-REAL", tokens.RefreshToken)
		assert.Equal(t, "claude-code", tokens.ClientID)
		tokens.ExpiresAt = time.Now().UnixMilli() // Due: the refresh goes upstream.
		require.NoError(t, store.Save("claude", *tokens))
		tokenRequest(t, proxy, `{"grant_type":"refresh_token","refresh_token":"`+ClaudeRefreshPlaceholder+`"}`)
		planEventually(t, store, "max")
	})

	t.Run("at the start for a login without one", func(t *testing.T) {
		store := TokenStore{Dir: t.TempDir()}
		require.NoError(t, store.Save("claude", LoginTokens{
			AccessToken: "sk-ant-oat01-OLD", ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
		}))
		start(t, store.Dir)
		planEventually(t, store, "max")
	})

	t.Run("compressed answer", func(t *testing.T) {
		mu.Lock()
		compress = true
		mu.Unlock()
		defer func() {
			mu.Lock()
			compress = false
			mu.Unlock()
		}()
		proxy := start(t, "")
		store := TokenStore{Dir: proxy.spec.TokenDir}
		require.NoError(t, store.Save("claude", LoginTokens{AccessToken: "sk-ant-oat01-REAL", ExpiresAt: 1}))
		require.NoError(t, proxy.logins["claude"].(*claudeLogin).updatePlan())
		planEventually(t, store, "max")
	})

	t.Run("an account without a plan", func(t *testing.T) {
		mu.Lock()
		organizationType = "api"
		mu.Unlock()
		proxy := start(t, "")
		store := TokenStore{Dir: proxy.spec.TokenDir}
		for _, before := range []LoginTokens{
			{AccessToken: "sk-ant-oat01-REAL", ExpiresAt: 1},
			{AccessToken: "sk-ant-oat01-REAL", ExpiresAt: 1, SubscriptionType: "max", PlanKnown: true},
		} {
			require.NoError(t, store.Save("claude", before))
			require.NoError(t, proxy.logins["claude"].(*claudeLogin).updatePlan())
			login, err := store.SeedLogin("claude")
			require.NoError(t, err)
			assert.True(t, login.PlanKnown)
			assert.Empty(t, login.SubscriptionType)
		}
	})

	t.Run("a plan kastl does not know", func(t *testing.T) {
		mu.Lock()
		organizationType = "claude_new"
		mu.Unlock()
		proxy := start(t, "")
		store := TokenStore{Dir: proxy.spec.TokenDir}
		login := proxy.logins["claude"].(*claudeLogin)
		before := LoginTokens{AccessToken: "sk-ant-oat01-REAL", ExpiresAt: 1, SubscriptionType: "max", PlanKnown: true}
		require.NoError(t, store.Save("claude", before))
		require.NoError(t, login.updatePlan())
		seeded, err := store.SeedLogin("claude")
		require.NoError(t, err)
		assert.False(t, seeded.PlanKnown, "the VM keeps the plan its Claude Code wrote")
		assert.Empty(t, seeded.SubscriptionType)

		mu.Lock()
		organizationType = ""
		mu.Unlock()
		require.NoError(t, store.Save("claude", before))
		assert.ErrorContains(t, login.updatePlan(), "no organization type")
		after, err := store.Load("claude")
		require.NoError(t, err)
		assert.Equal(t, &before, after)
	})

	t.Run("a failure keeps the login and its plan", func(t *testing.T) {
		proxy := start(t, "")
		store := TokenStore{Dir: proxy.spec.TokenDir}
		before := LoginTokens{AccessToken: "sk-ant-oat01-REAL", ExpiresAt: 1, SubscriptionType: "pro"}
		require.NoError(t, store.Save("claude", before))
		mu.Lock()
		profileStatus = http.StatusForbidden
		mu.Unlock()
		assert.ErrorContains(t, proxy.logins["claude"].(*claudeLogin).updatePlan(), "403")
		after, err := store.Load("claude")
		require.NoError(t, err)
		assert.Equal(t, &before, after)
	})

	t.Run("no login", func(t *testing.T) {
		proxy := start(t, "")
		assert.NoError(t, proxy.logins["claude"].(*claudeLogin).updatePlan())
	})
}

func TestClaudePlan(t *testing.T) {
	for organizationType, want := range map[string]string{
		"claude_pro": "pro", "claude_max": "max", "claude_team": "team", "claude_enterprise": "enterprise", "api": "",
	} {
		plan, known := claudePlan(organizationType)
		assert.Equal(t, want, plan, organizationType)
		assert.True(t, known, organizationType)
	}
	plan, known := claudePlan("claude_\x1b[31m")
	assert.Empty(t, plan)
	assert.False(t, known)
}

// queryDNS sends a DNS query through the proxy's DNS socket.
func queryDNS(t *testing.T, proxy *testProxy, name string, qtype dnsmessage.Type) dnsmessage.Message {
	t.Helper()
	query := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: 42, RecursionDesired: true},
		Questions: []dnsmessage.Question{{Name: dnsmessage.MustNewName(name), Type: qtype, Class: dnsmessage.ClassINET}},
	}
	packed, err := query.Pack()
	require.NoError(t, err)
	conn, err := net.Dial("unix", proxy.spec.DNSSocket)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.NoError(t, WriteDNSFrame(conn, packed))
	answer, err := ReadDNSFrame(conn)
	require.NoError(t, err)
	var msg dnsmessage.Message
	require.NoError(t, msg.Unpack(answer))
	assert.Equal(t, uint16(42), msg.ID)
	return msg
}

func hostsOf(blocked []BlockedHost) []string {
	var hosts []string
	for _, entry := range blocked {
		hosts = append(hosts, entry.Host)
	}
	return hosts
}

// writerTo is a ResponseWriter whose body goes to writer (to compress it).
type writerTo struct {
	http.ResponseWriter
	writer io.Writer
}

func (w *writerTo) Write(p []byte) (int, error) {
	return w.writer.Write(p)
}

func TestProxyOpenModeWebPorts(t *testing.T) {
	// Open mode: port 80 and TLS to hosts without credential also go to the guest's
	// address (names from /etc/hosts, curl --resolve, protocols other than HTTP), not to
	// the name the proxy would resolve.
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = backend.Close() })
	go func() {
		for {
			conn, err := backend.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Write([]byte("backend\n"))
			_ = conn.Close()
		}
	}()
	addr := netip.MustParseAddrPort(backend.Addr().String())
	proxy := startProxy(t, Spec{
		Credentials: []Credential{{Name: "github", Hosts: []string{"api.github.test"}, Placeholder: "kastl_github_placeholder"}},
		// The guest's destination addresses, redirected to the backend (ports 80/443 need root).
		TestHosts: map[string][]netip.AddrPort{"192.0.2.80": {addr}, "192.0.2.43": {addr}},
	})
	tests := []struct {
		name, dst string
		send      []byte
	}{
		{"port 80 without HTTP", "192.0.2.80:80", []byte("NOT HTTP\r\n\r\n")},
		{"port 80 HTTP to a name the proxy cannot resolve", "192.0.2.80:80", []byte("GET / HTTP/1.1\r\nHost: from-etc-hosts.invalid\r\n\r\n")},
		{"TLS to a name without credential", "192.0.2.43:443", clientHello(t, "from-etc-hosts.invalid")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn := proxy.dialGuest(t, tt.dst)
			_, err := conn.Write(tt.send)
			require.NoError(t, err)
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			answer, err := io.ReadAll(conn)
			require.NoError(t, err)
			assert.Equal(t, "backend\n", string(answer))
		})
	}
}

// clientHello returns the first TLS message of a handshake for serverName.
func clientHello(t *testing.T, serverName string) []byte {
	t.Helper()
	client, server := net.Pipe()
	go func() {
		_ = tls.Client(client, &tls.Config{ServerName: serverName, MinVersion: tls.VersionTLS12}).Handshake() // Ends with the pipe.
	}()
	buf := make([]byte, 64<<10)
	_ = server.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, err := server.Read(buf)
	require.NoError(t, err)
	_ = server.Close()
	_ = client.Close()
	return buf[:n]
}

func TestProxyPlainHTTPEveryRequestChecked(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = fmt.Fprintf(w, "backend host=%s", req.Host)
	}))
	t.Cleanup(backend.Close)
	addr := netip.MustParseAddrPort(backend.Listener.Addr().String())
	proxy := startProxy(t, Spec{
		Hosts:     [][]string{{"allowed.test"}},
		TestHosts: map[string][]netip.AddrPort{"allowed.test": {addr}, "blocked.test": {addr}},
	})
	conn := proxy.dialGuest(t, forgedDst+":80")
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	reader := bufio.NewReader(conn)
	send := func(host string) (int, string) {
		t.Helper()
		_, err := fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: %s\r\n\r\n", host)
		require.NoError(t, err)
		resp, err := http.ReadResponse(reader, nil)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, string(body)
	}

	status, body := send("allowed.test")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, "backend host=allowed.test", body)
	// The same connection, kept alive, for another host: refused, not passed through.
	status, body = send("blocked.test")
	assert.Equal(t, http.StatusForbidden, status)
	assert.Contains(t, body, "blocked.test is not allowed by network.internet")
	assert.Contains(t, hostsOf(proxy.status.snapshot().Blocked), "blocked.test")
}

// A name that resolves to the guest's own address (a server on the host of a nested kastl,
// itself a kastl VM in proxy mode) gets a stand-in: the guest would connect to itself.
func TestProxyHostAtGuestAddress(t *testing.T) {
	own := netip.AddrPortFrom(guestOwnAddress(), 8443)
	listed := startProxy(t, Spec{
		Hosts:     [][]string{{"nested.test"}},
		TestHosts: map[string][]netip.AddrPort{"nested.test": {own}},
	})
	answer := queryDNS(t, listed, "nested.test.", dnsmessage.TypeA)
	require.Len(t, answer.Answers, 1)
	assert.Equal(t, ipv6OnlyStandIn(), netip.AddrFrom4(answer.Answers[0].Body.(*dnsmessage.AResource).A))

	// Without a host list the proxy connects to the address the guest uses: it stays.
	open := startProxy(t, Spec{TestHosts: map[string][]netip.AddrPort{"nested.test": {own}}})
	answer = queryDNS(t, open, "nested.test.", dnsmessage.TypeA)
	require.Len(t, answer.Answers, 1)
	assert.Equal(t, guestOwnAddress(), netip.AddrFrom4(answer.Answers[0].Body.(*dnsmessage.AResource).A))
}

func TestProxyIPv6OnlyHost(t *testing.T) {
	backend, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback: %v", err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	go func() {
		conn, err := backend.Accept()
		if err != nil {
			return
		}
		_, _ = conn.Write([]byte("over IPv6\n"))
		_ = conn.Close()
	}()
	addr := netip.MustParseAddrPort(backend.Addr().String())
	proxy := startProxy(t, Spec{
		Hosts:     [][]string{{"v6only.test"}},
		TestHosts: map[string][]netip.AddrPort{"v6only.test": {addr}},
	})

	answer := queryDNS(t, proxy, "v6only.test.", dnsmessage.TypeA)
	assert.Equal(t, dnsmessage.RCodeSuccess, answer.RCode)
	require.Len(t, answer.Answers, 1, "the guest gets an address although the host has only IPv6")
	standIn := netip.AddrFrom4(answer.Answers[0].Body.(*dnsmessage.AResource).A)
	assert.Equal(t, ipv6OnlyStandIn(), standIn)

	// The guest connects to the stand-in; the proxy connects to the name over IPv6.
	conn := proxy.dialGuest(t, netip.AddrPortFrom(standIn, 443).String())
	_, err = conn.Write(clientHello(t, "v6only.test"))
	require.NoError(t, err)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	got, err := io.ReadAll(conn)
	require.NoError(t, err)
	assert.Equal(t, "over IPv6\n", string(got))
}
