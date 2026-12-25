package egress

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/kastl-dev/kastl/internal/seed"
)

// The ChatGPT login of OpenAI's Codex (credentials with service codex). Like Claude's
// (claude.go) the real tokens stay in the token store on the host and Codex in the VM holds
// placeholders in ~/.codex/auth.json. The differences:
//
//   - Codex decodes its tokens (JWTs, it never checks the signature): the placeholders are
//     unsigned JWTs. The one of the ID token names the account and plan, but not the e-mail
//     address. The real ID token stays on the host too: it can be exchanged for an API key.
//   - The access token placeholder has no expiry, so it is the same for every login. Codex
//     therefore does not refresh in time: the proxy does it before it uses the token.
//   - chatgpt.com serves the whole ChatGPT account. The access token goes only to the paths
//     Codex needs for its models (codexPathAllowed).
const (
	// CodexAccessPlaceholder is the access token in the VM: header {"alg":"none","typ":"JWT"},
	// payload {"https://api.openai.com/auth":{}} and codexSignature.
	CodexAccessPlaceholder = codexJWTHeader + ".eyJodHRwczovL2FwaS5vcGVuYWkuY29tL2F1dGgiOnt9fQ." + codexSignature
	// CodexRefreshPlaceholder is the refresh token in the VM.
	CodexRefreshPlaceholder = "rt_kastl-placeholder"

	codexJWTHeader = "eyJhbGciOiJub25lIiwidHlwIjoiSldUIn0"
	// codexSignature takes the place of the signature of a JWT; the agent recognizes the
	// files kastl wrote by it.
	codexSignature = "kastl-placeholder"
	// codexAuthClaim is the claim with the account in OpenAI's tokens.
	codexAuthClaim = "https://api.openai.com/auth"

	codexAuthHost    = "auth.openai.com"
	codexBackendHost = "chatgpt.com"
	codexTokenPath   = "/oauth/token"
	codexRevokePath  = "/oauth/revoke"
	codexCheckPath   = "/backend-api/wham/accounts/check"

	// codexAccountHeader and codexFedrampHeader name the account of a request's token.
	codexAccountHeader = "ChatGPT-Account-ID"
	codexFedrampHeader = "X-OpenAI-Fedramp"

	// codexClientID is Codex's public OAuth client, for logins stored without theirs.
	codexClientID = "app_EMoamEEZ73f0CkXaXp7hrann"

	// codexRefreshMargin is how long the access token must still be valid to be used
	// without a refresh.
	codexRefreshMargin = 5 * time.Minute
	// codexRefreshPause is the least time between refreshes because of a 401 and after a
	// failed one: the VM can provoke both.
	codexRefreshPause = time.Minute
	// codexDefaultLifetime is assumed for an access token that does not tell its expiry.
	codexDefaultLifetime = time.Hour
)

var (
	// errCodexNotLoggedIn is returned when no login is stored (any more).
	errCodexNotLoggedIn = errors.New("not logged in: run codex login in the VM")
	// errCodexPaused is returned for an expired token while the next refresh has to wait.
	errCodexPaused = errors.New("the last refresh of the login failed, waiting before the next one")
)

// codexLogin is the adapter of a Codex credential in the proxy.
type codexLogin struct {
	loginState

	// Guarded by loginState.mu:
	rejected string    // access token the backend answered with 401
	refused  string    // refresh token the token endpoint refused without calling it dead
	pause    time.Time // no refresh because of a 401 or after a failure before this
}

// codexIdentity returns the token that describes the account of tokens: the ID token, or the
// access token, which names the account as well, if the login has none.
func codexIdentity(tokens *LoginTokens) string {
	if tokens.IDToken != "" {
		return tokens.IDToken
	}
	return tokens.AccessToken
}

