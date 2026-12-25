//go:build e2e

package tests

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/egress"
	"github.com/kastl-dev/kastl/internal/seed"
)

// Names of the fake upstream servers. The egress proxy resolves them to the servers on the
// host (egress.TestHostsEnv); the guest only ever sees what the proxy lets through.
const (
	allowedHost = "api.allowed.test"
	plainHost   = "plain.allowed.test"
	blockedHost = "blocked.test"
	credHost    = "api.cred.test"
	claudeHost  = "platform.claude.test"
	// profileHost is real: the proxy asks it for the plan of a Claude login.
	profileHost = "api.anthropic.com"
	// codexAuthHost and codexHost are real: the login of Codex is only used for them.
	codexAuthHost = "auth.openai.com"
	codexHost     = "chatgpt.com"
	registryHost  = "registry.e2e.test"
	// credSecret is the secret of the custom credential, in a file on the host.
	credSecret = "s3cr3t-from-the-host"
)

// upstream records what the fake servers received.
type upstream struct {
	mu   sync.Mutex
	auth map[string]string // last Authorization by host
}

func (u *upstream) lastAuth(host string) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.auth[host]
}

// ServeHTTP answers with the request's Authorization and host and acts as the Claude token
// and profile endpoints.
func (u *upstream) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	host, _, _ := strings.Cut(req.Host, ":")
	u.mu.Lock()
	u.auth[host] = req.Header.Get("Authorization")
	u.mu.Unlock()
	if req.URL.Path == "/v1/oauth/token" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "sk-ant-oat01-REAL-E2E", "refresh_token": "sk-ant-ort01-REAL-E2E",
			"expires_in": 3600, "scope": "user:inference", "token_type": "Bearer",
		})
		return
	}
	if host == codexAuthHost && req.URL.Path == "/oauth/token" {
		w.Header().Set("Content-Type", "application/json")
		idToken := "e30." + base64.RawURLEncoding.EncodeToString([]byte(
			`{"email":"me@example.com","https://api.openai.com/auth":{"chatgpt_plan_type":"business","chatgpt_account_id":"acct-e2e"}}`)) + ".REAL-E2E"
		_, _ = fmt.Fprintf(w, `{"id_token":%q,"access_token":"codex-REAL-E2E","refresh_token":"rt_REAL-E2E","expires_in":3600}`, idToken)
		return
	}
	if host == profileHost && req.URL.Path == "/api/oauth/profile" {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"organization":{"organization_type":"claude_team"}}`)
		return
	}
	_, _ = fmt.Fprintf(w, "host=%s auth=%s echo=%s\n", host, req.Header.Get("Authorization"), req.URL.Query().Get("echo"))
}

// TestVMEgress boots a VM whose internet goes through the egress proxy: a host list in the
// repository config, a credential from a file and the Claude login in the local override,
// and a host port. Fake HTTPS servers on the host stand in for the internet.
func TestVMEgress(t *testing.T) {
	t.Parallel()
	hostIP := hostIPv4(t)
	// The address the guest uses where it chooses one itself (the proxy decides by name). In a
	// kastl VM in proxy mode (developing kastl in kastl) this computer has the address every
	// such guest has: the guest would reach itself, so it takes an unused one.
	guestDst := hostIP
	if hostIP == seed.GuestProxyAddress {
		guestDst = "198.51.100.1"
	}
	root, rootPath := testRootCA(t)
	server := &upstream{auth: map[string]string{}}
	tlsAddr := startTLSServer(t, hostIP, root, server, allowedHost, blockedHost, credHost, claudeHost, profileHost, codexAuthHost, codexHost)
	plainAddr := startPlainServer(t, hostIP, server)
	registry := newOCIRegistry(t, registryHost, credSecret)
	registryAddr := startTLSServer(t, hostIP, root, registry, registryHost)
	hostPort := startHostPortServer(t)

	p := newProject(t, "e2e-egress", egressContainerfile, `
vm:
  cpus: 1
  memory: 768M
  rootDisk: 4G
  dataDisk: 2G
network:
  internet: [`+allowedHost+`, `+plainHost+`]
