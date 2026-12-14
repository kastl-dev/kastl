package embedded

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExtract(t *testing.T) {
	dir := t.TempDir()
	a := packedAsset(t, "binary", 0o755)

	path, err := extract(dir, "cloud-hypervisor", a)
	require.NoError(t, err)
	assert.Equal(t, "cloud-hypervisor", filepath.Base(path))

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), info.Mode().Perm())

	// Extraction is idempotent.
	again, err := extract(dir, "cloud-hypervisor", a)
	require.NoError(t, err)
	assert.Equal(t, path, again)

	// A tampered cache file is replaced.
	require.NoError(t, os.WriteFile(path, []byte("evil"), 0o755))
	again, err = extract(dir, "cloud-hypervisor", a)
	require.NoError(t, err)
	data, err := os.ReadFile(again)
	require.NoError(t, err)
	assert.Equal(t, "binary", string(data))

	// Different content lands in a different directory.
	other, err := extract(dir, "cloud-hypervisor", packedAsset(t, "v2", 0o755))
	require.NoError(t, err)
	assert.NotEqual(t, filepath.Dir(path), filepath.Dir(other))
}

func TestPathWithoutEmbeddedAssets(t *testing.T) {
	if len(assets()) > 0 {
		t.Skip("built with embedded assets")
	}
	_, err := Path(CloudHypervisor)
	assert.ErrorIs(t, err, ErrNotEmbedded)
}

func TestEmbeddedAssets(t *testing.T) {
	if len(assets()) == 0 {
		t.Skip("built without embedded assets (use -tags embedvm)")
	}
	t.Setenv("XDG_CACHE_HOME", t.TempDir())

	for _, name := range []string{CloudHypervisor, Kernel, Agent, LFSTransfer, E2fsck} {
		path, err := Path(name)
		require.NoError(t, err, name)
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Positive(t, info.Size(), name)
	}

	ch, err := Path(CloudHypervisor)
	require.NoError(t, err)
	out, err := exec.Command(ch, "--version").CombinedOutput()
	require.NoError(t, err, "%s", out)
	assert.Contains(t, string(out), "cloud-hypervisor v55")

	e2fsck, err := Path(E2fsck)
	require.NoError(t, err)
	out, err = exec.Command(e2fsck, "-V").CombinedOutput()
	require.NoError(t, err, "%s", out)
	assert.Contains(t, string(out), "e2fsck 1.47")
}

func TestPrune(t *testing.T) {
	dir := t.TempDir()
	current := map[string]asset{
		CloudHypervisor: packedAsset(t, "ch-v2", 0o755),
		Kernel:          packedAsset(t, "kernel-v2", 0o644),
	}
	outdated := packedAsset(t, "ch-v1", 0o755)

	oldPath, err := extract(dir, CloudHypervisor, outdated)
	require.NoError(t, err)
	var keepPaths []string
	for name, a := range current {
		path, err := extract(dir, name, a)
		require.NoError(t, err)
		keepPaths = append(keepPaths, path)
	}

	// Unrelated entries must survive.
	unrelated := filepath.Join(dir, "notes")
	require.NoError(t, os.MkdirAll(unrelated, 0o700))

	require.NoError(t, prune(dir, current, time.Now().Add(-time.Hour)))
	assert.DirExists(t, filepath.Dir(oldPath), "recently used outdated entry must survive the grace period")

	require.NoError(t, prune(dir, current, time.Now().Add(time.Minute)))

	assert.NoDirExists(t, filepath.Dir(oldPath), "outdated digest directory must be removed")
	for _, path := range keepPaths {
		assert.FileExists(t, path)
	}
	assert.DirExists(t, unrelated)

	require.NoError(t, prune(filepath.Join(dir, "missing"), current, time.Now()), "missing cache dir is not an error")
}

// packedAsset returns content packed like an embedded asset.
func packedAsset(t *testing.T, content string, mode os.FileMode) asset {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, Pack(&buf, []byte(content)))
	return asset{packed: buf.Bytes(), mode: mode}
}