// SeedCodexLogin returns the Codex login for the seed of a new VM (placeholders), or nil if
// the store holds none for name.
func (s TokenStore) SeedCodexLogin(name string) (*seed.CodexLogin, error) {
	tokens, err := s.Load(name)
	if err != nil || tokens == nil {
		return nil, err
	}
	account, _ := codexAccount(codexIdentity(tokens))["chatgpt_account_id"].(string)
	return &seed.CodexLogin{
		IDToken:      codexIDPlaceholder(codexIdentity(tokens)),
		AccessToken:  CodexAccessPlaceholder,
		RefreshToken: CodexRefreshPlaceholder,
		AccountID:    account,
	}, nil
}

// jwtClaims returns the payload of a JWT without checking it, or nil if it is none.
func jwtClaims(token string) map[string]any {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil
	}
	data, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var claims map[string]any
	_ = json.Unmarshal(data, &claims) // Not JSON: no claims.
	return claims
}

// codexAccount returns the account described by a token of OpenAI.
func codexAccount(token string) map[string]any {
	account, _ := jwtClaims(token)[codexAuthClaim].(map[string]any)
	return account
}

// codexIDPlaceholder returns the ID token for the VM: only what Codex needs to know of the
// account.
func codexIDPlaceholder(idToken string) string {
	account := codexAccount(idToken)
	kept := map[string]any{}
	for _, name := range []string{"chatgpt_plan_type", "chatgpt_user_id", "user_id", "chatgpt_account_id", "chatgpt_account_is_fedramp"} {
		value, ok := account[name]
		if ok {
			kept[name] = value
		}
	}
	payload, err := json.Marshal(map[string]any{codexAuthClaim: kept})
	if err != nil {
		payload = []byte("{}") // Cannot happen: the values were decoded from JSON.
	}
	return codexJWTHeader + "." + base64.RawURLEncoding.EncodeToString(payload) + "." + codexSignature
}

// codexPathAllowed reports whether the access token may be sent with a request to the
// backend: only for the models and what Codex asks about the account and its settings, never
// for the rest of the ChatGPT account (conversations, files, connected apps). Paths a server
// might normalize to another one are refused.
func codexPathAllowed(method string, target *url.URL) bool {
	escaped := target.EscapedPath()
	if strings.ContainsAny(escaped, `%\;`) || path.Clean(escaped) != strings.TrimSuffix(escaped, "/") {
		return false
	}
	if strings.HasPrefix(escaped, "/backend-api/codex/") {
		return true
	}
	switch escaped {
	case codexCheckPath, "/backend-api/wham/settings/user", "/backend-api/wham/config/bundle", "/backend-api/wham/usage":
		return method == http.MethodGet
	case "/backend-api/wham/statsig/bootstrap":
		return method == http.MethodPost
	default:
		return false
	}
}

// start reports the state. A token due for a refresh is refreshed when it is used.
func (c *codexLogin) start() {
	c.reportState()
}

// permits allows the paths of codexPathAllowed on the backend only.
func (c *codexLogin) permits(req *http.Request, host string) bool {
	return host == codexBackendHost && codexPathAllowed(req.Method, req.URL)
}

// setAccount names the account of the stored login. A running VM keeps the account it learned
// at its start or login, but the stored login may have been replaced since: the backend rejects
// a token sent with another account. If the login names no account the request stays as it is.
func (c *codexLogin) setAccount(header http.Header) {
	tokens, err := c.tokens()
	if err != nil || tokens == nil {
		return // Gone since the token was read; the backend checks the request.
	}
	claims := codexAccount(codexIdentity(tokens))
	account, _ := claims["chatgpt_account_id"].(string)
	if account == "" {
		return
	}
	header.Set(codexAccountHeader, account)
	header.Del(codexFedrampHeader)
	fedramp, _ := claims["chatgpt_account_is_fedramp"].(bool)
	if fedramp {
		header.Set(codexFedrampHeader, "true")
	}
}

// upgradeStatus makes Codex use HTTPS instead of WebSockets at once. It retries after any
// other status.
func (c *codexLogin) upgradeStatus() int {
	return http.StatusUpgradeRequired
}

// masks returns the real tokens to hide from answers.
func (c *codexLogin) masks() []mask {
	tokens, err := c.tokens()
	if err != nil || tokens == nil {
		return nil
	}
	return codexMasks(tokens)
}

