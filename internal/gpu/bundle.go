// Package gpu finds the GPU bundle of this kastl build and inspects the NVIDIA GPUs of the host
// for passthrough (VFIO).
package gpu

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kastl-dev/kastl/internal/embedded"
)

// SystemBundleDir is where the host OS installs the GPU bundle together with kastl.
const SystemBundleDir = "/usr/lib/kastl/gpu"

// BundleURLEnv overrides the download URL of the GPU bundle (host environment only, never
// config: the repository config comes from the VM).
const BundleURLEnv = "KASTL_GPU_BUNDLE_URL"

// BundleWithoutGPUEnv=1 attaches the GPU bundle to VMs without a GPU. Only the end-to-end tests
// set it (host environment, never config): the guest then mounts the bundle and loads the
// signed modules, which fail only for lack of a GPU, proving the signature chain works.
const BundleWithoutGPUEnv = "KASTL_GPU_BUNDLE_WITHOUT_GPU"

// ErrBundleMissing is returned when no file with the bundle's SHA256 is installed.
var ErrBundleMissing = errors.New("GPU bundle not found")

// BundleDirs returns the directories the GPU bundle is used from, in order: the host OS
// installation and the user's data directory (downloads and copies). Only a file with the
// expected SHA256 is used, so a bundle of another kastl build in either is ignored. Both are
// out of reach of every VM (root-owned, resp. kastl's own directory, which mounts must not
// reach), so the file cannot change between the check and cloud-hypervisor opening it.
func BundleDirs() []string {
	dirs := []string{SystemBundleDir}
	dir, err := UserBundleDir()
	if err == nil {
		dirs = append(dirs, dir)
	}
	return dirs
}

// BuildBundleDir returns the directory of the kastl binary, where 'task build' puts the bundle
// (bin/). A bundle there is never used in place: that directory may be a writable mount of a
// VM (as in kastl's own project), which could swap the file after the check. CopyBundle copies
// it into UserBundleDir, checking the bytes it writes.
func BuildBundleDir() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("locate kastl executable: %w", err)
	}
	return filepath.Dir(exe), nil
}

// UserBundleDir is the directory downloads go to.
func UserBundleDir() (string, error) {
	data, err := userDataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(data, "kastl", "gpu"), nil
}

// userDataDir returns $XDG_DATA_HOME or ~/.local/share.
func userDataDir() (string, error) {
	dir := os.Getenv("XDG_DATA_HOME")
	if dir != "" {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve data directory: %w", err)
	}
	return filepath.Join(home, ".local", "share"), nil
}

// FindBundle returns the path of the bundle file in the first of dirs that holds it with the
// expected size and SHA256. A file with the right name but other content (a corrupt download,
// another build) is skipped. Without a match the error wraps ErrBundleMissing.
func FindBundle(bundle embedded.GPUBundle, dirs []string) (string, error) {
	var mismatches []string
	for _, dir := range dirs {
		path := filepath.Join(dir, bundle.Name)
		err := VerifyBundle(path, bundle)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			mismatches = append(mismatches, err.Error())
			continue
		}
		return path, nil
	}
	msg := fmt.Sprintf("%v: %s (driver %s) in %s", ErrBundleMissing, bundle.Name, bundle.DriverVersion, strings.Join(dirs, ", "))
	if len(mismatches) > 0 {
		msg += "; ignored: " + strings.Join(mismatches, "; ")
	}
	return "", fmt.Errorf("%s: %w", msg, ErrBundleMissing)
}

// VerifyBundle checks that the file at path is the bundle: a regular file with its size and
// SHA256. A missing file returns an error wrapping os.ErrNotExist.
func VerifyBundle(path string, bundle embedded.GPUBundle) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer func() {
		_ = f.Close() // Read-only.
	}()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	if info.Size() != bundle.Size {
		return fmt.Errorf("%s has %d bytes, want %d", path, info.Size(), bundle.Size)
	}
	hash := sha256.New()
	_, err = io.Copy(hash, f)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	sum := hex.EncodeToString(hash.Sum(nil))
	if sum != bundle.SHA256 {
		return fmt.Errorf("%s has sha256 %s, want %s", path, sum, bundle.SHA256)
	}
	return nil
}

// BundleURL returns the download URL of the bundle: BundleURLEnv if set, else the release URL
// recorded at build time (empty if the build set none).
func BundleURL(bundle embedded.GPUBundle) string {
	url := os.Getenv(BundleURLEnv)
	if url != "" {
		return url
	}
	return bundle.URL
}

// DownloadBundle downloads the bundle from url into dir and returns its path. The download
// goes to a temporary file that is renamed only after size and SHA256 matched, so neither an
// interrupted nor a tampered download is ever used; the server needs no trust. progress
// receives a line now and then (may be nil).
func DownloadBundle(ctx context.Context, url, dir string, bundle embedded.GPUBundle, progress io.Writer) (string, error) {
	if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") {
		return "", fmt.Errorf("GPU bundle URL %q: only http(s) is supported", url)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("download GPU bundle: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("download GPU bundle: %w", err)
	}
	defer func() {
		_ = resp.Body.Close() // Read below.
	}()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download GPU bundle from %s: %s", url, resp.Status)
	}

	return installBundle(dir, bundle, &progressReader{r: resp.Body, total: bundle.Size, out: progress})
}

// CopyBundle copies the bundle file at src into dir (see BuildBundleDir) and returns the path
// of the copy. Size and SHA256 are checked on the bytes written, not on src, which may change
// meanwhile.
func CopyBundle(src, dir string, bundle embedded.GPUBundle) (string, error) {
	f, err := os.Open(src)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", src, err)
	}
	defer func() {
		_ = f.Close() // Read-only.
	}()
	return installBundle(dir, bundle, f)
}