`)
	p.Env = []string{
		egress.TestHostsEnv + "=" + strings.Join([]string{
			allowedHost + "=" + tlsAddr, blockedHost + "=" + tlsAddr, credHost + "=" + tlsAddr,
			claudeHost + "=" + tlsAddr, profileHost + "=" + tlsAddr, plainHost + "=" + plainAddr, registryHost + "=" + registryAddr,
			codexAuthHost + "=" + tlsAddr, codexHost + "=" + tlsAddr,
		}, ","),
		egress.TestRootCAEnv + "=" + rootPath,
	}
	secretFile := filepath.Join(t.TempDir(), "secret")
	require.NoError(t, os.WriteFile(secretFile, []byte(credSecret+"\n"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Dir(p.OverridePath()), 0o700))
	require.NoError(t, os.WriteFile(p.OverridePath(), []byte(fmt.Sprintf(`network:
  allowPrivate: [%s]   # the fake servers run on this computer
  hostPorts: [%d]
credentials:
  custom:
    hosts: [%s]
    env: [CUSTOM_TOKEN]
    file: %s
  claude:
    service: claude
    hosts: [%s]
  codex:
    service: codex
  registry:
    service: gitea
    hosts: [%s]
    file: %s
`, hostIP, hostPort, credHost, secretFile, claudeHost, registryHost, secretFile)), 0o600))

	// Written before the first start: bind it to the project like 'kastl config edit' does.
	workspaceDir, err := filepath.EvalSymlinks(p.Dir)
	require.NoError(t, err)
	require.NoError(t, config.BindOverride(p.ID, workspaceDir))

	runSteps(t, p, []step{
		{"start", func(t *testing.T, p *project) {
			out := p.Start()
			// The fake servers are signed by the test root (real hosts have public certificates).
			rootPEM, err := os.ReadFile(rootPath)
			require.NoError(t, err)
			p.Exec("cat > /tmp/upstream-root.pem <<'EOF'\n" + string(rootPEM) + "EOF")
			assert.Contains(t, out, "credentials claude, codex, custom, registry")
			status := p.Kastl("status")
			assert.Contains(t, status, "Internet:  only "+allowedHost+", "+plainHost)
			assert.Contains(t, status, "Inject:    custom → "+credHost+" (ready)")
			assert.Contains(t, status, "Inject:    claude → ")
			assert.Contains(t, status, "(not logged in")
			// No network device: the guest only has its proxy interface.
			assert.Equal(t, "kastl0\nlo", p.Exec("ls /sys/class/net"))
		}},
		{"allowedHost", func(t *testing.T, p *project) {
			assert.Equal(t, "host="+allowedHost+" auth= echo=hi", p.Exec(upstreamCurl+" --fail https://"+allowedHost+"/?echo=hi"))
			// Plain HTTP by the Host header.
			assert.Equal(t, "host="+plainHost+" auth= echo=", p.Exec("curl -sS --fail http://"+plainHost+"/"))
		}},
		{"blockedHost", func(t *testing.T, p *project) {
			out, err := p.ExecErr("curl -sS https://" + blockedHost + "/ 2>&1")
			require.Error(t, err)
			assert.Contains(t, out, "Could not resolve host", "the proxy's DNS knows no blocked name")
			out, err = p.ExecErr("curl -sS https://example.com/ 2>&1")
			require.Error(t, err)
			assert.Contains(t, out, "Could not resolve host")

			// The address the guest connects to does not matter, only the name.
			out, err = p.ExecErr(upstreamCurl + " --resolve " + blockedHost + ":443:" + guestDst + " https://" + blockedHost + "/ 2>&1")
			require.Error(t, err, out)
			assert.Equal(t, "host="+allowedHost+" auth= echo=",
				p.Exec(upstreamCurl+" --fail --resolve "+allowedHost+":443:203.0.113.9 https://"+allowedHost+"/"))
			out, err = p.ExecErr("curl -sS --fail --resolve " + blockedHost + ":80:" + guestDst + " http://" + blockedHost + "/ 2>&1")
			require.Error(t, err)
			assert.Contains(t, out, "403")
			assert.Contains(t, p.Exec("curl -sS --resolve "+blockedHost+":80:"+guestDst+" http://"+blockedHost+"/"),
				"is not allowed by network.internet")

			// Other protocols do not pass: the agent accepts every connection (transparent
			// proxy), the proxy closes it without an answer. UDP other than DNS goes nowhere.
			assert.Empty(t, p.Exec("echo SSH-2.0-test | timeout 5 nc "+guestDst+" 22 || true"))
			assert.Empty(t, p.Exec("(echo x | timeout 3 nc -u "+guestDst+" 9) 2>/dev/null || true"))

			statusEventually(t, p, "Blocked:   "+guestDst+":22 (not TLS)")
			status := p.Kastl("status")
			assert.Contains(t, status, "Blocked:   "+blockedHost)
			assert.Contains(t, status, "Blocked:   example.com")
			assert.Contains(t, status, "Blocked:   "+guestDst+":22 (not TLS)")
		}},
		{"credential", func(t *testing.T, p *project) {
			placeholder := p.Exec("echo $CUSTOM_TOKEN")
			assert.Equal(t, "kastl_custom_placeholder", placeholder)
			assert.NotContains(t, p.Exec("env"), credSecret, "the secret never enters the VM")
			out := p.Exec(`curl -sS --fail -H "Authorization: Bearer $CUSTOM_TOKEN" "https://` + credHost + `/?echo=` + credSecret + `"`)
			assert.Equal(t, "Bearer "+credSecret, server.lastAuth(credHost), "the upstream got the secret")
			assert.Equal(t, "host="+credHost+" auth=Bearer "+placeholder+" echo="+placeholder, out,
				"the answer is masked")
			statusEventually(t, p, "(ready, used 1×)")
		}},
		{"logins", func(t *testing.T, p *project) {
			// The code exchange of /login in Claude Code: the tokens stay on the host.
			out := p.Exec(`curl -sS --fail -H 'Content-Type: application/json' ` +
				`-d '{"grant_type":"authorization_code","code":"abc"}' https://` + claudeHost + `/v1/oauth/token`)
			assert.Contains(t, out, egress.ClaudeAccessPlaceholder)
			assert.Contains(t, out, egress.ClaudeRefreshPlaceholder)
			assert.NotContains(t, out, "REAL-E2E")
			store := filepath.Join(os.Getenv("XDG_DATA_HOME"), "kastl", "credentials", "claude.json")
			data, err := os.ReadFile(store)
			require.NoError(t, err)
			assert.Contains(t, string(data), "sk-ant-oat01-REAL-E2E")
			require.Eventually(t, func() bool {
				data, err := os.ReadFile(store)
				return err == nil && strings.Contains(string(data), `"subscriptionType":"team"`)
			}, 10*time.Second, 100*time.Millisecond, "the proxy asks for the plan")
			assert.Equal(t, "Bearer sk-ant-oat01-REAL-E2E", server.lastAuth(profileHost))

			p.Exec(`curl -sS --fail -H "Authorization: Bearer ` + egress.ClaudeAccessPlaceholder + `" https://` + claudeHost + `/v1/messages`)
			assert.Equal(t, "Bearer sk-ant-oat01-REAL-E2E", server.lastAuth(claudeHost))
			statusEventually(t, p, "(logged in")

			// The code exchange of 'codex login'.
			out = p.Exec(`curl -sS --fail -d 'grant_type=authorization_code&code=abc&client_id=app' https://` + codexAuthHost + `/oauth/token`)
			assert.Contains(t, out, egress.CodexAccessPlaceholder)
			assert.NotContains(t, out, "REAL-E2E")
			codexAuth := `-H "Authorization: Bearer ` + egress.CodexAccessPlaceholder + `" https://` + codexHost
			p.Exec(`curl -sS --fail ` + codexAuth + `/backend-api/codex/models`)
			assert.Equal(t, "Bearer codex-REAL-E2E", server.lastAuth(codexHost))
			assert.Equal(t, "403", p.Exec(`curl -sS -o /dev/null -w '%{http_code}' `+codexAuth+`/backend-api/conversations`),
				"the token is not for the rest of the account")

			// Every start writes the placeholders for Claude Code and Codex.
			p.Kastl("restart")
			codex := p.Exec("cat ~/.codex/auth.json")
			assert.Contains(t, codex, `"access_token":"`+egress.CodexAccessPlaceholder+`"`)
			assert.Contains(t, codex, `"account_id":"acct-e2e"`)
			assert.NotContains(t, codex, "REAL-E2E")
			credentials := p.Exec("cat ~/.claude/.credentials.json")
			assert.Contains(t, credentials, `"accessToken":"`+egress.ClaudeAccessPlaceholder+`"`)
			assert.Contains(t, credentials, `"subscriptionType":"team"`)
			assert.NotContains(t, credentials, "REAL-E2E")
		}},
		{"registry", func(t *testing.T, p *project) {
			// The agent logged podman in with the placeholder; no 'podman login' needed.
			auth := p.Exec("cat ~/.config/containers/auth.json")
			assert.Contains(t, auth, registryHost)
			assert.Contains(t, auth, base64.StdEncoding.EncodeToString([]byte("kastl:kastl_registry_placeholder")))

			p.Exec("podman pull -q " + registryHost + "/demo:latest >/dev/null")
			assert.Equal(t, registryHost+"/demo:latest", p.Exec("podman images --format '{{.Repository}}:{{.Tag}}' "+registryHost+"/demo"))

			// The registry got the secret and its own token; the guest neither.
			seen := registry.authorizations()
			assert.Contains(t, seen, "Basic "+base64.StdEncoding.EncodeToString([]byte("kastl:"+credSecret)))
			assert.Contains(t, seen, "Bearer "+registryToken, "the proxy put the registry's token into the pulls")
			for _, auth := range seen {
				assert.NotContains(t, auth, "placeholder", "no placeholder reaches the registry")
			}
			// What podman got from the token endpoint: a placeholder of the proxy.
			answer := p.Exec(`curl -sS --fail -u "kastl:$GITEA_TOKEN" https://` + registryHost + `/v2/token`)
			assert.Regexp(t, `^\{"token":"kastl_registry_registry[0-9a-f]{24}_placeholder"\}$`, answer)
			leaked := p.Exec("grep -rl -e " + registryToken + " -e " + credSecret + " ~ /tmp /run/user 2>/dev/null || true")
			assert.Empty(t, leaked, "neither the secret nor the registry's token is stored in the VM")
			statusEventually(t, p, "Inject:    registry → "+registryHost+" (registry) (ready, used")
		}},
		{"hostPort", func(t *testing.T, p *project) {
			assert.Equal(t, "hello from the host", p.Exec(fmt.Sprintf("curl -sS --fail http://host.kastl.internal:%d/", hostPort)))
			_, err := p.ExecErr("curl -sS --max-time 5 http://host.kastl.internal:1/")
			assert.Error(t, err, "only the listed ports")
		}},
		// Its VM has the least to do; the step restarts it at the end.
		{"runtimeMount", testRuntimeMount},
	})
}