// codexMasks returns the masks of tokens.
func codexMasks(tokens *LoginTokens) []mask {
	return []mask{
		{secret: tokens.AccessToken, placeholder: CodexAccessPlaceholder},
		{secret: tokens.RefreshToken, placeholder: CodexRefreshPlaceholder},
		{secret: tokens.IDToken, placeholder: codexIDPlaceholder(codexIdentity(tokens))},
	}
}

// secret returns the access token, refreshed if it is due.
func (c *codexLogin) secret() (string, error) {
	tokens, err := c.tokens()
	if err == nil && tokens == nil {
		err = errCodexNotLoggedIn
	}
	if err != nil {
		c.reportUse(err)
		return "", err
	}
	if !c.due(tokens) {
		c.reportUse(nil)
		return tokens.AccessToken, nil
	}
	tokens, err = c.refresh()
	if err != nil {
		return "", err
	}
	return tokens.AccessToken, nil
}

// due reports whether the access token needs a refresh: it expires soon, or the backend
// rejected it.
func (c *codexLogin) due(tokens *LoginTokens) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rejected == tokens.AccessToken || time.Until(time.UnixMilli(tokens.ExpiresAt)) <= codexRefreshMargin
}

// isRejected reports whether the backend answered the access token with 401.
func (c *codexLogin) isRejected(tokens *LoginTokens) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rejected == tokens.AccessToken
}

