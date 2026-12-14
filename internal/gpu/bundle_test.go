package gpu

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/embedded"
)

// testBundle returns the description of a bundle with content.
func testBundle(content []byte) embedded.GPUBundle {
	sum := sha256.Sum256(content)
	digest := hex.EncodeToString(sum[:])
	return embedded.GPUBundle{
		Name:          embedded.GPUBundleName("620.73.04", digest),
		SHA256:        digest,
		Size:          int64(len(content)),
		DriverVersion: "620.73.04",
		KernelRelease: "6.18.66",
	}
}

// dirEntries returns the names in dir, none if it does not exist.
func dirEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return []string{}
	}
	require.NoError(t, err)
	names := []string{}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestVerifyBundle(t *testing.T) {
	content := []byte("squashfs image")
	bundle := testBundle(content)

	tests := []struct {
		name     string
		setup    func(t *testing.T, path string)
		wantErr  string
		notExist bool
	}{
		{name: "match", setup: func(t *testing.T, path string) {
			require.NoError(t, os.WriteFile(path, content, 0o644))
		}},
		{name: "missing", setup: func(*testing.T, string) {}, wantErr: "open", notExist: true},
		{name: "other size", setup: func(t *testing.T, path string) {
			require.NoError(t, os.WriteFile(path, []byte("short"), 0o644))
		}, wantErr: "has 5 bytes"},
		{name: "other content of the same size", setup: func(t *testing.T, path string) {
			require.NoError(t, os.WriteFile(path, bytes.Repeat([]byte("x"), len(content)), 0o644))
		}, wantErr: "has sha256"},
		{name: "directory", setup: func(t *testing.T, path string) {
			require.NoError(t, os.Mkdir(path, 0o755))
		}, wantErr: "not a regular file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), bundle.Name)
			tt.setup(t, path)
			err := VerifyBundle(path, bundle)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Equal(t, tt.notExist, errors.Is(err, os.ErrNotExist))
		})
	}
}

func TestFindBundle(t *testing.T) {
	content := []byte("squashfs image")
	bundle := testBundle(content)

	t.Run("found in the second directory", func(t *testing.T) {
		first, second := t.TempDir(), t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(second, bundle.Name), content, 0o644))
		path, err := FindBundle(bundle, []string{first, second})
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(second, bundle.Name), path)
	})
	t.Run("first match wins", func(t *testing.T) {
		first, second := t.TempDir(), t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(first, bundle.Name), content, 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(second, bundle.Name), content, 0o644))
		path, err := FindBundle(bundle, []string{first, second})
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(first, bundle.Name), path)
	})
	t.Run("wrong content is skipped", func(t *testing.T) {
		first, second := t.TempDir(), t.TempDir()
		corrupt := filepath.Join(first, bundle.Name)
		require.NoError(t, os.WriteFile(corrupt, bytes.Repeat([]byte("x"), len(content)), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(second, bundle.Name), content, 0o644))
		path, err := FindBundle(bundle, []string{first, second})
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(second, bundle.Name), path)
	})
	t.Run("wrong content only", func(t *testing.T) {
		dir := t.TempDir()
		corrupt := filepath.Join(dir, bundle.Name)
		require.NoError(t, os.WriteFile(corrupt, bytes.Repeat([]byte("x"), len(content)), 0o644))
		_, err := FindBundle(bundle, []string{dir})
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrBundleMissing)
		assert.Contains(t, err.Error(), "ignored: "+corrupt+" has sha256")
	})
	t.Run("missing everywhere", func(t *testing.T) {
		first, second := t.TempDir(), t.TempDir()
		_, err := FindBundle(bundle, []string{first, second})
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrBundleMissing)
		assert.Contains(t, err.Error(), bundle.Name)
		assert.Contains(t, err.Error(), "driver 620.73.04")
		assert.Contains(t, err.Error(), first+", "+second)
		assert.NotContains(t, err.Error(), "ignored")
	})
	t.Run("directory with the bundle name", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(dir, bundle.Name), 0o755))
		_, err := FindBundle(bundle, []string{dir})
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrBundleMissing)
		assert.Contains(t, err.Error(), "not a regular file")
	})
}

