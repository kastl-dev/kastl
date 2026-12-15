//go:build e2e

package tests

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// registryToken is the token the fake registry hands out: the proxy must keep it on the
// host (the guest gets a placeholder of the proxy's).
const registryToken = "jwt-E2E-REAL-registry-token"

// ociRegistry is a container registry like Gitea's: /v2/ challenges, /v2/token trades
// Basic credentials with the right password for a token, the image needs that token. It
// serves one image, demo:latest, with a single file /hello.
type ociRegistry struct {
	host     string
	password string
	blobs    map[string][]byte // by digest
	manifest []byte

	mu   sync.Mutex
	seen []string // Authorization of every request
}

func newOCIRegistry(t *testing.T, host, password string) *ociRegistry {
	t.Helper()
	var layerTar bytes.Buffer
	writer := tar.NewWriter(&layerTar)
	content := []byte("from the registry\n")
	require.NoError(t, writer.WriteHeader(&tar.Header{Name: "hello", Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}))
	_, err := writer.Write(content)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	var layer bytes.Buffer
	compressor := gzip.NewWriter(&layer)
	_, err = compressor.Write(layerTar.Bytes())
	require.NoError(t, err)
	require.NoError(t, compressor.Close())

	config, err := json.Marshal(map[string]any{
		"architecture": runtime.GOARCH,
		"os":           "linux",
		"rootfs":       map[string]any{"type": "layers", "diff_ids": []string{digestOf(layerTar.Bytes())}},
		"config":       map[string]any{},
	})
	require.NoError(t, err)
	manifest, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.manifest.v1+json",
		"config": map[string]any{
			"mediaType": "application/vnd.oci.image.config.v1+json", "digest": digestOf(config), "size": len(config),
		},
		"layers": []any{map[string]any{
			"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "digest": digestOf(layer.Bytes()), "size": layer.Len(),
		}},
	})
	require.NoError(t, err)
	return &ociRegistry{
		host:     host,
		password: password,
		manifest: manifest,
		blobs:    map[string][]byte{digestOf(config): config, digestOf(layer.Bytes()): layer.Bytes()},
	}
}

func digestOf(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// authorizations returns the Authorization headers the registry received.
func (r *ociRegistry) authorizations() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.seen...)
}

func (r *ociRegistry) challenge(w http.ResponseWriter) {
	w.Header().Set("Www-Authenticate", `Bearer realm="https://`+r.host+`/v2/token",service="container_registry",scope="*"`)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(`{"errors":[{"code":"UNAUTHORIZED"}]}`))
}

func (r *ociRegistry) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.seen = append(r.seen, req.Header.Get("Authorization"))
	r.mu.Unlock()
	if req.URL.Path == "/v2/token" {
		_, password, ok := req.BasicAuth()
		if !ok || password != r.password {
			r.challenge(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"token": registryToken})
		return
	}
	if req.Header.Get("Authorization") != "Bearer "+registryToken {
		r.challenge(w)
		return
	}
	var data []byte
	switch {
	case req.URL.Path == "/v2/":
		data = []byte("{}")
		w.Header().Set("Content-Type", "application/json")
	case req.URL.Path == "/v2/demo/manifests/latest" || req.URL.Path == "/v2/demo/manifests/"+digestOf(r.manifest):
		data = r.manifest
		w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
		w.Header().Set("Docker-Content-Digest", digestOf(r.manifest))
	case strings.HasPrefix(req.URL.Path, "/v2/demo/blobs/"):
		blob, ok := r.blobs[strings.TrimPrefix(req.URL.Path, "/v2/demo/blobs/")]
		if !ok {
			http.NotFound(w, req)
			return
		}
		data = blob
		w.Header().Set("Content-Type", "application/octet-stream")
	default:
		http.NotFound(w, req)
		return
	}
	if req.Method == http.MethodHead {
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		return
	}
	_, _ = w.Write(data)
}
