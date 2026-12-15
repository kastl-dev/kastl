package egress

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// testPKI is a root CA for fake upstream servers.
type testPKI struct {
	rootPath string
	pool     *x509.CertPool
	cert     *x509.Certificate
	key      *ecdsa.PrivateKey
}

// newTestPKI creates a root CA and writes it to a file.
func newTestPKI(t *testing.T) *testPKI {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test root"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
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
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &testPKI{rootPath: path, pool: pool, cert: cert, key: key}
}

// leaf issues a server certificate for names.
func (p *testPKI) leaf(t *testing.T, names ...string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: names[0]},
		DNSNames:     names,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, p.cert, &key.PublicKey, p.key)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// startUpstream starts an HTTPS server for names and returns its address.
func (p *testPKI) startUpstream(t *testing.T, handler http.Handler, names ...string) netip.AddrPort {
	t.Helper()
	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{p.leaf(t, names...)}, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	t.Cleanup(server.Close)
	return netip.MustParseAddrPort(server.Listener.Addr().String())
}

// testProxy is a running proxy with its sockets.
type testProxy struct {
	*Proxy
	dir  string
	spec Spec
}

// startProxy starts a proxy for spec (sockets and files in a temporary directory).
func startProxy(t *testing.T, spec Spec) *testProxy {
	t.Helper()
	dir, err := os.MkdirTemp("", "egress") // Short: Unix socket paths are limited.
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	spec.ConnectSocket = filepath.Join(dir, "connect")
	spec.DNSSocket = filepath.Join(dir, "dns")
	spec.ControlSocket = filepath.Join(dir, "control")
	spec.StatusFile = filepath.Join(dir, "status.json")
	if spec.DNSServer == "" {
		spec.DNSServer = "127.0.0.1:1"
	}
	if len(spec.Credentials) > 0 {
		var hosts []string
		for _, credential := range spec.Credentials {
			hosts = append(hosts, credential.Hosts...)
		}
		spec.CACert = filepath.Join(dir, "ca.pem")
		spec.CAKey = filepath.Join(dir, "ca.key")
		_, err = EnsureCA(spec.CACert, spec.CAKey, hosts)
		require.NoError(t, err)
		if spec.TokenDir == "" {
			spec.TokenDir = filepath.Join(dir, "tokens")
		}
	}
	proxy, err := NewProxy(spec)
	require.NoError(t, err)
	stop, err := proxy.Listen()
	require.NoError(t, err)
	t.Cleanup(stop)
	return &testProxy{Proxy: proxy, dir: dir, spec: spec}
}

// dialGuest opens a guest connection to dst through the proxy (as the agent does).
func (p *testProxy) dialGuest(t *testing.T, dst string) net.Conn {
	t.Helper()
	conn, err := net.Dial("unix", p.spec.ConnectSocket)
	require.NoError(t, err)
	_, err = conn.Write([]byte(ConnectHeader(netip.MustParseAddrPort(dst))))
	require.NoError(t, err)
	return conn
}

// guestClient is an HTTPS client of the guest: every connection goes through the proxy to
// dst (the address the guest resolved), trusting roots.
func (p *testProxy) guestClient(t *testing.T, dst string, roots *x509.CertPool) *http.Client {
	t.Helper()
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			DialContext: func(context.Context, string, string) (net.Conn, error) {
				return p.dialGuest(t, dst), nil
			},
			TLSClientConfig:   &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
			ForceAttemptHTTP2: true,
		},
	}
}

// guestRoots returns the roots the guest trusts: the test root and the proxy's CA.
func (p *testProxy) guestRoots(t *testing.T, pki *testPKI) *x509.CertPool {
	t.Helper()
	pool := pki.pool.Clone()
	if p.spec.CACert != "" {
		data, err := os.ReadFile(p.spec.CACert)
		require.NoError(t, err)
		require.True(t, pool.AppendCertsFromPEM(data))
	}
	return pool
}
