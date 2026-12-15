package egress

import (
	"bytes"
	"encoding/base64"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
)

// defaultSecretHeaders returns the request headers in which placeholders are replaced for every
// credential.
func defaultSecretHeaders() []string {
	return []string{"Authorization", "X-Api-Key"}
}

// credentialState is a credential with its current secret.
type credentialState struct {
	Credential

	mu     sync.Mutex
	secret string
	err    string

	// registry keeps the tokens of a container registry out of the VM (Registry only).
	registry *registryTokens
}

// set stores the secret (or the error fetching it) from the daemon.
func (c *credentialState) set(secret, errText string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if errText != "" {
		c.err = errText
		return // Keep the last secret: a failed refresh need not break a working one.
	}
	c.secret, c.err = secret, ""
}

// current returns the secret and the last error.
func (c *credentialState) current() (string, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.secret, c.err
}

// headers returns the request headers that may carry the placeholder.
func (c *credentialState) headers() []string {
	headers := defaultSecretHeaders()
	for _, header := range c.Headers {
		header = http.CanonicalHeaderKey(header)
		if !slices.Contains(headers, header) {
			headers = append(headers, header)
		}
	}
	return headers
}

// containsPlaceholder reports whether a request header carries placeholder.
func containsPlaceholder(header http.Header, names []string, placeholder string) bool {
	for _, name := range names {
		for _, value := range header.Values(name) {
			if strings.Contains(value, placeholder) || strings.Contains(decodeBasic(value), placeholder) {
				return true
			}
		}
	}
	return false
}

// replaceInHeaders replaces placeholder with secret in the named request headers, also
// inside Basic credentials (user:password, base64), which Git and package managers send.
// It reports whether anything was replaced, and returns masks for the encoded Basic values
// (a server echoing the header must not reveal the secret in base64).
func replaceInHeaders(header http.Header, names []string, placeholder, secret string) (bool, []mask) {
	replaced := false
	var encoded []mask
	for _, name := range names {
		values := header.Values(name)
		if len(values) == 0 {
			continue
		}
		out := make([]string, len(values))
		for i, value := range values {
			out[i] = value
			if strings.Contains(value, placeholder) {
				out[i] = strings.ReplaceAll(value, placeholder, secret)
				replaced = true
				continue
			}
			decoded := decodeBasic(value)
			if strings.Contains(decoded, placeholder) {
				scheme, original, _ := strings.Cut(value, " ")
				real := base64.StdEncoding.EncodeToString([]byte(strings.ReplaceAll(decoded, placeholder, secret)))
				out[i] = scheme + " " + real
				encoded = append(encoded, mask{secret: real, placeholder: strings.TrimSpace(original)})
				replaced = true
			}
		}
		header[http.CanonicalHeaderKey(name)] = out
	}
	return replaced, encoded
}

// decodeBasic returns the decoded credentials of a "Basic <base64>" header value, or "".
func decodeBasic(value string) string {
	scheme, encoded, ok := strings.Cut(value, " ")
	if !ok || !strings.EqualFold(scheme, "Basic") {
		return ""
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return ""
	}
	return string(decoded)
}

// maskHeaders replaces each secret with its placeholder in response headers.
func maskHeaders(header http.Header, masks []mask) {
	for name, values := range header {
		for i, value := range values {
			for _, m := range masks {
				if m.secret == "" {
					continue // Would insert the placeholder between all characters.
				}
				value = strings.ReplaceAll(value, m.secret, m.placeholder)
			}
			header[name][i] = value
		}
	}
}

// mask replaces secret with placeholder in what reaches the guest.
type mask struct {
	secret, placeholder string
}

// maskingReader replaces secrets with their placeholders in a stream. It holds back a tail
// that may be the start of a secret until more data arrives, so a secret split across reads
// is still found.
type maskingReader struct {
	src   io.ReadCloser
	masks []byteMask
	keep  int

	pending []byte // read but not yet masked/returned
	out     []byte // masked, ready to return
	err     error
}

// byteMask is a mask as bytes, converted once per answer.
type byteMask struct {
	secret, placeholder []byte
}

// newMaskingReader wraps src; masks with empty secrets and duplicates are ignored.
func newMaskingReader(src io.ReadCloser, masks []mask) io.ReadCloser {
	var active []byteMask
	seen := map[string]bool{}
	keep := 0
	for _, m := range masks {
		if m.secret == "" || seen[m.secret] {
			continue
		}
		seen[m.secret] = true
		active = append(active, byteMask{secret: []byte(m.secret), placeholder: []byte(m.placeholder)})
		keep = max(keep, len(m.secret)-1)
	}
	if len(active) == 0 {
		return src
	}
	return &maskingReader{src: src, masks: active, keep: keep}
}

// Read returns the masked stream, holding back a tail that may start a secret.
func (r *maskingReader) Read(p []byte) (int, error) {
	for len(r.out) == 0 {
		if r.err != nil {
			if len(r.pending) > 0 {
				r.out = r.maskAll(r.pending)
				r.pending = nil
				continue
			}
			return 0, r.err
		}
		buf := make([]byte, 32<<10)
		n, err := r.src.Read(buf)
		r.pending = append(r.pending, buf[:n]...)
		r.err = err
		if err != nil {
			continue
		}
		// Return all but a tail that may be the start of a secret continuing in the next
		// read. Holding back only such a tail keeps streams (server-sent events) flowing.
		masked := r.maskAll(r.pending)
		cut := len(masked) - r.secretStart(masked)
		r.out = masked[:cut]
		r.pending = slices.Clone(masked[cut:])
	}
	n := copy(p, r.out)
	r.out = r.out[n:]
	return n, nil
}

// secretStart returns the length of the longest tail of data (shorter than a secret) that
// is the start of a secret. Only positions holding a secret's first byte are compared.
func (r *maskingReader) secretStart(data []byte) int {
	longest := 0
	for _, m := range r.masks {
		window := min(len(m.secret)-1, len(data))
		if window <= longest {
			continue // Cannot beat what was found.
		}
		start := len(data) - window
		for start < len(data)-longest {
			i := bytes.IndexByte(data[start:len(data)-longest], m.secret[0])
			if i < 0 {
				break
			}
			tail := data[start+i:]
			if bytes.HasPrefix(m.secret, tail) {
				longest = len(tail)
				break // Later positions give shorter tails.
			}
			start += i + 1
		}
	}
	return longest
}

// maskAll replaces every secret in data.
func (r *maskingReader) maskAll(data []byte) []byte {
	for _, m := range r.masks {
		data = bytes.ReplaceAll(data, m.secret, m.placeholder)
	}
	return data
}

// Close closes the source.
func (r *maskingReader) Close() error {
	return r.src.Close()
}
