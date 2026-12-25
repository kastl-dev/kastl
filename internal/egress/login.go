package egress

import (
	"compress/gzip"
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

	"github.com/kastl-dev/kastl/internal/config"
)

// maxTokenBody bounds token requests and responses, and other answers a login reads.
const maxTokenBody = 1 << 20

// loginAdapter handles a credential whose secret comes from a login inside the VM (claude.go):
// the VM holds placeholder tokens, the real ones are in the TokenStore on the host.
type loginAdapter interface {
	// start reports the state and does what the stored login still needs, without blocking.
	start()
	// secret returns the access token for the placeholder in a request.
	secret() (string, error)
	// masks returns the real tokens to hide from answers.
	masks() []mask
	// handle answers the requests of the login itself (token endpoint) to host. It returns
	// false for others, which are forwarded.
	handle(w http.ResponseWriter, req *http.Request, host string) bool
	// permits reports whether the access token may be sent with req to host.
	permits(req *http.Request, host string) bool
	// setAccount makes the headers of a request with the access token name its account: the
	// VM may still know the one of an earlier login.
	setAccount(header http.Header)
	// upgradeStatus is the answer to a connection upgrade (WebSocket) with the access token,
	// which the proxy cannot mask and so refuses.
	upgradeStatus() int
	// answered sees the decoded answer to a request that may have carried the access token,
	// before it is masked. It may read the body only if it puts it back.
	answered(resp *http.Response) error
}

// LoginTokens are the real tokens of a login, as stored on the host.
type LoginTokens struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	// ExpiresAt is the expiry of AccessToken (Unix milliseconds).
	ExpiresAt int64    `json:"expiresAt"`
	Scopes    []string `json:"scopes"`
	// ClientID is the OAuth client of the login (from its code exchange). Refreshes the
	// proxy sends use it, never one a VM chooses: a VM could otherwise provoke invalid_grant
	// and so the removal of the login.
	ClientID string `json:"clientId,omitempty"`
	// IDToken describes the account (Codex only; may be missing, see codexIdentity).
	IDToken string `json:"idToken,omitempty"`
	// SubscriptionType is the plan of the account as Claude Code names it, empty if it has
	// none or was not learned yet (PlanKnown). The proxy asks for it itself (learnPlan); a VM
	// cannot set it.
	SubscriptionType string `json:"subscriptionType,omitempty"`
	// PlanKnown tells that the profile endpoint named the plan, or an account without one.
	PlanKnown bool `json:"planKnown,omitempty"`
}

// TokenStore keeps the logins of one service's credentials in a directory, one file per
// credential name, locked across processes (all VMs share it). See NewTokenStore.
type TokenStore struct {
	Dir string
}

// NewTokenStore returns the store for the logins of service below dir
// (state.Roots.CredentialsDir). Each service has its own directory: the overrides of two VMs
// may use the same credential name for different services, and the tokens of one must never
// go to the other. Claude's is dir itself, where its logins have always been.
func NewTokenStore(dir, service string) TokenStore {
	if service == config.ServiceCodex {
		return TokenStore{Dir: filepath.Join(dir, config.ServiceCodex)}
	}
	return TokenStore{Dir: dir}
}

// path returns the file of the credential name.
func (s TokenStore) path(name string) string {
	return filepath.Join(s.Dir, name+".json")
}

// Load returns the stored login of name, or nil if there is none.
func (s TokenStore) Load(name string) (*LoginTokens, error) {
	data, err := os.ReadFile(s.path(name))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read login %s: %w", name, err)
	}
	var tokens LoginTokens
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
func (s TokenStore) Save(name string, tokens LoginTokens) error {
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

// loginState is the part of a login's adapter that does not depend on the service: the
// stored tokens and their state in the status.
type loginState struct {
	name   string
	store  TokenStore
	client *http.Client // upstream, through the proxy's resolver and filter
	status *statusRecorder
	log    *GuestLog // guest-triggered failures (token requests)
	// hint tells the user how to log in.
	hint string

	mu     sync.Mutex
	cached *LoginTokens
	stamp  time.Time // modification time of the cached file
	note   string    // shown with the state while logged in
}

// setNote sets what the status shows while logged in, e.g. a limitation of the account.
func (c *loginState) setNote(note string) {
	c.mu.Lock()
	c.note = note
	c.mu.Unlock()
	c.reportState()
}

// forget drops the cached tokens: the next use reads the file.
func (c *loginState) forget() {
	c.mu.Lock()
	c.cached = nil
	c.mu.Unlock()
}

// tokens returns the stored login, reloaded when the file changed (another VM refreshed).
func (c *loginState) tokens() (*LoginTokens, error) {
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
func (c *loginState) reportState() {
	tokens, err := c.tokens()
	switch {
	case err != nil:
		c.status.credential(c.name, CredentialFailed, err.Error())
	case tokens == nil:
		c.status.credential(c.name, CredentialNotLoggedIn, c.hint)
	default:
		c.mu.Lock()
		note := c.note
		c.mu.Unlock()
		c.status.credential(c.name, CredentialLoggedIn, note)
	}
}

// checkWritable stores tokens, the stored login, once more. Called with the store locked
// before a refresh: the refresh token may work only once, and if the new ones then could not be
// stored (disk full), the login of all VMs would be lost.
func (c *loginState) checkWritable(tokens *LoginTokens) error {
	err := c.store.Save(c.name, *tokens)
	if err != nil {
		return fmt.Errorf("not refreshed, the new tokens could not be stored: %w", err)
	}
	return nil
}

// secret returns the real access token (for the placeholder in API requests).
func (c *loginState) secret() (string, error) {
	c.reportState() // Another VM or the user may have stored or removed the login.
	tokens, err := c.tokens()
	if err != nil {
		return "", err
	}
	if tokens == nil {
		return "", errors.New("not logged in: " + c.hint)
	}
	return tokens.AccessToken, nil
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
