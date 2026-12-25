package egress

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kastl-dev/kastl/internal/seed"
)

// The Claude subscription login of Claude Code (credentials with service claude), modelled
// on Docker Sandboxes' Claude kit: Claude Code in the VM holds placeholder tokens in
// ~/.claude/.credentials.json; the real tokens are in the token store on the host. The
// proxy replaces the access token placeholder in API requests, answers token refreshes
// with the real refresh token on the host, and stores the tokens of a /login in the VM
// (the code exchange passes the proxy), returning placeholders. All VMs share the store:
// one login serves every VM of the user, and a rotating refresh token is used by one
// party only. A /login is stored only while no login is stored (a VM must not swap the
// account under the others); a login whose refresh token is rejected is removed.
const (
	// ClaudeAccessPlaceholder and ClaudeRefreshPlaceholder are the tokens Claude Code in
	// the VM holds (shaped like real ones, which Claude Code expects).
	ClaudeAccessPlaceholder  = "sk-ant-oat01-kastl-placeholder"
	ClaudeRefreshPlaceholder = "sk-ant-ort01-kastl-placeholder"
	// claudeTokenPath is the OAuth token endpoint (on platform.claude.com, formerly
	// console.anthropic.com).
	claudeTokenPath = "/v1/oauth/token"
	// claudeRefreshMargin is how long the stored access token must still be valid to answer
	// a refresh without asking upstream (another VM refreshed meanwhile).
	claudeRefreshMargin = 5 * time.Minute
	// claudeProfileHost and claudeProfilePath are the endpoint that describes the account of
	// an access token.
	claudeProfileHost = "api.anthropic.com"
	claudeProfilePath = "/api/oauth/profile"
	// maxTokenBody bounds token requests and responses, and the profile.
	maxTokenBody = 1 << 20
)

// ClaudeTokens are the real tokens of a Claude login, as stored on the host.
type ClaudeTokens struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	// ExpiresAt is the expiry of AccessToken (Unix milliseconds).
	ExpiresAt int64    `json:"expiresAt"`
	Scopes    []string `json:"scopes"`
	// ClientID is the OAuth client of the login (from its code exchange). Refreshes the
	// proxy sends use it, never one a VM chooses: a VM could otherwise provoke invalid_grant
	// and so the removal of the login.
	ClientID string `json:"clientId,omitempty"`
	// SubscriptionType is the plan of the account as Claude Code names it, empty if it has
	// none or was not learned yet (PlanKnown). The proxy asks for it itself (learnPlan); a VM
	// cannot set it.
	SubscriptionType string `json:"subscriptionType,omitempty"`
	// PlanKnown tells that the profile endpoint answered, also if it named no plan.
	PlanKnown bool `json:"planKnown,omitempty"`
}

// TokenStore keeps the logins of login credentials in a directory, one file per
// credential name, locked across processes (all VMs share it).
type TokenStore struct {
	Dir string
}

// path returns the file of the credential name.
func (s TokenStore) path(name string) string {
	return filepath.Join(s.Dir, name+".json")
}

// Load returns the stored login of name, or nil if there is none.
func (s TokenStore) Load(name string) (*ClaudeTokens, error) {
	data, err := os.ReadFile(s.path(name))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read login %s: %w", name, err)
	}
	var tokens ClaudeTokens
	err = json.Unmarshal(data, &tokens)
	if err != nil {
		return nil, fmt.Errorf("decode login %s: %w", name, err)
	}
	if tokens.AccessToken == "" {
		return nil, nil
	}
	return &tokens, nil
}

// Save stores the login of name.
func (s TokenStore) Save(name string, tokens ClaudeTokens) error {
	data, err := json.Marshal(tokens)
	if err != nil {
		return fmt.Errorf("encode login %s: %w", name, err)
	}
	return writeFileAtomic(s.path(name), data, 0o600)
}

// Remove deletes the stored login of name.
func (s TokenStore) Remove(name string) error {
	err := os.Remove(s.path(name))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove login %s: %w", name, err)
	}
	return nil
}

// Lock locks the login of name across processes until the returned function is called.
func (s TokenStore) Lock(name string) (func(), error) {
	err := os.MkdirAll(s.Dir, 0o700)
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", s.Dir, err)
	}
	file, err := os.OpenFile(filepath.Join(s.Dir, name+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock of login %s: %w", name, err)
	}
	err = unix.Flock(int(file.Fd()), unix.LOCK_EX)
	if err != nil {
		_ = file.Close() // The lock error is the one to report.
		return nil, fmt.Errorf("lock login %s: %w", name, err)
	}
	return func() {
		_ = file.Close() // Closing releases the lock.
	}, nil
}

