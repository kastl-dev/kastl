package egress

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/config"
)

func TestPolicyAllowed(t *testing.T) {
	tests := []struct {
		name   string
		policy Policy
		host   string
		want   bool
	}{
		{"open", Policy{}, "anything.example", true},
		{"open empty host", Policy{}, "", false},
		{"listed", Policy{Lists: [][]string{{"github.com"}}}, "github.com", true},
		{"case and dot", Policy{Lists: [][]string{{"github.com"}}}, "GitHub.COM.", true},
		{"not listed", Policy{Lists: [][]string{{"github.com"}}}, "gitlab.com", false},
		{"wildcard", Policy{Lists: [][]string{{"*.github.com"}}}, "api.github.com", true},
		{"wildcard deep", Policy{Lists: [][]string{{"*.github.com"}}}, "a.b.github.com", true},
		{"wildcard not apex", Policy{Lists: [][]string{{"*.github.com"}}}, "github.com", false},
		{"every layer", Policy{Lists: [][]string{{"*.github.com"}, {"api.github.com"}}}, "api.github.com", true},
		{"one layer misses", Policy{Lists: [][]string{{"*.github.com"}, {"api.github.com"}}}, "raw.github.com", false},
		{"always", Policy{Lists: [][]string{{"github.com"}}, Always: []string{"api.anthropic.com"}}, "api.anthropic.com", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.policy.Allowed(tt.host))
		})
	}
}

func TestPeekServerName(t *testing.T) {
	// Capture a real ClientHello.
	client, server := net.Pipe()
	go func() {
		_ = tls.Client(client, &tls.Config{ServerName: "api.example.com", MinVersion: tls.VersionTLS12}).Handshake()
	}()
	r := bufio.NewReaderSize(server, maxPeek)
	name, err := peekServerName(r)
	require.NoError(t, err)
	assert.Equal(t, "api.example.com", name)
	// Nothing was consumed: the ClientHello still starts the stream.
	head, err := r.Peek(1)
	require.NoError(t, err)
	assert.Equal(t, byte(22), head[0])
	_ = client.Close()

	t.Run("one byte at a time", func(t *testing.T) {
		var hello bytes.Buffer
		c, s := net.Pipe()
		go func() {
			_ = tls.Client(c, &tls.Config{ServerName: "slow.example.com", MinVersion: tls.VersionTLS12}).Handshake()
		}()
		buf := make([]byte, 64<<10)
		_ = s.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, _ := s.Read(buf)
		hello.Write(buf[:n])
		_ = c.Close()
		r := bufio.NewReaderSize(iotest.OneByteReader(&hello), maxPeek)
		name, err := peekServerName(r)
		require.NoError(t, err)
		assert.Equal(t, "slow.example.com", name)
	})

	t.Run("not TLS", func(t *testing.T) {
		r := bufio.NewReaderSize(strings.NewReader("SSH-2.0-OpenSSH\r\n"), maxPeek)
		_, err := peekServerName(r)
		assert.ErrorIs(t, err, errNotTLS)
	})

	t.Run("truncated", func(t *testing.T) {
		r := bufio.NewReaderSize(strings.NewReader("\x16\x03\x01\x00\x40abc"), maxPeek)
		_, err := peekServerName(r)
		assert.Error(t, err)
	})
}

func TestRequestHost(t *testing.T) {
	tests := []struct{ host, want string }{
		{"example.com", "example.com"},
		{"Example.COM.:8080", "example.com"},
		{"[::1]:80", "::1"},
		{"[::1]", "::1"},
		{"", ""},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, requestHost(&http.Request{Host: tt.host}), tt.host)
	}
}