// upstreamCurl is curl trusting the root of the fake servers (copied into the VM at start).
const upstreamCurl = "curl --cacert /tmp/upstream-root.pem -sS"

// egressContainerfile adds curl and the CA store to the minimal image.
const egressContainerfile = `FROM ` + egressBase + `
USER dev
WORKDIR /home/dev
`

// hostIPv4 returns a non-loopback IPv4 address of this computer.
func hostIPv4(t *testing.T) string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	require.NoError(t, err)
	for _, addr := range addrs {
		ipNet, ok := addr.(*net.IPNet)
		if ok && ipNet.IP.To4() != nil && !ipNet.IP.IsLoopback() && !ipNet.IP.IsLinkLocalUnicast() {
			return ipNet.IP.String()
		}
	}
	t.Skip("no non-loopback IPv4 address for the fake upstream servers")
	return ""
}

// testRootCA creates the root CA of the fake servers and writes it to a file.
func testRootCA(t *testing.T) (*tlsIssuer, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "kastl e2e upstream root"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "root.pem")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	return &tlsIssuer{cert: cert, key: key}, path
}

// tlsIssuer signs the certificates of the fake servers.
type tlsIssuer struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func (i *tlsIssuer) leaf(t *testing.T, names ...string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: names[0]},
		DNSNames:     names,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, i.cert, &key.PublicKey, i.key)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// startTLSServer serves handler over HTTPS for names on ip and returns its address.