// SeedLogin returns the login for the seed of a new VM (placeholders, real expiry), or nil
// if the store holds none for name.
func (s TokenStore) SeedLogin(name string) (*seed.ClaudeLogin, error) {
	tokens, err := s.Load(name)
	if err != nil || tokens == nil {
		return nil, err
	}
	return &seed.ClaudeLogin{
		AccessToken:      ClaudeAccessPlaceholder,
		RefreshToken:     ClaudeRefreshPlaceholder,
		ExpiresAt:        tokens.ExpiresAt,
		Scopes:           tokens.Scopes,
		SubscriptionType: tokens.SubscriptionType,
		PlanKnown:        tokens.PlanKnown || tokens.SubscriptionType != "", // Stored before PlanKnown existed.
	}, nil
}

// claudeLogin is the adapter of one Claude credential in the proxy.
type claudeLogin struct {
	name   string
	store  TokenStore
	client *http.Client // upstream, through the proxy's resolver and filter
	status *statusRecorder
	log    *GuestLog // guest-triggered failures (token requests)
	// askProfile allows learnPlan: claudeProfileHost is one of the credential's hosts, the
	// only ones that get its tokens.
	askProfile bool

	mu     sync.Mutex
	cached *ClaudeTokens
	stamp  time.Time // modification time of the cached file
}

// tokens returns the stored login, reloaded when the file changed (another VM refreshed).
func (c *claudeLogin) tokens() (*ClaudeTokens, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	info, err := os.Stat(c.store.path(c.name))
	if errors.Is(err, os.ErrNotExist) {
		c.cached = nil
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("stat login %s: %w", c.name, err)
	}
	if c.cached != nil && info.ModTime().Equal(c.stamp) {
		return c.cached, nil
	}
	tokens, err := c.store.Load(c.name)
	if err != nil {
		return nil, err
	}
	c.cached, c.stamp = tokens, info.ModTime()
	return tokens, nil
}

// reportState updates the credential status from the store.
func (c *claudeLogin) reportState() {
	tokens, err := c.tokens()
	switch {
	case err != nil:
		c.status.credential(c.name, CredentialFailed, err.Error())
	case tokens == nil:
		c.status.credential(c.name, CredentialNotLoggedIn, "run claude in the VM and log in with /login")
	default:
		c.status.credential(c.name, CredentialLoggedIn, "")
	}
}

// secret returns the real access token (for the placeholder in API requests).
func (c *claudeLogin) secret() (string, error) {
	tokens, err := c.tokens()
	if err != nil {
		return "", err
	}
	if tokens == nil {
		return "", errors.New("not logged in: run claude in the VM and log in with /login")
	}
	return tokens.AccessToken, nil
}

// masks returns the real tokens to hide from responses.
func (c *claudeLogin) masks() []mask {
	tokens, err := c.tokens()
	if err != nil || tokens == nil {
		return nil
	}
	return []mask{
		{secret: tokens.AccessToken, placeholder: ClaudeAccessPlaceholder},
		{secret: tokens.RefreshToken, placeholder: ClaudeRefreshPlaceholder},
	}
}

// isTokenRequest reports whether req goes to the OAuth token endpoint, in any spelling of
// its path a server may accept (realmPath).
func isTokenRequest(req *http.Request) bool {
	return req.Method == http.MethodPost && realmPath(req.URL.Path) == claudeTokenPath
}

// tokenRequest is a decoded request to the token endpoint, JSON or form encoded.
type tokenRequest struct {
	form   bool
	fields map[string]any
}

// decodeTokenRequest parses body by its content type.
func decodeTokenRequest(contentType string, body []byte) (*tokenRequest, error) {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		mediaType = "" // No usable content type: the body is parsed as JSON, Claude Code's format.
	}
	if mediaType == "application/x-www-form-urlencoded" {
		values, err := url.ParseQuery(string(body))
		if err != nil {
			return nil, fmt.Errorf("parse token request: %w", err)
		}
		fields := map[string]any{}
		for key := range values {
			fields[key] = values.Get(key)
		}
		return &tokenRequest{form: true, fields: fields}, nil
	}
	var fields map[string]any
	err = json.Unmarshal(body, &fields)
	if err != nil {
		return nil, fmt.Errorf("parse token request: %w", err)
	}
	return &tokenRequest{fields: fields}, nil
}

// get returns a string field.
func (t *tokenRequest) get(key string) string {
	value, _ := t.fields[key].(string)
	return value
}