func TestEnsureCA(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "ca.key")

	_, err := EnsureCA(certPath, keyPath, nil)
	require.ErrorContains(t, err, "without hosts")

	first, err := EnsureCA(certPath, keyPath, []string{"b.example.com", "a.example.com"})
	require.NoError(t, err)
	cert, err := parseCertPEM(first)
	require.NoError(t, err)
	assert.True(t, cert.IsCA)
	assert.True(t, cert.PermittedDNSDomainsCritical)
	assert.Equal(t, []string{"a.example.com", "b.example.com"}, cert.PermittedDNSDomains)
	assert.Len(t, cert.ExcludedIPRanges, 2)
	info, err := os.Stat(keyPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	again, err := EnsureCA(certPath, keyPath, []string{"a.example.com", "b.example.com"})
	require.NoError(t, err)
	assert.Equal(t, first, again, "same hosts: reused")

	changed, err := EnsureCA(certPath, keyPath, []string{"a.example.com"})
	require.NoError(t, err)
	assert.NotEqual(t, first, changed, "other hosts: replaced")

	ca, err := LoadCA(certPath, keyPath)
	require.NoError(t, err)
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(changed)
	verify := func(host string) error {
		leaf, err := ca.Leaf(host)
		require.NoError(t, err)
		cert, err := x509.ParseCertificate(leaf.Certificate[0])
		require.NoError(t, err)
		_, err = cert.Verify(x509.VerifyOptions{DNSName: host, Roots: roots})
		return err
	}
	require.NoError(t, verify("a.example.com"))
	assert.Error(t, verify("evil.example.org"), "name constraints keep the CA to its hosts")

	cached, err := ca.Leaf("a.example.com")
	require.NoError(t, err)
	again2, err := ca.Leaf("a.example.com")
	require.NoError(t, err)
	assert.Same(t, cached, again2)

	t.Run("errors", func(t *testing.T) {
		_, err := LoadCA(filepath.Join(dir, "missing.pem"), keyPath)
		assert.ErrorContains(t, err, "read CA certificate")
		bad := filepath.Join(dir, "bad.key")
		require.NoError(t, os.WriteFile(bad, []byte("nope"), 0o600))
		_, err = LoadCA(certPath, bad)
		assert.ErrorContains(t, err, "not PEM")
	})

	t.Run("a key of another CA is not reused", func(t *testing.T) {
		otherDir := t.TempDir()
		otherCert, otherKey := filepath.Join(otherDir, "ca.pem"), filepath.Join(otherDir, "ca.key")
		_, err := EnsureCA(otherCert, otherKey, []string{"a.example.com"})
		require.NoError(t, err)
		// As after an interrupted replacement: a new key next to the old certificate.
		key, err := os.ReadFile(otherKey)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(keyPath, key, 0o600))
		_, err = LoadCA(certPath, keyPath)
		assert.ErrorContains(t, err, "does not belong")

		replaced, err := EnsureCA(certPath, keyPath, []string{"a.example.com"})
		require.NoError(t, err)
		assert.NotEqual(t, changed, replaced, "same hosts, but the pair is broken: replaced")
		_, err = LoadCA(certPath, keyPath)
		assert.NoError(t, err)
	})
}

func TestReplaceInHeaders(t *testing.T) {
	const placeholder, secret = "kastl_gh_placeholder", "ghp_secret"
	basic := func(s string) string { return "Basic " + base64.StdEncoding.EncodeToString([]byte(s)) }
	tests := []struct {
		name     string
		header   http.Header
		names    []string
		want     http.Header
		replaced bool
	}{
		{
			name:     "bearer",
			header:   http.Header{"Authorization": {"Bearer " + placeholder}},
			names:    defaultSecretHeaders(),
			want:     http.Header{"Authorization": {"Bearer " + secret}},
			replaced: true,
		},
		{
			name:     "basic",
			header:   http.Header{"Authorization": {basic("x-access-token:" + placeholder)}},
			names:    defaultSecretHeaders(),
			want:     http.Header{"Authorization": {basic("x-access-token:" + secret)}},
			replaced: true,
		},
		{
			name:     "token scheme (Gitea)",
			header:   http.Header{"Authorization": {"token " + placeholder}},
			names:    defaultSecretHeaders(),
			want:     http.Header{"Authorization": {"token " + secret}},
			replaced: true,
		},
		{
			name:     "basic with user name (git to Gitea)",
			header:   http.Header{"Authorization": {basic("alice:" + placeholder)}},
			names:    defaultSecretHeaders(),
			want:     http.Header{"Authorization": {basic("alice:" + secret)}},
			replaced: true,
		},
		{
			name:     "custom header",
			header:   http.Header{"Private-Token": {placeholder}},
			names:    []string{"Private-Token"},
			want:     http.Header{"Private-Token": {secret}},
			replaced: true,
		},
		{
			name:   "other header untouched",
			header: http.Header{"X-Other": {placeholder}},
			names:  defaultSecretHeaders(),
			want:   http.Header{"X-Other": {placeholder}},
		},
		{
			name:   "no placeholder",
			header: http.Header{"Authorization": {"Bearer real"}},
			names:  defaultSecretHeaders(),
			want:   http.Header{"Authorization": {"Bearer real"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.replaced, containsPlaceholder(tt.header, tt.names, placeholder))
			replaced, _ := replaceInHeaders(tt.header, tt.names, placeholder, secret)
			assert.Equal(t, tt.replaced, replaced)
			assert.Equal(t, tt.want, tt.header)
		})
	}
}