// replaceable reports whether a new login may take the place of the stored one: there is none,
// or neither its access token nor its refresh token works. Both are the answers of OpenAI to
// the proxy, a VM cannot provoke them for a login that works.
func (c *codexLogin) replaceable() bool {
	tokens, err := c.tokens()
	if err != nil || tokens == nil {
		return err == nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.refused == tokens.RefreshToken &&
		(c.rejected == tokens.AccessToken || time.Now().UnixMilli() >= tokens.ExpiresAt)
}

// reportUse shows in the status whether the stored login could be used (err nil). Another VM
// or the user may have stored, refreshed or removed it since the last use.
func (c *codexLogin) reportUse(err error) {
	switch {
	case err == nil, errors.Is(err, errCodexNotLoggedIn):
		c.reportState()
	case errors.Is(err, errCodexPaused):
		// The status shows the failure before the pause, which tells more.
	default:
		c.status.credential(c.name, CredentialFailed, err.Error())
	}
}

// refresh refreshes the stored login if it is due and returns it. All VMs share the login and
// the refresh token changes with every refresh, so it runs under the lock of the store.
func (c *codexLogin) refresh() (*LoginTokens, error) {
	unlock, err := c.store.Lock(c.name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	tokens, err := c.refreshLocked()
	c.reportUse(err)
	return tokens, err
}

// refreshLocked does the work of refresh, with the store locked. The request is the proxy's
// own: nothing in it comes from a VM, which so cannot provoke the removal of a login. After a
// failure a token that is still valid stays in use.
func (c *codexLogin) refreshLocked() (*LoginTokens, error) {
	c.forget() // Read the file under the lock: another VM may just have refreshed.
	tokens, err := c.tokens()
	if err != nil {
		return nil, err
	}
	if tokens == nil {
		return nil, errCodexNotLoggedIn
	}
	if !c.due(tokens) {
		return tokens, nil
	}
	valid := time.Now().UnixMilli() < tokens.ExpiresAt
	c.mu.Lock()
	paused := time.Now().Before(c.pause)
	if !paused {
		c.pause = time.Now().Add(codexRefreshPause)
	}
	c.mu.Unlock()
	if paused {
		if valid {
			return tokens, nil
		}
		return nil, errCodexPaused
	}

	clientID := tokens.ClientID
	if clientID == "" {
		clientID = codexClientID
	}
	body, err := json.Marshal(map[string]string{
		"grant_type": "refresh_token", "refresh_token": tokens.RefreshToken, "client_id": clientID,
	})
	if err != nil {
		return nil, fmt.Errorf("encode refresh: %w", err)
	}
	var status int
	var answer []byte
	err = c.checkWritable(tokens)
	if err == nil {
		// Not bound to a guest's request: a lost answer would leave a dead refresh token in
		// the store. The client's timeout bounds the call.
		status, _, answer, err = c.post(context.Background(), "application/json", "kastl", body)
	}
	switch {
	case err != nil:
	case status == http.StatusOK:
		var refreshed *LoginTokens
		refreshed, err = c.storeTokens(answer, tokens, tokens.ClientID)
		if err == nil {
			return refreshed, nil
		}
	case isDeadCodexLogin(status, answer):
		// Revoked or expired: forget the login, so the next codex login in a VM stores a new
		// one.
		err = c.store.Remove(c.name)
		if err != nil {
			return nil, err
		}
		c.forget()
		c.reportState()
		return nil, errCodexNotLoggedIn
	default:
		err = fmt.Errorf("token endpoint answered %d", status)
		if status == http.StatusUnauthorized || status == http.StatusBadRequest {
			c.mu.Lock()
			c.refused = tokens.RefreshToken
			c.mu.Unlock()
		}
	}
	// Again from now on: the attempt may have taken as long as the pause (timeout), and the
	// requests that waited for the lock would each make another one.
	c.mu.Lock()
	c.pause = time.Now().Add(codexRefreshPause)
	c.mu.Unlock()
	if valid {
		c.log.Logf("credential %s: refresh: %v", c.name, err)
		return tokens, nil
	}
	return nil, fmt.Errorf("refresh the login: %w", err)
}

// isDeadCodexLogin reports whether the answer to a refresh says that the refresh token does
// not work any more. The code is in error, error.code or code. Other refusals may come from
// something in between and only allow a new login to replace the stored one (replaceable).
func isDeadCodexLogin(status int, answer []byte) bool {
	if status != http.StatusUnauthorized && status != http.StatusBadRequest {
		return false
	}
	var parsed struct {
		Error any    `json:"error"`
		Code  string `json:"code"`
	}
	_ = json.Unmarshal(answer, &parsed) // Anything else is no such answer.
	code := parsed.Code
	switch value := parsed.Error.(type) {
	case string:
		code = value
	case map[string]any:
		nested, ok := value["code"].(string)
		if ok {
			code = nested
		}
	}
	switch strings.ToLower(code) {
	case "invalid_grant", "token_expired", "refresh_token_expired", "refresh_token_reused", "refresh_token_invalidated":
		return true
	default:
		return false
	}
}

// post sends a request to the token endpoint and returns the answer.
func (c *codexLogin) post(ctx context.Context, contentType, userAgent string, body []byte) (int, http.Header, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+codexAuthHost+codexTokenPath, bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer func() {
		_ = resp.Body.Close() // Read completely below.
	}()
	answer, err := readAnswer(resp)
	if err != nil {
		return 0, nil, nil, err
	}
	return resp.StatusCode, resp.Header, answer, nil
}

// storeTokens stores the tokens of a successful token answer for clientID. previous is the
// login that was refreshed (nil after a code exchange); what the answer leaves out is kept
// from it. An answer without all tokens is an error, it must not reach the VM. Only a refreshed
// login may lack the ID token (codexIdentity).
func (c *codexLogin) storeTokens(answer []byte, previous *LoginTokens, clientID string) (*LoginTokens, error) {
	var parsed struct {
		tokenResponse
		IDToken string `json:"id_token"`
	}
	err := json.Unmarshal(answer, &parsed)
	if err != nil {
		return nil, fmt.Errorf("decode token answer: %w", err)
	}
	tokens := LoginTokens{
		AccessToken: parsed.AccessToken, RefreshToken: parsed.RefreshToken, IDToken: parsed.IDToken, ClientID: clientID,
	}
	if previous != nil {
		if tokens.RefreshToken == "" {
			tokens.RefreshToken = previous.RefreshToken
		}
		if tokens.IDToken == "" {
			tokens.IDToken = previous.IDToken
		}
	}
	if tokens.AccessToken == "" || tokens.RefreshToken == "" || (tokens.IDToken == "" && previous == nil) {
		return nil, errors.New("the token answer has not all tokens")
	}
	lifetime := codexDefaultLifetime
	if parsed.ExpiresIn > 0 {
		lifetime = time.Duration(parsed.ExpiresIn) * time.Second
	}
	tokens.ExpiresAt = time.Now().Add(lifetime).UnixMilli()
	expiry, ok := jwtClaims(tokens.AccessToken)["exp"].(float64)
	if ok {
		tokens.ExpiresAt = int64(expiry) * 1000
	}
	err = c.store.Save(c.name, tokens)
	if err != nil {
		return nil, err
	}
	c.forget()
	c.reportState()
	return &tokens, nil
}

// handle answers requests to the token endpoint, and the revocation of the placeholders: a
// 'codex logout' in one VM must not end the login of all.
func (c *codexLogin) handle(w http.ResponseWriter, req *http.Request, host string) bool {
	if host != codexAuthHost || req.Method != http.MethodPost {
		return false
	}
	target := realmPath(req.URL.Path)
	if target != codexTokenPath && target != codexRevokePath {
		return false
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, maxTokenBody))
	if err != nil {
		http.Error(w, "kastl egress proxy: read token request: "+err.Error(), http.StatusBadRequest)
		return true
	}
	if target == codexRevokePath {
		if bytes.Contains(body, []byte(codexSignature)) {
			writeJSON(w, http.StatusOK, map[string]any{})
			return true
		}
		req.Body = io.NopCloser(bytes.NewReader(body)) // A login of the VM's own.
		return false
	}
	request, err := decodeTokenRequest(req.Header.Get("Content-Type"), body)
	if err != nil {
		http.Error(w, "kastl egress proxy: "+err.Error(), http.StatusBadRequest)
		return true
	}
	switch request.get("grant_type") {
	case "refresh_token":
		if request.get("refresh_token") == CodexRefreshPlaceholder {
			c.handleRefresh(w)
			return true
		}
		c.handleExchange(w, req, request)
	case "authorization_code":
		c.handleExchange(w, req, request)
	default:
		// The exchange of the ID token for an API key, which would be a real secret in the VM.
		// Codex tries it after a login in the browser and works without it.
		codexError(w, http.StatusForbidden, "access_denied", "kastl: only logins and refreshes are supported")
	}
	return true
}

// handleRefresh answers a refresh of the placeholder: from the store, unless it is due.
func (c *codexLogin) handleRefresh(w http.ResponseWriter) {
	tokens, err := c.refresh()
	switch {
	case errors.Is(err, errCodexNotLoggedIn):
		codexError(w, http.StatusUnauthorized, "refresh_token_invalidated", "kastl: not logged in, run codex login again")
	case err != nil:
		hostError(w, c.log, http.StatusBadGateway, c.name, err)
	default:
		answerCodexLogin(w, tokens)
	}
}

// handleExchange answers a code exchange of 'codex login' (or the refresh of a login the VM
// had itself). While a login is stored the VM gets that one: a VM must not swap the account
// under the others. It is refreshed first if it is due: if it turns out not to work any more
// (replaceable), the new login takes its place. Without a stored login the new one is stored.
func (c *codexLogin) handleExchange(w http.ResponseWriter, req *http.Request, request *tokenRequest) {
	unlock, err := c.store.Lock(c.name)
	if err != nil {
		hostError(w, c.log, http.StatusInternalServerError, c.name, err)
		return
	}
	defer unlock()
	tokens, err := c.refreshLocked()
	c.reportUse(err)
	if err == nil && c.isRejected(tokens) {
		err = errors.New("the stored login is rejected and could not be refreshed yet, try again in a minute")
	}
	switch {
	case c.replaceable():
	case err == nil:
		answerCodexLogin(w, tokens)
		return
	default:
		// Not answered with the stored login: 'codex login' would report a success that is none.
		hostError(w, c.log, http.StatusBadGateway, c.name, err)
		return
	}

	body, err := request.encode()
	if err != nil {
		http.Error(w, "kastl egress proxy: "+err.Error(), http.StatusInternalServerError)
		return
	}
	contentType := "application/json"
	if request.form {
		contentType = "application/x-www-form-urlencoded"
	}
	// Not bound to the guest's request, like a refresh.
	status, header, answer, err := c.post(context.WithoutCancel(req.Context()), contentType, req.Header.Get("User-Agent"), body)
	if err != nil {
		http.Error(w, "kastl egress proxy: token endpoint: "+err.Error(), http.StatusBadGateway)
		return
	}
	if status != http.StatusOK {
		// Nothing was sent that the VM does not know, and no tokens were issued.
		w.Header().Set("Content-Type", header.Get("Content-Type"))
		w.WriteHeader(status)
		_, _ = w.Write(answer) // The guest may have gone; nothing to do then.
		return
	}
	var previous *LoginTokens
	if request.get("grant_type") == "refresh_token" {
		// A refresh may leave out what did not change.
		previous = &LoginTokens{RefreshToken: request.get("refresh_token")}
	}
	tokens, err = c.storeTokens(answer, previous, request.get("client_id"))
	if err != nil {
		hostError(w, c.log, http.StatusBadGateway, c.name, err)
		return
	}
	answerCodexLogin(w, tokens)
}

// answerCodexLogin answers a token request with the placeholders of tokens.
func answerCodexLogin(w http.ResponseWriter, tokens *LoginTokens) {
	writeJSON(w, http.StatusOK, map[string]any{
		"id_token":      codexIDPlaceholder(codexIdentity(tokens)),
		"access_token":  CodexAccessPlaceholder,
		"refresh_token": CodexRefreshPlaceholder,
		"token_type":    "Bearer",
		"expires_in":    max(int64(time.Until(time.UnixMilli(tokens.ExpiresAt)).Seconds()), 0),
	})
}

// codexError answers a token request with an error in OpenAI's format.
func codexError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

// answered remembers an access token the backend rejected, so it is refreshed before its
// next use, and checks where the account's requests go.
func (c *codexLogin) answered(resp *http.Response) error {
	if resp.Request.URL.Hostname() != codexBackendHost {
		return nil
	}
	tokens, err := c.tokens()
	if err != nil || tokens == nil || !containsSecret(resp.Request.Header, defaultSecretHeaders(), tokens.AccessToken) {
		return nil // Not sent with the stored login; an unreadable store is reported elsewhere.
	}
	if resp.StatusCode == http.StatusUnauthorized {
		c.mu.Lock()
		c.rejected = tokens.AccessToken
		c.mu.Unlock()
		return nil
	}
	if resp.StatusCode != http.StatusOK || resp.Request.URL.Path != codexCheckPath {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenBody))
	if err != nil {
		return fmt.Errorf("read account: %w", err)
	}
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(data), resp.Body), resp.Body}
	account, _ := codexAccount(codexIdentity(tokens))["chatgpt_account_id"].(string)
	host := codexOtherBackend(data, account)
	note := ""
	if host != "" {
		note = fmt.Sprintf("the workspace uses %s, which kastl does not support: Codex cannot reach its models", host)
	}
	c.setNote(note)
	return nil
}

// codexOtherBackend returns the host Codex uses for the workspace account according to the
// answer of codexCheckPath, or "" if it is the usual one. The login's token never goes to
// another host.
func codexOtherBackend(answer []byte, account string) string {
	var parsed struct {
		Accounts []struct {
			ID     string `json:"id"`
			Origin string `json:"workspace_backend_origin"`
		} `json:"accounts"`
	}
	_ = json.Unmarshal(answer, &parsed) // An unknown format names no other host.
	for _, entry := range parsed.Accounts {
		if entry.ID != account || entry.Origin == "" {
			continue
		}
		origin, err := url.Parse(entry.Origin)
		if err != nil || origin.Hostname() == "" || normalizeHost(origin.Hostname()) == codexBackendHost {
			return ""
		}
		return origin.Hostname()
	}
	return ""
}
