package egress

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Container registries (Docker registry token authentication, used by Gitea, GHCR, Docker
// Hub, GitLab, Harbor …): a client asks /v2/, gets 401 with
// `WWW-Authenticate: Bearer realm="https://host/v2/token",…`, sends its credentials (here
// Basic with the placeholder, replaced by the proxy) to the realm and gets a token
// ({"token": …} and/or {"access_token": …}, Gitea: valid 24 h), which it then sends as
// Bearer. That token would be a credential in the VM: the proxy answers the realm with a
// placeholder of its own instead and puts the token into later requests to the
// credential's hosts.
const (
	// defaultRealmPath is treated as a realm also before a challenge named it (a proxy
	// restart forgets the realms it saw; clients ask the realm directly with a cached
	// challenge).
	defaultRealmPath = "/v2/token"
	// defaultRegistryTokenLifetime applies to tokens without expires_in.
	defaultRegistryTokenLifetime = 24 * time.Hour
	// maxRegistryTokens bounds the tokens kept per credential (the oldest go first).
	maxRegistryTokens = 256
	// maxRealms bounds the realms learned per credential.
	maxRealms = 16
	// maxRealmAnswer bounds the token answers the proxy rewrites.
	maxRealmAnswer = 1 << 20
)

// registryTokenFields are the fields of token answers that carry tokens.
func registryTokenFields() []string {
	return []string{"token", "access_token", "refresh_token"}
}

// registryTokens are the tokens the registry of one credential handed out, by placeholder.
type registryTokens struct {
	name string

	mu     sync.Mutex
	tokens map[string]registryToken // by placeholder
	realms map[string]bool          // host + path
}

// registryToken is a token of the registry and when the proxy forgets it.
type registryToken struct {
	real    string
	expires time.Time
}

// newRegistryTokens returns the token store of the credential name.
func newRegistryTokens(name string) *registryTokens {
	return &registryTokens{name: name, tokens: map[string]registryToken{}, realms: map[string]bool{}}
}

// learnRealm records the realm a 401 answer from host names, if it lies on hosts (the
// credential's hosts: the secret goes nowhere else).
func (r *registryTokens) learnRealm(header http.Header, hosts []string) {
	for _, value := range header.Values("Www-Authenticate") {
		realm := bearerRealm(value)
		parsed, err := url.Parse(realm)
		if realm == "" || err != nil || parsed.Scheme != "https" || (parsed.Port() != "" && parsed.Port() != "443") {
			continue
		}
		host := normalizeHost(parsed.Hostname())
		if !slices.Contains(hosts, host) {
			continue
		}
		r.mu.Lock()
		if len(r.realms) < maxRealms {
			r.realms[host+realmPath(parsed.Path)] = true
		}
		r.mu.Unlock()
	}
}

// realmMatch says how sure the proxy is that a request asks a registry for a token.
type realmMatch int

const (
	// realmNone is no token request.
	realmNone realmMatch = iota
	// realmLikely is a request shaped like a token request (`service=` in the query, as the
	// token protocol sends it). It catches realms the proxy has not seen a challenge for
	// (after a proxy restart clients use cached challenges), but also other requests, e.g.
	// git's `info/refs?service=git-upload-pack`: only a JSON answer is swapped.
	realmLikely
	// realmKnown is a realm a challenge named, or the usual realm path. An answer that is
	// not a JSON object is refused.
	realmKnown
)

// realmAnswer is the registry whose token endpoint a request asks, and how sure that is.
type realmAnswer struct {
	registry *registryTokens
	match    realmMatch
}

// realmPath returns the form in which realm paths are compared: decoded, cleaned (no
// duplicate or trailing slashes, no dot segments) and in lower case, so no spelling a
// server may take for the realm gets past the comparison (`/v2/%74oken`, `/v2/token/`,
// `//v2/token`). Matching too much only swaps or refuses one answer more.
func realmPath(decoded string) string {
	return strings.ToLower(path.Clean("/" + decoded))
}

// isRealm reports whether a request to the decoded path of host asks the registry for a
// token.
func (r *registryTokens) isRealm(host, decodedPath string, query url.Values) realmMatch {
	normalized := realmPath(decodedPath)
	if normalized == defaultRealmPath {
		return realmKnown
	}
	r.mu.Lock()
	known := r.realms[host+normalized]
	r.mu.Unlock()
	switch {
	case known:
		return realmKnown
	case query.Has("service"):
		return realmLikely
	default:
		return realmNone
	}
}

// isJSON reports whether header declares a JSON body.
func isJSON(header http.Header) bool {
	mediaType, _, err := mime.ParseMediaType(header.Get("Content-Type"))
	return err == nil && (mediaType == "application/json" || strings.HasSuffix(mediaType, "+json"))
}

// bearerRealm returns the realm parameter of a Bearer challenge, or "".
func bearerRealm(challenge string) string {
	scheme, params, ok := strings.Cut(strings.TrimSpace(challenge), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	for params != "" {
		var param string
		param, params = nextChallengeParam(params)
		key, value, ok := strings.Cut(param, "=")
		if ok && strings.EqualFold(strings.TrimSpace(key), "realm") {
			return strings.Trim(strings.TrimSpace(value), `"`)
		}
	}
	return ""
}

// nextChallengeParam splits the first key=value parameter (value quoted or not) off params.
func nextChallengeParam(params string) (string, string) {
	quoted := false
	for i, c := range params {
		switch {
		case c == '"':
			quoted = !quoted
		case c == ',' && !quoted:
			return params[:i], params[i+1:]
		}
	}
	return params, ""
}

// placeholder returns a new placeholder for a token of the registry. It contains no other
// placeholder: "kastl_<name>_registry<hex>_placeholder" holds "kastl_<name>_" but not
// "_placeholder" right after the name, and the hex part has a fixed length.
func (r *registryTokens) placeholder() (string, error) {
	random := make([]byte, 12)
	_, err := rand.Read(random)
	if err != nil {
		return "", fmt.Errorf("generate token placeholder: %w", err)
	}
	return "kastl_" + r.name + "_registry" + hex.EncodeToString(random) + "_placeholder", nil
}

// swap replaces the tokens of a token answer (JSON) with placeholders and keeps them.
func (r *registryTokens) swap(answer []byte, now time.Time) ([]byte, error) {
	var fields map[string]any
	err := json.Unmarshal(answer, &fields)
	if err != nil {
		return nil, fmt.Errorf("decode registry token answer: %w", err)
	}
	lifetime := defaultRegistryTokenLifetime
	expiresIn, ok := fields["expires_in"].(float64)
	if ok && expiresIn > 0 {
		lifetime = time.Duration(expiresIn) * time.Second
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.forgetLocked(now)
	byReal := map[string]string{} // token and access_token are often the same
	for _, key := range registryTokenFields() {
		real, ok := fields[key].(string)
		if !ok || real == "" {
			continue
		}
		placeholder, seen := byReal[real]
		if !seen {
			placeholder, err = r.placeholder()
			if err != nil {
				return nil, err
			}
			byReal[real] = placeholder
			r.tokens[placeholder] = registryToken{real: real, expires: now.Add(lifetime)}
		}
		fields[key] = placeholder
	}
	if len(byReal) == 0 {
		return answer, nil // No token: nothing to keep.
	}
	out, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("encode registry token answer: %w", err)
	}
	return out, nil
}

// forgetLocked drops expired tokens and, above maxRegistryTokens, the oldest.
func (r *registryTokens) forgetLocked(now time.Time) {
	for placeholder, token := range r.tokens {
		if now.After(token.expires) {
			delete(r.tokens, placeholder)
		}
	}
	for len(r.tokens) >= maxRegistryTokens {
		oldest := ""
		for placeholder, token := range r.tokens {
			if oldest == "" || token.expires.Before(r.tokens[oldest].expires) {
				oldest = placeholder
			}
		}
		delete(r.tokens, oldest)
	}
}

// inject replaces the token placeholders in the named request headers and returns masks
// for the tokens (and their Basic encodings).
func (r *registryTokens) inject(header http.Header, names []string, now time.Time) []mask {
	r.mu.Lock()
	tokens := maps.Clone(r.tokens)
	r.mu.Unlock()
	var masks []mask
	for placeholder, token := range tokens {
		if now.After(token.expires) || !containsPlaceholder(header, names, placeholder) {
			continue
		}
		_, encoded := replaceInHeaders(header, names, placeholder, token.real)
		masks = append(masks, mask{secret: token.real, placeholder: placeholder})
		masks = append(masks, encoded...)
	}
	return masks
}

// swapRealmAnswer replaces the tokens in a successful answer of a registry realm. An answer
// that is not a JSON object is refused whatever its content type: the token in it could not
// be kept on the host.
func swapRealmAnswer(resp *http.Response, registry *registryTokens, now time.Time) error {
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxRealmAnswer+1))
	closeErr := resp.Body.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("read registry token answer: %w", err)
	}
	if len(body) > maxRealmAnswer {
		return fmt.Errorf("registry token answer larger than %d bytes", maxRealmAnswer)
	}
	body, err = registry.swap(body, now)
	if err != nil {
		return err
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return nil
}