func TestMaskingReader(t *testing.T) {
	masks := []mask{{secret: "SECRET-TOKEN", placeholder: "kastl-placeholder"}, {secret: "", placeholder: "ignored"}}
	input := strings.Repeat("x", 40000) + "SECRET-TOKEN" + "middle SECRET-TOKEN" + "end SECRET-TOK"
	want := strings.ReplaceAll(input, "SECRET-TOKEN", "kastl-placeholder")
	tests := []struct {
		name string
		src  io.Reader
	}{
		{"whole", strings.NewReader(input)},
		{"one byte reads", iotest.OneByteReader(strings.NewReader(input))},
		{"half reads", iotest.HalfReader(strings.NewReader(input))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := io.ReadAll(newMaskingReader(io.NopCloser(tt.src), masks))
			require.NoError(t, err)
			assert.Equal(t, want, string(out))
		})
	}

	t.Run("a pausing stream is not held back", func(t *testing.T) {
		pipeReader, pipeWriter := io.Pipe()
		reader := newMaskingReader(pipeReader, masks)
		readAvailable := func(want int) string {
			var got []byte
			buf := make([]byte, 100)
			for len(got) < want {
				n, err := reader.Read(buf)
				require.NoError(t, err)
				got = append(got, buf[:n]...)
			}
			return string(got)
		}
		go func() {
			_, _ = pipeWriter.Write([]byte("data: {\"x\":1}\n\n"))
			_, _ = pipeWriter.Write([]byte("data: SECRET-"))
			_, _ = pipeWriter.Write([]byte("TOKEN done\n\nSE"))
		}()
		// The whole event arrives while the writer pauses (reads would block otherwise).
		assert.Equal(t, "data: {\"x\":1}\n\n", readAvailable(15))
		assert.Equal(t, "data: ", readAvailable(6), "a possible secret start waits for more")
		assert.Equal(t, "kastl-placeholder done\n\n", readAvailable(24))
		require.NoError(t, pipeWriter.Close())
		rest, err := io.ReadAll(reader)
		require.NoError(t, err)
		assert.Equal(t, "SE", string(rest), "flushed at the end")
	})

	t.Run("error passes", func(t *testing.T) {
		_, err := io.ReadAll(newMaskingReader(io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF)), masks))
		assert.ErrorIs(t, err, io.ErrUnexpectedEOF)
	})

	t.Run("no masks", func(t *testing.T) {
		src := io.NopCloser(strings.NewReader("a"))
		assert.Equal(t, src, newMaskingReader(src, nil))
	})

	t.Run("many similar secrets split anywhere", func(t *testing.T) {
		// Secrets sharing prefixes (JWTs all start with eyJ), overlapping tails and duplicates.
		var many []mask
		for i := range 300 {
			secret := fmt.Sprintf("eyJhbGci-%03d-%s", i, strings.Repeat("s", i%7))
			many = append(many, mask{secret: secret, placeholder: fmt.Sprintf("P%03d", i)})
		}
		many = append(many, many[5])
		var input, want strings.Builder
		for i := range 2000 {
			m := many[(i*37)%300]
			fmt.Fprintf(&input, "eyJ%d e %s ", i, m.secret)
			fmt.Fprintf(&want, "eyJ%d e %s ", i, m.placeholder)
		}
		input.WriteString("eyJhbGci-0") // A trailing secret start is flushed at the end.
		want.WriteString("eyJhbGci-0")
		for _, src := range []io.Reader{
			strings.NewReader(input.String()),
			iotest.OneByteReader(strings.NewReader(input.String())),
			iotest.HalfReader(strings.NewReader(input.String())),
		} {
			out, err := io.ReadAll(newMaskingReader(io.NopCloser(src), many))
			require.NoError(t, err)
			assert.Equal(t, want.String(), string(out))
		}
	})
}

func TestSecretStart(t *testing.T) {
	reader := newMaskingReader(io.NopCloser(strings.NewReader("")), []mask{
		{secret: "abcdef", placeholder: "1"}, {secret: "cdxyz", placeholder: "2"},
	}).(*maskingReader)
	tests := []struct {
		data string
		want int
	}{
		{"", 0},
		{"zzz", 0},
		{"zzabc", 3},
		{"zzabcde", 5},
		{"zzcd", 2},
		{"abcdcd", 2},
		{"zabcdef", 0}, // complete secrets are masked before, not held back
		{"a", 1},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, reader.secretStart([]byte(tt.data)), tt.data)
	}
}