// encode returns the request body in its original encoding.
func (t *tokenRequest) encode() ([]byte, error) {
	if t.form {
		values := url.Values{}
		for key, value := range t.fields {
			values.Set(key, fmt.Sprint(value))
		}
		return []byte(values.Encode()), nil
	}
	data, err := json.Marshal(t.fields)
	if err != nil {
		return nil, fmt.Errorf("encode token request: %w", err)
	}
	return data, nil
}

// tokenResponse is the part of a token endpoint answer the proxy needs.
type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
}

// handleToken answers a request of the guest to the token endpoint at host: a refresh
// with the placeholder uses the stored login; while a login is stored, any other request
// gets its placeholders; otherwise a successful exchange is stored and answered with
// placeholders.
func (c *claudeLogin) handleToken(w http.ResponseWriter, req *http.Request, host string) {
	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, maxTokenBody))
	if err != nil {
		http.Error(w, "kastl egress proxy: read token request: "+err.Error(), http.StatusBadRequest)
		return
	}
	request, err := decodeTokenRequest(req.Header.Get("Content-Type"), body)
	if err != nil {
		http.Error(w, "kastl egress proxy: "+err.Error(), http.StatusBadRequest)
		return
	}

	unlock, err := c.store.Lock(c.name)
	if err != nil {
		hostError(w, c.log, http.StatusInternalServerError, c.name, err)
		return
	}
	defer unlock()

	ownRefresh := request.get("grant_type") == "refresh_token" && request.get("refresh_token") == ClaudeRefreshPlaceholder
	c.mu.Lock()
	c.cached = nil // Read the file under the lock: another VM may just have refreshed.
	c.mu.Unlock()
	tokens, err := c.tokens()
	if err != nil {
		hostError(w, c.log, http.StatusInternalServerError, c.name, err)
		return
	}
	switch {
	case ownRefresh && tokens == nil:
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":             "invalid_grant",
			"error_description": "kastl: not logged in, log in again with /login",
		})
		return
	case ownRefresh && time.Until(time.UnixMilli(tokens.ExpiresAt)) > claudeRefreshMargin:
		answerStoredLogin(w, tokens)
		return
	case ownRefresh:
		request.fields = ownRefreshFields(request, tokens)
	case tokens != nil:
		// A login is stored: the VM uses it. Storing the exchange of the VM's /login instead
		// would let one VM put a login of its choice (another account) under every VM that
		// shares the credential; switching accounts is a host decision (remove the login).
		answerStoredLogin(w, tokens)
		return
	}

	body, err = request.encode()
	if err != nil {
		http.Error(w, "kastl egress proxy: "+err.Error(), http.StatusInternalServerError)
		return
	}
	// The real tokens sent (the refresh token) must not come back in any answer, also not in
	// an error or after the login was removed.
	sent := c.masks()
	// Not bound to the guest's request: the endpoint may replace the refresh token with this
	// call, and an answer dropped because the guest closed its connection would leave a dead
	// one in the store (the login of every VM lost, the next /login of any VM stored).
	// The client's timeout bounds the call.
	status, header, answer, err := c.forward(context.WithoutCancel(req.Context()), host, req.Header, body)
	if err != nil {
		http.Error(w, "kastl egress proxy: token endpoint: "+err.Error(), http.StatusBadGateway)
		return
	}
	switch {
	case status == http.StatusOK:
		clientID := request.get("client_id")
		if ownRefresh {
			clientID = tokens.ClientID
		}
		answer, err = c.storeAnswer(answer, clientID)
		if err != nil {
			hostError(w, c.log, http.StatusBadGateway, c.name, err)
			return
		}
		go c.learnPlan() // Also after a refresh: the plan may have changed.
	case ownRefresh && tokens.ClientID != "" && isInvalidGrant(answer):
		// The stored refresh token is dead (revoked, expired): forget the login, so the next
		// /login in a VM can store a new one. Only when the request was the proxy's own
		// (stored client, no field of the VM): a VM must not provoke the removal.
		err = c.store.Remove(c.name)
		if err != nil {
			logf("login %s: %v", c.name, err)
		}
		c.mu.Lock()
		c.cached = nil
		c.mu.Unlock()
		c.reportState()
	}
	masks := append(sent, c.masks()...)
	maskHeaders(header, masks)
	for _, m := range masks {
		if m.secret != "" {
			answer = bytes.ReplaceAll(answer, []byte(m.secret), []byte(m.placeholder))
		}
	}
	for name, values := range header {
		w.Header()[name] = values
	}
	w.Header().Del("Content-Length")
	w.Header().Set("Content-Length", strconv.Itoa(len(answer)))
	w.WriteHeader(status)
	_, _ = w.Write(answer) // The guest may have gone; nothing to do then.
}

