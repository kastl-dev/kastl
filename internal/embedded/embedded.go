// Package embedded provides the cloud-hypervisor binary, the guest kernel and the guest
// binaries (agent, git-lfs-transfer, e2fsck) compiled into kastl.
//
// The assets are built from vendored, signature-verified sources (task build), gzip compressed
// with Pack (cmd/pack-assets) and embedded with the build tag "embedvm". At runtime they are
// decompressed into a content-addressed cache directory and their checksum is verified before
// every use.
package embedded

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// pruneGracePeriod protects cache entries used recently by another kastl build from pruning.
// Without it, a concurrently running kastl of a different version could lose its freshly
// extracted asset between extracting and executing it.
const pruneGracePeriod = 24 * time.Hour

// ErrNotEmbedded is returned when kastl was built without embedded assets.
var ErrNotEmbedded = errors.New("kastl was built without embedded cloud-hypervisor and kernel (build with 'task build')")

// Asset names.
const (
	CloudHypervisor = "cloud-hypervisor"
	Kernel          = "vmlinux"
	// Agent is the guest init process (cmd/agent).
	Agent = "kastl-agent"
	// LFSTransfer is the Git LFS SSH transfer server for the guest (cmd/lfs-transfer).
	LFSTransfer = "git-lfs-transfer"
	// E2fsck is the static e2fsck the guest agent checks the root and data disks with
	// (built from e2fsprogs by task third-party:build:e2fsprogs).
	E2fsck = "e2fsck"
)

// asset is an embedded file, packed with Pack, with its extraction mode.
type asset struct {
	packed []byte
	mode   os.FileMode
}

// Path extracts the named asset (if needed) and returns the path of the verified file.
// Cache entries of assets from other kastl builds are removed.
func Path(name string) (string, error) {
	all := assets()
	a, ok := all[name]
	if !ok || len(a.packed) == 0 {
		return "", ErrNotEmbedded
	}

	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("resolve cache directory: %w", err)
	}
	dir := filepath.Join(cacheDir, "kastl", "embedded")

	path, err := extract(dir, name, a)
	if err != nil {
		return "", err
	}

	err = prune(dir, all, time.Now().Add(-pruneGracePeriod))
	if err != nil {
		return "", err
	}
	return path, nil
}

// prune removes cache entries whose digest does not belong to any of the given assets and
// that were last used before cutoff (extract touches the entry directory on every use).
// Only directories named like a SHA256 digest are touched. Running processes keep using
// deleted files, so a VM started by an earlier kastl build is not affected.
func prune(dir string, keep map[string]asset, cutoff time.Time) error {
	digests := make(map[string]bool, len(keep))
	for name, a := range keep {
		digest, err := packedDigest(a.packed)
		if err != nil {
			return fmt.Errorf("embedded asset %s: %w", name, err)
		}
		digests[digest] = true
	}

	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", dir, err)
	}

	for _, e := range entries {
		if !e.IsDir() || !digestRe.MatchString(e.Name()) || digests[e.Name()] {
			continue
		}
		info, err := e.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue // Removed concurrently.
		}
		if err != nil {
			return fmt.Errorf("stat cache entry %s: %w", e.Name(), err)
		}
		if info.ModTime().After(cutoff) {
			continue // Used recently, possibly by another kastl build.
		}
		err = os.RemoveAll(filepath.Join(dir, e.Name()))
		if err != nil {
			return fmt.Errorf("remove outdated cache entry %s: %w", e.Name(), err)
		}
	}
	return nil
}

// digestRe matches hex encoded SHA256 digests used as cache directory names.
var digestRe = regexp.MustCompile(`^[a-f0-9]{64}$`)

// extract decompresses the asset to <dir>/<sha256>/<name> unless a file with the expected
// checksum already exists, and returns its path. The decompressed content must match the
// checksum recorded in the packed asset.
func extract(dir, name string, a asset) (string, error) {
	want, err := packedDigest(a.packed)
	if err != nil {
		return "", fmt.Errorf("extract embedded asset %s: %w", name, err)
	}
	path := filepath.Join(dir, want, name)

	existing, err := fileDigest(path)
	if err == nil && existing == want {
		return path, touch(filepath.Dir(path))
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	err = os.MkdirAll(filepath.Dir(path), 0o700)
	if err != nil {
		return "", fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), "."+name+".tmp-*")
	if err != nil {
		return "", fmt.Errorf("create temp file: %w", err)
	}
	defer func() {
		_ = os.Remove(tmp.Name()) // No-op after a successful rename.
	}()

	got, err := unpack(tmp, a.packed)
	if err != nil {
		_ = tmp.Close() // The unpack error takes precedence.
		return "", fmt.Errorf("extract embedded asset %s: %w", name, err)
	}
	if got != want {
		_ = tmp.Close() // The checksum error takes precedence.
		return "", fmt.Errorf("extract embedded asset %s: decompressed checksum %s, want %s", name, got, want)
	}
	err = tmp.Chmod(a.mode)
	if err != nil {
		_ = tmp.Close() // The chmod error takes precedence.
		return "", fmt.Errorf("chmod %s: %w", tmp.Name(), err)
	}
	err = tmp.Close()
	if err != nil {
		return "", fmt.Errorf("close %s: %w", tmp.Name(), err)
	}

	err = os.Rename(tmp.Name(), path)
	if err != nil {
		return "", fmt.Errorf("rename %s: %w", path, err)
	}
	return path, touch(filepath.Dir(path))
}

// touch sets the modification time of path to now; it marks a cache entry as used.
func touch(path string) error {
	now := time.Now()
	err := os.Chtimes(path, now, now)
	if err != nil {
		return fmt.Errorf("mark cache entry %s as used: %w", path, err)
	}
	return nil
}

// fileDigest returns the hex encoded SHA256 of the file at path.
func fileDigest(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}
