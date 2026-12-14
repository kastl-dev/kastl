package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/embedded"
)

// bundleImage is the content of the fake bundle image.
const bundleImage = "hsqs fake squashfs image"

// bundleDir writes kastl-gpu.img and kastl-gpu.json (unless meta is empty) to a temp dir.
func bundleDir(t *testing.T, meta string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kastl-gpu.img"), []byte(bundleImage), 0o600))
	if meta != "" {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "kastl-gpu.json"), []byte(meta), 0o644))
	}
	return dir
}

// readDescription reads packed/gpu-bundle.json.
func readDescription(t *testing.T, packed string) embedded.GPUBundle {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(packed, "gpu-bundle.json"))
	require.NoError(t, err)
	var b embedded.GPUBundle
	require.NoError(t, json.Unmarshal(data, &b))
	return b
}

func TestRun(t *testing.T) {
	const meta = `{"driverVersion":"620.73.04","kernelRelease":"6.18.66"}`
	sum := sha256.Sum256([]byte(bundleImage))
	digest := hex.EncodeToString(sum[:])
	name := embedded.GPUBundleName("620.73.04", digest)

	t.Run("describes and installs the bundle", func(t *testing.T) {
		src := bundleDir(t, meta)
		packed := filepath.Join(t.TempDir(), "packed")
		out := t.TempDir()
		for _, other := range []string{"kastl-gpu-610.1.2-0123456789ab.img", "kastl", "kastl-gpu-notes.txt"} {
			require.NoError(t, os.WriteFile(filepath.Join(out, other), []byte("old"), 0o644))
		}

		err := run([]string{src, packed, out})
		require.NoError(t, err)

		b := readDescription(t, packed)
		assert.Equal(t, embedded.GPUBundle{
			Name:          name,
			SHA256:        digest,
			Size:          int64(len(bundleImage)),
			DriverVersion: "620.73.04",
			KernelRelease: "6.18.66",
		}, b)
		assert.NoError(t, b.Validate())

		data, err := os.ReadFile(filepath.Join(out, name))
		require.NoError(t, err)
		assert.Equal(t, bundleImage, string(data))
		info, err := os.Stat(filepath.Join(out, name))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o644), info.Mode().Perm())

		assert.NoFileExists(t, filepath.Join(out, "kastl-gpu-610.1.2-0123456789ab.img"), "the bundle of another build is removed")
		assert.FileExists(t, filepath.Join(out, "kastl"))
		assert.FileExists(t, filepath.Join(out, "kastl-gpu-notes.txt"))
		entries, err := os.ReadDir(out)
		require.NoError(t, err)
		assert.Len(t, entries, 3, "no temporary file is left")

		// A second run keeps the installed image.
		err = run([]string{src, packed, out})
		require.NoError(t, err)
		assert.FileExists(t, filepath.Join(out, name))
	})

	t.Run("release URL", func(t *testing.T) {
		packed := t.TempDir()
		err := run([]string{bundleDir(t, meta), packed, t.TempDir(), "https://git.example/org/kastl/releases/download/v1.0.0/"})
		require.NoError(t, err)
		b := readDescription(t, packed)
		assert.Equal(t, "https://git.example/org/kastl/releases/download/v1.0.0/"+name, b.URL)
	})

	t.Run("empty release URL", func(t *testing.T) {
		packed := t.TempDir()
		err := run([]string{bundleDir(t, meta), packed, t.TempDir(), ""})
		require.NoError(t, err)
		assert.Empty(t, readDescription(t, packed).URL)
	})

	errorTests := []struct {
		name    string
		args    func(t *testing.T) []string
		wantErr string
	}{
		{name: "no arguments", args: func(*testing.T) []string { return nil }, wantErr: "usage"},
		{name: "two arguments", args: func(*testing.T) []string { return []string{"a", "b"} }, wantErr: "usage"},
		{name: "five arguments", args: func(*testing.T) []string { return []string{"a", "b", "c", "d", "e"} }, wantErr: "usage"},
		{
			name:    "missing metadata",
			args:    func(t *testing.T) []string { return []string{bundleDir(t, ""), t.TempDir(), t.TempDir()} },
			wantErr: "read bundle metadata",
		},
		{
			name:    "invalid metadata",
			args:    func(t *testing.T) []string { return []string{bundleDir(t, "{"), t.TempDir(), t.TempDir()} },
			wantErr: "decode",
		},
		{
			name: "invalid driver version",
			args: func(t *testing.T) []string {
				return []string{bundleDir(t, `{"driverVersion":"../1","kernelRelease":"6.18.66"}`), t.TempDir(), t.TempDir()}
			},
			wantErr: "invalid driver version",
		},
		{
			name: "release URL without https",
			args: func(t *testing.T) []string {
				return []string{bundleDir(t, meta), t.TempDir(), t.TempDir(), "http://git.example/releases"}
			},
			wantErr: "invalid url",
		},
		{
			name: "missing image",
			args: func(t *testing.T) []string {
				dir := bundleDir(t, meta)
				require.NoError(t, os.Remove(filepath.Join(dir, "kastl-gpu.img")))
				return []string{dir, t.TempDir(), t.TempDir()}
			},
			wantErr: "open bundle",
		},
	}
	for _, tt := range errorTests {
		t.Run(tt.name, func(t *testing.T) {
			args := tt.args(t)
			err := run(args)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			if len(args) >= 3 {
				assert.NoFileExists(t, filepath.Join(args[1], "gpu-bundle.json"), "no description is written")
			}
		})
	}
}

func TestInstallImageReplacesPlantedFile(t *testing.T) {
	dir := t.TempDir()
	image := filepath.Join(dir, "kastl-gpu.img")
	require.NoError(t, os.WriteFile(image, []byte(bundleImage), 0o644))
	sum := sha256.Sum256([]byte(bundleImage))
	hexSum := hex.EncodeToString(sum[:])
	outDir := filepath.Join(dir, "bin")
	require.NoError(t, os.MkdirAll(outDir, 0o755))
	name := embedded.GPUBundleName("1.0", hexSum)

	// A file of the predictable name with other content (planted through the bin/ mount).
	require.NoError(t, os.WriteFile(filepath.Join(outDir, name), []byte("planted"), 0o644))
	require.NoError(t, installImage(image, outDir, name, hexSum))
	got, err := os.ReadFile(filepath.Join(outDir, name))
	require.NoError(t, err)
	assert.Equal(t, bundleImage, string(got))
}