// ownRefreshFields returns the body of a refresh the proxy sends for the stored login: only
// the fields a refresh needs, with the stored refresh token and client (the VM's only when
// the login has none recorded) and the stored scopes, if the VM asked with scopes.
func ownRefreshFields(request *tokenRequest, tokens *ClaudeTokens) map[string]any {
	fields := map[string]any{
		"grant_type":    "refresh_token",
		"refresh_token": tokens.RefreshToken,
	}
	clientID := tokens.ClientID
	if clientID == "" {
		clientID = request.get("client_id")
	}
	if clientID != "" {
		fields["client_id"] = clientID
	}
	if _, ok := request.fields["scope"]; ok && len(tokens.Scopes) > 0 {
		fields["scope"] = strings.Join(tokens.Scopes, " ")
	}
	return fields
}

// answerStoredLogin answers a token request with the placeholders of the stored login.
func answerStoredLogin(w http.ResponseWriter, tokens *ClaudeTokens) {
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  ClaudeAccessPlaceholder,
		"refresh_token": ClaudeRefreshPlaceholder,
		"expires_in":    max(int64(time.Until(time.UnixMilli(tokens.ExpiresAt)).Seconds()), 0),
		"token_type":    "Bearer",
		"scope":         strings.Join(tokens.Scopes, " "),
	})
}

// isInvalidGrant reports whether a token endpoint answer rejects the grant.
func isInvalidGrant(answer []byte) bool {
	var parsed struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(answer, &parsed) // Anything else is not invalid_grant.
	return parsed.Error == "invalid_grant"
}

// forward sends the token request upstream and returns the answer.
func (c *claudeLogin) forward(ctx context.Context, host string, header http.Header, body []byte) (int, http.Header, []byte, error) {
	upstream, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+host+claudeTokenPath, bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, fmt.Errorf("create request: %w", err)
	}
	for _, name := range []string{"Content-Type", "Accept", "User-Agent", "Anthropic-Beta", "Anthropic-Version"} {
		value := header.Get(name)
		if value != "" {
			upstream.Header.Set(name, value)
		}
	}
	resp, err := c.client.Do(upstream)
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
	header = resp.Header.Clone()
	header.Del("Content-Encoding") // Decoded above.
	header.Del("Content-Length")   // Set again for the rewritten answer.
	return resp.StatusCode, header, answer, nil
}

// readAnswer reads the body of an answer of the token or profile endpoint, decoded. The
// transport asks for no encoding and does not decode (DisableCompression), but a server may
// compress anyway: undecoded, tokens in it could not be stored and masked.
func readAnswer(resp *http.Response) ([]byte, error) {
	var reader io.Reader = resp.Body
	switch encoding := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding"))); encoding {
	case "", "identity":
	case "gzip", "x-gzip":
		decoded, err := gzip.NewReader(resp.Body)
		if err != nil {
			return nil, fmt.Errorf("decode gzip answer: %w", err)
		}
		reader = decoded
	default:
		return nil, fmt.Errorf("answer in content encoding %q cannot be checked for tokens", encoding)
	}
	answer, err := io.ReadAll(io.LimitReader(reader, maxTokenBody+1))
	if err != nil {
		return nil, fmt.Errorf("read answer: %w", err)
	}
	if len(answer) > maxTokenBody {
		// Not cut off: a part of an answer could not be parsed, and so its tokens not hidden.
		return nil, fmt.Errorf("answer larger than %d bytes", maxTokenBody)
	}
	return answer, nil
}