func TestGuestLogControlCharacters(t *testing.T) {
	var lines []string
	log := NewGuestLog(func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) })
	for range guestLogBurst + 1 {
		log.Logf("not used for %s", "/x\negress proxy: forged\x1b]52;c;eA==\x07 100%d")
	}
	require.Len(t, lines, guestLogBurst+1, "with the summary")
	for _, line := range lines {
		assert.NotContains(t, line, "\n")
		assert.NotContains(t, line, "\x1b")
		assert.NotContains(t, line, "\x07")
		assert.Contains(t, line, "100%d")
	}
}

func TestGuestLog(t *testing.T) {
	var lines []string
	log := NewGuestLog(func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) })
	for i := range guestLogBurst + 50 {
		log.Logf("refused %d", i)
	}
	require.Len(t, lines, guestLogBurst+1, "the burst, then one summary")
	assert.Equal(t, "refused 0", lines[0])
	assert.Equal(t, "1 more guest-triggered messages suppressed (latest: refused 20)", lines[guestLogBurst])
	log.lastSummary = time.Now().Add(-guestLogSummaryInterval)
	log.Logf("refused last")
	assert.Equal(t, "50 more guest-triggered messages suppressed (latest: refused last)", lines[len(lines)-1])

	_, err := log.Write([]byte("http: TLS handshake error\n"))
	require.NoError(t, err)
	assert.Len(t, lines, guestLogBurst+2, "server log lines are limited as well")
}

func TestMaskHeaders(t *testing.T) {
	header := http.Header{"Set-Cookie": {"token=SECRET"}, "X-Ok": {"fine"}}
	maskHeaders(header, []mask{{secret: "SECRET", placeholder: "P"}, {secret: "", placeholder: "EMPTY"}})
	assert.Equal(t, http.Header{"Set-Cookie": {"token=P"}, "X-Ok": {"fine"}}, header, "an empty secret (login without refresh token) changes nothing")
}

func TestParseTestHosts(t *testing.T) {
	hosts, err := ParseTestHosts("api.test=10.0.0.1, Web.Test.=10.0.0.2:8443,api.test=10.0.0.3,")
	require.NoError(t, err)
	assert.Equal(t, map[string][]netip.AddrPort{
		"api.test": {netip.MustParseAddrPort("10.0.0.1:0"), netip.MustParseAddrPort("10.0.0.3:0")},
		"web.test": {netip.MustParseAddrPort("10.0.0.2:8443")},
	}, hosts)

	for _, bad := range []string{"noequals", "=10.0.0.1", "a=notanip"} {
		_, err := ParseTestHosts(bad)
		assert.Error(t, err, bad)
	}
}

// printBytes returns a command that prints count bytes without a newline.
func printBytes(count int) []string {
	return []string{"sh", "-c", fmt.Sprintf("head -c %d /dev/zero | tr '\\0' x", count)}
}