func TestPack(t *testing.T) {
	content := bytes.Repeat([]byte("vmlinux "), 1000)
	var buf bytes.Buffer
	require.NoError(t, Pack(&buf, content))
	assert.Less(t, buf.Len(), len(content), "content is compressed")

	sum := sha256.Sum256(content)
	digest, err := packedDigest(buf.Bytes())
	require.NoError(t, err)
	assert.Equal(t, hex.EncodeToString(sum[:]), digest)

	var out bytes.Buffer
	got, err := unpack(&out, buf.Bytes())
	require.NoError(t, err)
	assert.Equal(t, digest, got)
	assert.Equal(t, content, out.Bytes())

	// Packing is reproducible (no name or modification time in the header).
	var again bytes.Buffer
	require.NoError(t, Pack(&again, content))
	assert.Equal(t, buf.Bytes(), again.Bytes())
}

func TestPackedDigestErrors(t *testing.T) {
	plainGzip := func(comment string) []byte {
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		zw.Comment = comment
		_, err := zw.Write([]byte("data"))
		require.NoError(t, err)
		require.NoError(t, zw.Close())
		return buf.Bytes()
	}

	tests := []struct {
		name   string
		packed []byte
	}{
		{name: "not gzip", packed: []byte("raw binary")},
		{name: "empty", packed: nil},
		{name: "no comment", packed: plainGzip("")},
		{name: "wrong prefix", packed: plainGzip("md5:" + strings.Repeat("a", 64))},
		{name: "short digest", packed: plainGzip("sha256:abc")},
		{name: "path in digest", packed: plainGzip("sha256:../" + strings.Repeat("a", 61))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := packedDigest(tt.packed)
			require.Error(t, err)

			_, err = extract(t.TempDir(), "vmlinux", asset{packed: tt.packed, mode: 0o644})
			require.Error(t, err)
		})
	}
}

func TestExtractChecksumMismatch(t *testing.T) {
	// A packed asset whose content does not match its recorded digest is not extracted.
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	zw.Comment = digestPrefix + strings.Repeat("a", 64)
	_, err := zw.Write([]byte("tampered"))
	require.NoError(t, err)
	require.NoError(t, zw.Close())

	dir := t.TempDir()
	_, err = extract(dir, "vmlinux", asset{packed: buf.Bytes(), mode: 0o644})
	require.ErrorContains(t, err, "checksum")
	assert.NoFileExists(t, filepath.Join(dir, strings.Repeat("a", 64), "vmlinux"))
}

func TestExtractTruncated(t *testing.T) {
	a := packedAsset(t, strings.Repeat("kernel", 10000), 0o644)
	a.packed = a.packed[:len(a.packed)-20]
	_, err := extract(t.TempDir(), "vmlinux", a)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	assert.ErrorContains(t, err, "extract embedded asset vmlinux: decompress: ")
}

// failingWriter fails every write.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("no space left on device")
}

func TestUnpackErrors(t *testing.T) {
	a := packedAsset(t, "kernel", 0o644)

	// Write errors are returned as they are, not as a corrupt asset.
	_, err := unpack(failingWriter{}, a.packed)
	require.EqualError(t, err, "no space left on device")

	_, err = unpack(io.Discard, []byte("raw"))
	require.ErrorContains(t, err, "decompress: read gzip header")

	corrupt := bytes.Clone(a.packed)
	corrupt[len(corrupt)-5] ^= 0xff // CRC32 trailer.
	_, err = unpack(io.Discard, corrupt)
	require.ErrorIs(t, err, gzip.ErrChecksum)
	assert.ErrorContains(t, err, "decompress: ")
}

func TestPruneInvalidAsset(t *testing.T) {
	keep := map[string]asset{Kernel: {packed: []byte("raw"), mode: 0o644}}
	err := prune(t.TempDir(), keep, time.Now())
	require.ErrorContains(t, err, "vmlinux")
}