func startTLSServer(t *testing.T, ip string, issuer *tlsIssuer, handler http.Handler, names ...string) string {
	t.Helper()
	ln, err := tls.Listen("tcp", net.JoinHostPort(ip, "0"), &tls.Config{
		Certificates: []tls.Certificate{issuer.leaf(t, names...)},
		MinVersion:   tls.VersionTLS12,
	})
	require.NoError(t, err)
	return serve(t, ln, handler)
}

// startPlainServer serves handler over HTTP on ip and returns its address.
func startPlainServer(t *testing.T, ip string, handler http.Handler) string {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	require.NoError(t, err)
	return serve(t, ln, handler)
}

func serve(t *testing.T, ln net.Listener, handler http.Handler) string {
	t.Helper()
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		_ = server.Serve(ln) // Ends with Close.
	}()
	t.Cleanup(func() { _ = server.Close() })
	return ln.Addr().String()
}

// startHostPortServer serves "hello from the host" on 127.0.0.1 and returns its port.
func startHostPortServer(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	serve(t, ln, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "hello from the host")
	}))
	return ln.Addr().(*net.TCPAddr).Port
}

// statusEventually waits until kastl status shows want (the proxy writes its status file
// shortly after a change).
func statusEventually(t *testing.T, p *project, want string) {
	t.Helper()
	assert.Eventually(t, func() bool {
		return strings.Contains(p.Kastl("status"), want)
	}, 10*time.Second, 200*time.Millisecond, "kastl status shows %q", want)
}
