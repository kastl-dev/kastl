package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/kastl-dev/kastl/internal/seed"
)

// ImageInfo describes the built guest image.
type ImageInfo struct {
	// Image is the podman image name the root disk was built from.
	Image string `json:"image"`
	// User is the image USER, if any.
	User string `json:"user"`
	// Env is the image environment as KEY=VALUE pairs.
	Env []string `json:"env"`
	// Users maps user names of the image's /etc/passwd to their IDs.
	Users map[string]UserID `json:"users"`
	// HomeHash is a content hash of the image's /home ("none" without one). The data disk is
	// initialized from it once; see HomeHashFile.
	HomeHash string `json:"homeHash"`
	// AgentLevel is seed.AgentLevel of the kastl that built the root disk (0: built before
	// levels were recorded).
	AgentLevel int `json:"agentLevel,omitempty"`
}

// HomeHashFile returns the file recording ImageInfo.HomeHash of the image the data disk
// was created with. Later images with another /home do not change the VM's /home.
func (p Paths) HomeHashFile() string { return filepath.Join(p.Data, "home-hash") }

// ImageHomeChanged reports whether the /home of the current image (homeHash) differs from
// the one the data disk was initialized with. Without a data disk nothing changed.
func (p Paths) ImageHomeChanged(homeHash string) (bool, error) {
	data, err := os.ReadFile(p.HomeHashFile())
	if errors.Is(err, os.ErrNotExist) {
		return false, nil // No data disk yet.
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", p.HomeHashFile(), err)
	}
	return strings.TrimSpace(string(data)) != homeHash, nil
}

// UserID holds the numeric IDs of a guest user.
type UserID struct {
	UID int `json:"uid"`
	GID int `json:"gid"`
}

// GuestInfo holds facts about the running guest discovered by the host.
type GuestInfo struct {
	// RepoPath is the absolute path of the repository copy inside the guest.
	RepoPath string `json:"repoPath"`
	// RepoCopied is set once the initial push into the guest repository succeeded.
	RepoCopied bool `json:"repoCopied"`
	// OnCreateDone is set once run.onCreate completed successfully.
	OnCreateDone bool `json:"onCreateDone"`
}

// ReadJSON decodes the JSON file at path into v.
func ReadJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	err = json.Unmarshal(data, v)
	if err != nil {
		return fmt.Errorf("decode %s: %w", path, err)
	}
	return nil
}

// WriteJSON atomically writes v as indented JSON to path.
func WriteJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %s: %w", path, err)
	}
	return WriteFileAtomic(path, append(data, '\n'), 0o600)
}

// WriteFileAtomic writes data to a temporary file and renames it to path.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file for %s: %w", path, err)
	}
	defer func() {
		_ = os.Remove(tmp.Name()) // No-op after a successful rename.
	}()

	_, err = tmp.Write(data)
	if err != nil {
		_ = tmp.Close() // The write error takes precedence.
		return fmt.Errorf("write %s: %w", tmp.Name(), err)
	}
	err = tmp.Chmod(perm)
	if err != nil {
		_ = tmp.Close() // The chmod error takes precedence.
		return fmt.Errorf("chmod %s: %w", tmp.Name(), err)
	}
	// Flush the data before the rename, otherwise a crash can leave an empty file behind.
	err = tmp.Sync()
	if err != nil {
		_ = tmp.Close() // The sync error takes precedence.
		return fmt.Errorf("sync %s: %w", tmp.Name(), err)
	}
	err = tmp.Close()
	if err != nil {
		return fmt.Errorf("close %s: %w", tmp.Name(), err)
	}

	err = os.Rename(tmp.Name(), path)
	if err != nil {
		return fmt.Errorf("rename %s to %s: %w", tmp.Name(), path, err)
	}

	// Persist the rename itself. Best effort: the file content is already safe and
	// some filesystems do not support syncing directories.
	syncDir(filepath.Dir(path))
	return nil
}

// syncDir fsyncs a directory to persist renames in it. Errors are ignored (best effort).
func syncDir(dir string) {
	file, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = file.Sync()  // Best effort, see WriteFileAtomic.
	_ = file.Close() // Read-only descriptor.
}

// WriteSeed encodes s and writes it as the seed disk image.
func (p Paths) WriteSeed(s *seed.Seed) error {
	data, err := seed.Encode(s)
	if err != nil {
		return err
	}
	return WriteFileAtomic(p.SeedDisk(), data, 0o600)
}

// EnsureDataDisk creates the sparse ext4 data disk if it does not exist yet.
// The filesystem root is owned by root:root so the guest sees normal ownership.
func (p Paths) EnsureDataDisk(sizeBytes int64) (created bool, err error) {
	path := p.DataDisk()
	_, err = os.Stat(path)
	if err == nil {
		return false, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("stat data disk %s: %w", path, err)
	}

	tmp := path + ".tmp"
	cmd := exec.Command("mkfs.ext4", "-q", "-F",
		"-L", "kastl-data",
		"-E", "root_owner=0:0",
		tmp, strconv.FormatInt(sizeBytes/1024, 10)+"k",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		_ = os.Remove(tmp) // Best effort cleanup of the partial image.
		return false, fmt.Errorf("mkfs.ext4 data disk: %w: %s", err, out)
	}

	err = os.Rename(tmp, path)
	if err != nil {
		return false, fmt.Errorf("rename data disk: %w", err)
	}
	return true, nil
}

// diskSizeAlignment is the granularity of data disk sizes: one filesystem block.
const diskSizeAlignment = 4096

// AlignDiskSize rounds sizeBytes down to whole filesystem blocks, the size GrowDataDisk
// gives the data disk.
func AlignDiskSize(sizeBytes int64) int64 {
	return sizeBytes - sizeBytes%diskSizeAlignment
}

// DataDiskSize returns the size of the data disk image in bytes.
func (p Paths) DataDiskSize() (int64, error) {
	info, err := os.Stat(p.DataDisk())
	if err != nil {
		return 0, fmt.Errorf("stat data disk: %w", err)
	}
	return info.Size(), nil
}

// GrowDataDisk enlarges the sparse data disk image to sizeBytes (rounded down to whole
// filesystem blocks) and returns the previous size. It never shrinks: a smaller size leaves
// the disk unchanged. The guest agent extends the filesystem on the next boot, so the VM
// must not be running. grown reports whether the image was enlarged.
func (p Paths) GrowDataDisk(sizeBytes int64) (previous int64, grown bool, err error) {
	previous, err = p.DataDiskSize()
	if err != nil {
		return 0, false, err
	}
	sizeBytes = AlignDiskSize(sizeBytes)
	if sizeBytes <= previous {
		return previous, false, nil
	}
	err = os.Truncate(p.DataDisk(), sizeBytes)
	if err != nil {
		return previous, false, fmt.Errorf("grow data disk: %w", err)
	}
	return previous, true, nil
}