func TestBundleURL(t *testing.T) {
	bundle := embedded.GPUBundle{URL: "https://example.org/releases/download/x/x.img"}

	t.Setenv(BundleURLEnv, "")
	assert.Equal(t, bundle.URL, BundleURL(bundle))
	assert.Empty(t, BundleURL(embedded.GPUBundle{}))

	t.Setenv(BundleURLEnv, "http://mirror.local/x.img")
	assert.Equal(t, "http://mirror.local/x.img", BundleURL(bundle))
	assert.Equal(t, "http://mirror.local/x.img", BundleURL(embedded.GPUBundle{}))
}

func TestDownloadBundle(t *testing.T) {
	content := bytes.Repeat([]byte("squashfs"), 1000)
	bundle := testBundle(content)

	tests := []struct {
		name    string
		handler http.HandlerFunc
		wantErr string
	}{
		{
			name: "success",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(content)
			},
		},
		{
			name:    "not found",
			handler: http.NotFound,
			wantErr: "404 Not Found",
		},
		{
			name: "wrong content",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(bytes.Repeat([]byte("x"), len(content)))
			},
			wantErr: "sha256",
		},
		{
			name: "short body",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(content[:100])
			},
			wantErr: "got 100 bytes, want 8000",
		},
		{
			name: "oversized body",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(append(content, bytes.Repeat([]byte("y"), 5000)...))
			},
			wantErr: "got 8001 bytes, want 8000",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(tt.handler)
			defer server.Close()
			dir := filepath.Join(t.TempDir(), "gpu")
			var progress bytes.Buffer

			path, err := DownloadBundle(context.Background(), server.URL+"/"+bundle.Name, dir, bundle, &progress)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.NoFileExists(t, filepath.Join(dir, bundle.Name))
				assert.Empty(t, dirEntries(t, dir), "no temporary file is left")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, filepath.Join(dir, bundle.Name), path)
			info, err := os.Stat(path)
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o644), info.Mode().Perm())
			assert.Equal(t, []string{bundle.Name}, dirEntries(t, dir), "no temporary file is left")
			require.NoError(t, VerifyBundle(path, bundle))
			assert.Contains(t, progress.String(), "of 0 MiB")
		})
	}
}

func TestDownloadBundleRejectsOtherSchemes(t *testing.T) {
	bundle := testBundle([]byte("x"))
	for _, url := range []string{"file:///etc/passwd", "ftp://example.org/x.img", "/tmp/x.img", ""} {
		t.Run(url, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "gpu")
			_, err := DownloadBundle(context.Background(), url, dir, bundle, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "only http(s) is supported")
			assert.NoDirExists(t, dir, "nothing is created")
		})
	}
}

func TestDownloadBundleCancel(t *testing.T) {
	content := bytes.Repeat([]byte("squashfs"), 1000)
	bundle := testBundle(content)
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(content[:100])
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-started
		cancel()
	}()
	dir := t.TempDir()
	_, err := DownloadBundle(ctx, server.URL, dir, bundle, nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, dirEntries(t, dir), "no temporary file is left")
}