func TestFetchSecret(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		return path
	}
	ctx := context.Background()
	tests := []struct {
		name    string
		cred    config.Credential
		want    string
		wantErr string
	}{
		{"file", config.Credential{Name: "a", File: write("token", "  secret\n")}, "secret", ""},
		{"file missing", config.Credential{Name: "a", File: filepath.Join(dir, "nope")}, "", "read secret"},
		{"file empty", config.Credential{Name: "a", File: write("empty", "\n")}, "", "empty secret"},
		{"file lines", config.Credential{Name: "a", File: write("lines", "a\nb\n")}, "", "several lines"},
		{"file large", config.Credential{Name: "a", File: write("large", strings.Repeat("x", maxSecret+1))}, "", "larger than"},
		{"command", config.Credential{Name: "a", Command: []string{"echo", "from-command"}}, "from-command", ""},
		{"command fails", config.Credential{Name: "a", Command: []string{"sh", "-c", "echo locked >&2; exit 3"}}, "", "locked"},
		{"command missing", config.Credential{Name: "a", Command: []string{"/nonexistent/kastl-test"}}, "", "command /nonexistent/kastl-test"},
		{"command at the limit", config.Credential{Name: "a", Command: printBytes(maxSecret)}, strings.Repeat("x", maxSecret), ""},
		{"command large", config.Credential{Name: "a", Command: printBytes(maxSecret + 1)}, "", "printed more than"},
		{"command very large", config.Credential{Name: "a", Command: printBytes(50 << 20)}, "", "printed more than"},
		{"command no stdin", config.Credential{Name: "a", Command: []string{"sh", "-c", "read x || echo eof"}}, "eof", ""},
		{"none", config.Credential{Name: "a"}, "", "neither file nor command"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			secret, err := FetchSecret(ctx, tt.cred)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, secret)
		})
	}

	t.Run("error output is bounded", func(t *testing.T) {
		_, err := FetchSecret(ctx, config.Credential{Name: "a",
			Command: []string{"sh", "-c", "head -c 1000000 /dev/zero | tr '\\0' e >&2; echo out; exit 3"}})
		require.ErrorContains(t, err, "exit status 3")
		assert.Contains(t, err.Error(), strings.Repeat("e", maxCommandError))
		assert.Less(t, len(err.Error()), maxCommandError+200, "only the start of the error output is kept")
	})

	t.Run("limited buffer", func(t *testing.T) {
		buffer := &limitedBuffer{limit: 4}
		// io.Copy, as os/exec uses it, must not find a way around Write (io.ReaderFrom).
		written, err := io.Copy(buffer, strings.NewReader("abcdefgh"))
		require.NoError(t, err)
		assert.EqualValues(t, 8, written, "all reported as written, so the command is not blocked")
		assert.Equal(t, "abcd", buffer.String())
		assert.True(t, buffer.overflow)

		exact := &limitedBuffer{limit: 4}
		_, err = io.Copy(exact, strings.NewReader("abcd"))
		require.NoError(t, err)
		assert.Equal(t, []byte("abcd"), exact.Bytes())
		assert.False(t, exact.overflow)
	})

	t.Run("timeout", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		_, err := FetchSecret(ctx, config.Credential{Name: "a", Command: []string{"sleep", "10"}})
		assert.Error(t, err)
	})
}

func TestDNSFrames(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, WriteDNSFrame(&buf, []byte("hello")))
	msg, err := ReadDNSFrame(&buf)
	require.NoError(t, err)
	assert.Equal(t, []byte("hello"), msg)

	assert.Error(t, WriteDNSFrame(&buf, make([]byte, maxDNSMessage+1)))
	_, err = ReadDNSFrame(bytes.NewReader([]byte{0, 5, 'a'}))
	assert.Error(t, err)
}

func TestStatusRecorder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	recorder := newStatusRecorder(path)
	recorder.blockedHost("a.example")
	recorder.blockedHost("a.example")
	recorder.credential("gh", CredentialReady, "")
	recorder.used("gh")
	recorder.used("unknown")
	require.NoError(t, recorder.write())

	status, err := ReadStatus(path)
	require.NoError(t, err)
	require.Len(t, status.Blocked, 1)
	assert.Equal(t, 2, status.Blocked[0].Count)
	assert.Equal(t, []CredentialStatus{{Name: "gh", State: CredentialReady, Used: 1}}, status.Credentials)

	for i := range maxBlockedHosts + 5 {
		recorder.blockedHost(strings.Repeat("h", i+1))
	}
	assert.Len(t, recorder.snapshot().Blocked, maxBlockedHosts)

	empty, err := ReadStatus(filepath.Join(t.TempDir(), "missing"))
	require.NoError(t, err)
	assert.Empty(t, empty.Blocked)
	bad := filepath.Join(t.TempDir(), "bad")
	require.NoError(t, os.WriteFile(bad, []byte("{"), 0o600))
	_, err = ReadStatus(bad)
	assert.Error(t, err)
}

func TestReadConnectHeader(t *testing.T) {
	tests := []struct {
		input   string
		want    string
		wantErr string
	}{
		{"CONNECT 1.2.3.4:443\n", "1.2.3.4:443", ""},
		{"CONNECT [::1]:80\n", "[::1]:80", ""},
		{"GET / HTTP/1.1\n", "", "bad connect header"},
		{"CONNECT 1.2.3.4\n", "", "bad connect header"},
		{"CONNECT " + strings.Repeat("1", 100) + "\n", "", "too long"},
		{"CONNECT 1.2", "", "read connect header"},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			dst, err := readConnectHeader(bufio.NewReader(strings.NewReader(tt.input)))
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, dst.String())
		})
	}
}