// installBundle writes the bundle read from src into a temporary file in dir and renames it
// to its name only after size and SHA256 of the written bytes matched, so neither an
// interrupted nor a tampered source is ever used.
func installBundle(dir string, bundle embedded.GPUBundle, src io.Reader) (string, error) {
	err := os.MkdirAll(dir, 0o755)
	if err != nil {
		return "", fmt.Errorf("create %s: %w", dir, err)
	}
	f, err := os.CreateTemp(dir, "."+bundle.Name+".tmp-*")
	if err != nil {
		return "", fmt.Errorf("create temp file: %w", err)
	}
	defer func() {
		_ = os.Remove(f.Name()) // No-op after a successful rename.
	}()

	hash := sha256.New()
	// One byte more than expected reveals an oversized source without reading it all.
	written, err := io.Copy(io.MultiWriter(f, hash), io.LimitReader(src, bundle.Size+1))
	if err != nil {
		_ = f.Close() // The copy error takes precedence.
		return "", fmt.Errorf("write GPU bundle: %w", err)
	}
	err = f.Close()
	if err != nil {
		return "", fmt.Errorf("close %s: %w", f.Name(), err)
	}
	if written != bundle.Size {
		return "", fmt.Errorf("GPU bundle: got %d bytes, want %d (not used)", written, bundle.Size)
	}
	sum := hex.EncodeToString(hash.Sum(nil))
	if sum != bundle.SHA256 {
		return "", fmt.Errorf("GPU bundle: sha256 %s, want %s (not used)", sum, bundle.SHA256)
	}

	path := filepath.Join(dir, bundle.Name)
	err = os.Chmod(f.Name(), 0o644)
	if err != nil {
		return "", fmt.Errorf("chmod %s: %w", f.Name(), err)
	}
	err = os.Rename(f.Name(), path)
	if err != nil {
		return "", fmt.Errorf("rename %s: %w", path, err)
	}
	return path, nil
}

// progressReader reports the download progress to out every few seconds.
type progressReader struct {
	r     io.Reader
	total int64
	out   io.Writer
	done  int64
	last  time.Time
}

// Read reads from the wrapped reader and reports the progress.
func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.done += int64(n)
	if p.out != nil && (time.Since(p.last) > 3*time.Second || errors.Is(err, io.EOF)) {
		p.last = time.Now()
		_, _ = fmt.Fprintf(p.out, "  %d of %d MiB\n", p.done>>20, p.total>>20) // Progress only.
	}
	return n, err
}

// StaleBundle is a file in the user's bundle directory that no kastl needs (see StaleBundles).
type StaleBundle struct {
	Path string
	Size int64
	// Reason says why it is not needed.
	Reason string
}

// staleTempAge is the age after which a temporary file of installBundle counts as left over
// by an interrupted download; a younger one may belong to a download in progress.
const staleTempAge = 24 * time.Hour

// StaleBundles returns the files in dir (the user's bundle directory) that this kastl build does
// not need: bundles of other builds (named kastl-gpu-*.img), its own bundle when it is used from
// another directory (used, e.g. the host OS installation; empty if unknown) and temporary files
// of downloads interrupted more than a day ago. Other files are left alone. Only 'kastl prune'
// removes all of them; a start removes InterruptedDownloads only, as another kastl build (a
// release and a self-built one) may use or be about to use its own bundle at any time.
func StaleBundles(dir string, keep embedded.GPUBundle, used string) ([]StaleBundle, error) {
	return scanBundleDir(dir, func(name, path string) string {
		switch {
		case !strings.HasPrefix(name, "kastl-gpu-") || !strings.HasSuffix(name, ".img"):
			return ""
		case name != keep.Name:
			return "of another kastl build"
		case used != "" && used != path:
			return "a copy of " + used
		}
		return ""
	})
}

// InterruptedDownloads returns the temporary files in dir (the user's bundle directory) of
// downloads interrupted more than a day ago; younger ones may belong to a download in
// progress. Bundles are never included, whichever kastl build they belong to.
func InterruptedDownloads(dir string) ([]StaleBundle, error) {
	return scanBundleDir(dir, func(string, string) string { return "" })
}

// scanBundleDir returns the regular files of dir that are temporary files of downloads
// interrupted more than staleTempAge ago or for which reason returns a non-empty reason.
func scanBundleDir(dir string, reason func(name, path string) string) ([]StaleBundle, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", dir, err)
	}
	var stale []StaleBundle
	for _, e := range entries {
		name := e.Name()
		if !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue // Removed meanwhile.
		}
		path := filepath.Join(dir, name)
		why := reason(name, path)
		if strings.HasPrefix(name, ".kastl-gpu-") && strings.Contains(name, ".img.tmp-") {
			if time.Since(info.ModTime()) < staleTempAge {
				continue
			}
			why = "left over by an interrupted download"
		}
		if why != "" {
			stale = append(stale, StaleBundle{Path: path, Size: info.Size(), Reason: why})
		}
	}
	return stale, nil
}

// RemoveBundles deletes the stale bundles and returns those it removed.
func RemoveBundles(stale []StaleBundle) ([]StaleBundle, error) {
	var removed []StaleBundle
	for _, bundle := range stale {
		err := os.Remove(bundle.Path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return removed, fmt.Errorf("remove %s: %w", bundle.Path, err)
		}
		removed = append(removed, bundle)
	}
	return removed, nil
}