func TestStaleBundles(t *testing.T) {
	keep := testBundle([]byte("current"))
	dir := t.TempDir()
	files := []string{
		keep.Name,
		"kastl-gpu-610.1.2-0123456789ab.img",
		"kastl-gpu-notes.txt",
		"other.img",
		".kastl-gpu-610.1.2-0123456789ab.img.tmp-1", // old: interrupted
		".kastl-gpu-610.1.2-0123456789ab.img.tmp-2", // recent: maybe in progress
	}
	for _, name := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644))
	}
	old := time.Now().Add(-2 * staleTempAge)
	require.NoError(t, os.Chtimes(filepath.Join(dir, ".kastl-gpu-610.1.2-0123456789ab.img.tmp-1"), old, old))
	// Only regular files count.
	require.NoError(t, os.Mkdir(filepath.Join(dir, "kastl-gpu-dir.img"), 0o755))
	require.NoError(t, os.Symlink(keep.Name, filepath.Join(dir, "kastl-gpu-link.img")))
	reasons := func(stale []StaleBundle) map[string]string {
		m := map[string]string{}
		for _, s := range stale {
			m[filepath.Base(s.Path)] = s.Reason
			assert.Equal(t, int64(1), s.Size)
		}
		return m
	}

	// Used from this directory: its own bundle stays.
	stale, err := StaleBundles(dir, keep, filepath.Join(dir, keep.Name))
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"kastl-gpu-610.1.2-0123456789ab.img":        "of another kastl build",
		".kastl-gpu-610.1.2-0123456789ab.img.tmp-1": "left over by an interrupted download",
	}, reasons(stale))

	// Used from the host OS installation: the copy here is not needed.
	stale, err = StaleBundles(dir, keep, "/usr/lib/kastl/gpu/"+keep.Name)
	require.NoError(t, err)
	assert.Equal(t, "a copy of /usr/lib/kastl/gpu/"+keep.Name, reasons(stale)[keep.Name])

	// On use only old temporary files go: bundles of other builds may be in use by them.
	interrupted, err := InterruptedDownloads(dir)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		".kastl-gpu-610.1.2-0123456789ab.img.tmp-1": "left over by an interrupted download",
	}, reasons(interrupted))

	removed, err := RemoveBundles(stale)
	require.NoError(t, err)
	assert.Len(t, removed, 3)
	assert.ElementsMatch(t, []string{
		"kastl-gpu-notes.txt", "other.img", ".kastl-gpu-610.1.2-0123456789ab.img.tmp-2", "kastl-gpu-dir.img", "kastl-gpu-link.img",
	}, dirEntries(t, dir))
	removed, err = RemoveBundles(stale)
	require.NoError(t, err)
	assert.Empty(t, removed, "gone already")

	t.Run("missing directory", func(t *testing.T) {
		stale, err := StaleBundles(filepath.Join(t.TempDir(), "missing"), keep, "")
		assert.NoError(t, err)
		assert.Empty(t, stale)
	})
	t.Run("not a directory", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(file, nil, 0o644))
		_, err := StaleBundles(file, keep, "")
		assert.ErrorContains(t, err, "list")
		_, err = InterruptedDownloads(file)
		assert.ErrorContains(t, err, "list")
	})
	t.Run("remove fails", func(t *testing.T) {
		full := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(full, "x"), nil, 0o644))
		_, err := RemoveBundles([]StaleBundle{{Path: full}})
		assert.ErrorContains(t, err, "remove "+full, "a non-empty directory cannot be removed")
	})
}

func TestCopyBundle(t *testing.T) {
	content := bytes.Repeat([]byte("squashfs"), 1000)
	bundle := testBundle(content)

	tests := []struct {
		name    string
		source  []byte
		missing bool
		wantErr string
	}{
		{name: "success", source: content},
		{name: "wrong content", source: bytes.Repeat([]byte("x"), len(content)), wantErr: "sha256"},
		{name: "shorter source", source: content[:100], wantErr: "got 100 bytes, want 8000"},
		{name: "longer source", source: append(bytes.Clone(content), 'y'), wantErr: "got 8001 bytes, want 8000"},
		{name: "missing source", missing: true, wantErr: "open"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := filepath.Join(t.TempDir(), "kastl-gpu.img")
			if !tt.missing {
				require.NoError(t, os.WriteFile(src, tt.source, 0o600))
			}
			dir := filepath.Join(t.TempDir(), "gpu")

			path, err := CopyBundle(src, dir, bundle)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.NoFileExists(t, filepath.Join(dir, bundle.Name))
				assert.Empty(t, dirEntries(t, dir), "no temporary file is left")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, filepath.Join(dir, bundle.Name), path)
			info, err := os.Stat(path)
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o644), info.Mode().Perm())
			assert.Equal(t, []string{bundle.Name}, dirEntries(t, dir), "no temporary file is left")
			require.NoError(t, VerifyBundle(path, bundle))
		})
	}

	t.Run("directory cannot be created", func(t *testing.T) {
		src := filepath.Join(t.TempDir(), "kastl-gpu.img")
		require.NoError(t, os.WriteFile(src, content, 0o600))
		file := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(file, nil, 0o644))
		_, err := CopyBundle(src, filepath.Join(file, "gpu"), bundle)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "create")
	})
}

func TestBundleDirs(t *testing.T) {
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)

	assert.Equal(t, []string{SystemBundleDir, filepath.Join(data, "kastl", "gpu")}, BundleDirs(),
		"the directory of the kastl binary is not searched")
	dir, err := UserBundleDir()
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(data, "kastl", "gpu"), dir)

	exe, err := os.Executable()
	require.NoError(t, err)
	build, err := BuildBundleDir()
	require.NoError(t, err)
	assert.Equal(t, filepath.Dir(exe), build)
}