func TestClaudeForwardEncoding(t *testing.T) {
	answer := `{"access_token":"sk-ant-oat01-REAL","refresh_token":"sk-ant-ort01-REAL"}`
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		encoding := strings.TrimPrefix(req.Header.Get("User-Agent"), "test-")
		if encoding == "" {
			_, _ = io.WriteString(w, answer)
			return
		}
		// Sent although the proxy asked for no encoding.
		w.Header().Set("Content-Encoding", encoding)
		if encoding == "gzip" {
			writer := gzip.NewWriter(w)
			_, _ = io.WriteString(writer, answer)
			_ = writer.Close()
			return
		}
		_, _ = io.WriteString(w, "compressed")
	}))
	t.Cleanup(server.Close)
	client := server.Client()
	client.Transport.(*http.Transport).DisableCompression = true // as the proxy's transport
	login := &claudeLogin{loginState: loginState{name: "claude", client: client}}
	host := server.Listener.Addr().String()

	tests := []struct {
		encoding string
		wantErr  bool
	}{
		{encoding: ""},
		{encoding: "gzip"},
		{encoding: "br", wantErr: true},
	}
	for _, tt := range tests {
		t.Run("encoding "+tt.encoding, func(t *testing.T) {
			status, header, body, err := login.forward(t.Context(), host, http.Header{"User-Agent": {"test-" + tt.encoding}}, nil)
			if tt.wantErr {
				assert.ErrorContains(t, err, "cannot be checked")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, status)
			assert.Equal(t, answer, string(body), "decoded, so the tokens can be stored and masked")
			assert.Empty(t, header.Get("Content-Encoding"))
			assert.Empty(t, header.Get("Content-Length"))
		})
	}
}

// A token answer the proxy cannot decode may hold tokens it could not keep on the host: it
// never reaches the guest, cut off or whole.
func TestClaudeTokenAnswerFailsClosed(t *testing.T) {
	pki := newTestPKI(t)
	var mu sync.Mutex
	answer := ""
	upstream := pki.startUpstream(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		_, _ = io.WriteString(w, answer)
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
	stored := LoginTokens{
		AccessToken: "sk-ant-oat01-REAL1", RefreshToken: "sk-ant-ort01-REAL1",
		ExpiresAt: time.Now().UnixMilli(), ClientID: "claude-code",
	}
	client := proxy.guestClient(t, forgedDst+":443", proxy.guestRoots(t, pki))

	tokens := `"access_token":"sk-ant-oat01-REAL2","refresh_token":"sk-ant-ort01-REAL2"`
	tests := map[string]string{
		"not JSON":              `tokens: sk-ant-oat01-REAL2 sk-ant-ort01-REAL2`,
		"cut off":               `{` + tokens,
		"trailing data":         `{` + tokens + `} {}`,
		"no object":             `["sk-ant-oat01-REAL2"]`,
		"token of another type": `{"access_token":["sk-ant-oat01-REAL2"]}`,
		"too large":             `{` + tokens + `,"padding":"` + strings.Repeat("x", maxTokenBody) + `"}`,
	}
	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, store.Save("claude", stored))
			mu.Lock()
			answer = body
			mu.Unlock()
			resp, err := client.Post("https://platform.claude.test/v1/oauth/token", "application/json",
				strings.NewReader(`{"grant_type":"refresh_token","refresh_token":"`+ClaudeRefreshPlaceholder+`"}`))
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			got, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
			assert.NotContains(t, string(got), "REAL")
			after, err := store.Load("claude")
			require.NoError(t, err)
			require.NotNil(t, after)
			assert.Equal(t, stored, *after, "the stored login is unchanged")
		})
	}
}

// flakyListener fails its first Accept, then hands out one connection, then is closed.
type flakyListener struct {
	net.Listener
	calls int
	conn  net.Conn
}

func (l *flakyListener) Accept() (net.Conn, error) {
	l.calls++
	switch l.calls {
	case 1:
		return nil, errors.New("accept: too many open files")
	case 2:
		return l.conn, nil
	default:
		return nil, net.ErrClosed
	}
}

func TestServeListenerSurvivesAcceptErrors(t *testing.T) {
	proxy, err := NewProxy(Spec{})
	require.NoError(t, err)
	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	handled := make(chan net.Conn, 1)
	ln := &flakyListener{conn: server}
	proxy.serveListener(ln, func(conn net.Conn) { handled <- conn })
	assert.Equal(t, server, <-handled, "the connection after the failed accept is served")
	assert.Equal(t, 3, ln.calls, "returns only once the listener is closed")
}