// storeAnswer stores the tokens of a successful token answer and returns the answer with
// placeholders instead of the tokens, recording clientID (the client of the exchange). An
// answer without access token passes unchanged. One that cannot be decoded is refused, like
// a registry's (swapRealmAnswer): it may hold tokens that could not be kept on the host.
func (c *claudeLogin) storeAnswer(answer []byte, clientID string) ([]byte, error) {
	var fields map[string]any
	err := json.Unmarshal(answer, &fields)
	if err != nil {
		return nil, fmt.Errorf("decode token answer: %w", err)
	}
	var parsed tokenResponse
	err = json.Unmarshal(answer, &parsed)
	if err != nil {
		return nil, fmt.Errorf("decode token answer: %w", err)
	}
	if parsed.AccessToken == "" {
		return answer, nil // Not a token answer: nothing to store or hide.
	}
	tokens := ClaudeTokens{
		AccessToken:  parsed.AccessToken,
		RefreshToken: parsed.RefreshToken,
		ExpiresAt:    time.Now().Add(time.Duration(parsed.ExpiresIn) * time.Second).UnixMilli(),
		Scopes:       strings.Fields(parsed.Scope),
		ClientID:     clientID,
	}
	previous, err := c.tokens()
	if err == nil && previous != nil {
		if tokens.ClientID == "" {
			tokens.ClientID = previous.ClientID
		}
		if tokens.RefreshToken == "" {
			tokens.RefreshToken = previous.RefreshToken // Some refreshes keep the token.
		}
		if len(tokens.Scopes) == 0 {
			tokens.Scopes = previous.Scopes
		}
		// Until learnPlan asked again.
		tokens.SubscriptionType, tokens.PlanKnown = previous.SubscriptionType, previous.PlanKnown
	}
	err = c.store.Save(c.name, tokens)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.cached = nil
	c.mu.Unlock()
	c.reportState()

	fields["access_token"] = ClaudeAccessPlaceholder
	if _, ok := fields["refresh_token"]; ok {
		fields["refresh_token"] = ClaudeRefreshPlaceholder
	}
	out, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("encode token answer: %w", err)
	}
	return out, nil
}

// learnMissingPlan asks for the plan of a stored login if it was not learned yet (stored by an
// older kastl, or the question failed). An expired access token is left to the next refresh.
func (c *claudeLogin) learnMissingPlan() {
	tokens, err := c.tokens()
	if err != nil || tokens == nil || tokens.PlanKnown || time.Now().UnixMilli() >= tokens.ExpiresAt {
		return // An unreadable store is reported by reportState.
	}
	c.learnPlan()
}

// learnPlan asks the profile endpoint for the plan of the stored login and records it, for
// the credentials file of the VMs (seed.ClaudeLogin). The proxy asks itself instead of
// reading the answers to the VM's requests, so a VM has no say in it. A failure is only
// logged: the login works without the plan.
func (c *claudeLogin) learnPlan() {
	if !c.askProfile {
		return
	}
	err := c.updatePlan()
	if err != nil {
		c.log.Logf("credential %s: plan of the account: %v", c.name, err)
	}
}

// updatePlan does the work of learnPlan. The store is locked only to save: other VMs do not
// wait for the endpoint.
func (c *claudeLogin) updatePlan() error {
	asked, err := c.store.Load(c.name)
	if err != nil || asked == nil {
		return err
	}
	plan, err := c.fetchPlan(asked.AccessToken)
	if err != nil {
		return err
	}

	unlock, err := c.store.Lock(c.name)
	if err != nil {
		return err
	}
	defer unlock()
	tokens, err := c.store.Load(c.name)
	if err != nil {
		return err
	}
	if tokens == nil || tokens.AccessToken != asked.AccessToken {
		return nil // Removed or replaced meanwhile: whoever did asks again.
	}
	if tokens.PlanKnown && tokens.SubscriptionType == plan {
		return nil
	}
	tokens.SubscriptionType, tokens.PlanKnown = plan, true
	err = c.store.Save(c.name, *tokens)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.cached = nil
	c.mu.Unlock()
	return nil
}

// fetchPlan returns the plan of the account of accessToken, empty for one Claude Code has no
// name for.
func (c *claudeLogin) fetchPlan(accessToken string) (string, error) {
	req, err := http.NewRequest(http.MethodGet, "https://"+claudeProfileHost+claudeProfilePath, nil)
	if err != nil {
		return "", fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() {
		_ = resp.Body.Close() // Read as far as needed.
	}()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("profile endpoint answered %s", resp.Status)
	}
	answer, err := readAnswer(resp)
	if err != nil {
		return "", err
	}
	var profile struct {
		Organization struct {
			Type string `json:"organization_type"`
		} `json:"organization"`
	}
	err = json.Unmarshal(answer, &profile)
	if err != nil {
		return "", fmt.Errorf("decode profile: %w", err)
	}
	return claudePlan(profile.Organization.Type), nil
}

// claudePlan returns Claude Code's name (subscriptionType) of an organization type of the
// profile, or "" for types without a subscription and unknown ones.
func claudePlan(organizationType string) string {
	switch organizationType {
	case "claude_pro":
		return "pro"
	case "claude_max":
		return "max"
	case "claude_team":
		return "team"
	case "claude_enterprise":
		return "enterprise"
	default:
		return ""
	}
}

// writeJSON answers with value as JSON.
func writeJSON(w http.ResponseWriter, status int, value any) {
	data, err := json.Marshal(value)
	if err != nil {
		http.Error(w, "kastl egress proxy: encode answer", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(status)
	_, _ = w.Write(data) // The guest may have gone; nothing to do then.
}
