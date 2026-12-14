// Command gpu-bundle names the GPU bundle of a build and records its description for kastl
// (task build).
//
// Usage: gpu-bundle <bundle dir> <packed dir> <output dir> [<release URL>]
//
// It reads kastl-gpu.img and kastl-gpu.json (driver version, kernel release) written by
// third_party/scripts/build-nvidia.sh from the bundle dir, writes the description with name,
// SHA256 and size to <packed dir>/gpu-bundle.json (embedded into kastl) and copies the image to
// <output dir>/<name>, next to bin/kastl. Bundles of other builds in the output dir are removed.
// With a release URL (the download directory of the release kastl is published in, e.g.
// https://git.example/org/kastl/releases/download/v1.0.0, see task release), the description
// records <release URL>/<name> as download URL.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/kastl-dev/kastl/internal/embedded"
)

func main() {
	err := run(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "gpu-bundle:", err)
		os.Exit(1)
	}
}

// run describes the bundle and installs it, see the package documentation.
func run(args []string) error {
	if len(args) != 3 && len(args) != 4 {
		return errors.New("usage: gpu-bundle <bundle dir> <packed dir> <output dir> [<release URL>]")
	}
	bundleDir, packedDir, outDir := args[0], args[1], args[2]

	var meta struct {
		DriverVersion string `json:"driverVersion"`
		KernelRelease string `json:"kernelRelease"`
	}
	data, err := os.ReadFile(filepath.Join(bundleDir, "kastl-gpu.json"))
	if err != nil {
		return fmt.Errorf("read bundle metadata: %w", err)
	}
	err = json.Unmarshal(data, &meta)
	if err != nil {
		return fmt.Errorf("decode %s: %w", filepath.Join(bundleDir, "kastl-gpu.json"), err)
	}

	image := filepath.Join(bundleDir, "kastl-gpu.img")
	sum, size, err := hashFile(image)
	if err != nil {
		return err
	}
	bundle := embedded.GPUBundle{
		Name:          embedded.GPUBundleName(meta.DriverVersion, sum),
		SHA256:        sum,
		Size:          size,
		DriverVersion: meta.DriverVersion,
		KernelRelease: meta.KernelRelease,
	}
	if len(args) == 4 && args[3] != "" {
		bundle.URL = strings.TrimSuffix(args[3], "/") + "/" + bundle.Name
	}
	err = bundle.Validate()
	if err != nil {
		return err
	}

	err = installImage(image, outDir, bundle.Name, sum)
	if err != nil {
		return err
	}

	description, err := json.MarshalIndent(bundle, "", "  ")
	if err != nil {
		return fmt.Errorf("encode bundle description: %w", err)
	}
	err = os.MkdirAll(packedDir, 0o755)
	if err != nil {
		return fmt.Errorf("create %s: %w", packedDir, err)
	}
	err = writeAtomic(filepath.Join(packedDir, "gpu-bundle.json"), append(description, '\n'))
	if err != nil {
		return err
	}
	fmt.Printf("%s: %d MiB, driver %s, sha256 %s\n", bundle.Name, size>>20, bundle.DriverVersion, sum)
	return nil
}

// hashFile returns the hex encoded SHA256 and the size of the file at path.
func hashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, fmt.Errorf("open bundle: %w", err)
	}
	defer func() {
		_ = f.Close() // Read-only.
	}()
	hash := sha256.New()
	size, err := io.Copy(hash, f)
	if err != nil {
		return "", 0, fmt.Errorf("read %s: %w", path, err)
	}
	return hex.EncodeToString(hash.Sum(nil)), size, nil
}

// installImage copies image (SHA256 sum) to outDir/name unless a regular file with that
// content is there already and removes bundles of other builds from outDir. The name alone
// proves nothing: bin/ is a writable mount in kastl's own VM, which could plant a file of
// the predictable name that 'task release' would then publish.
func installImage(image, outDir, name, sum string) error {
	err := os.MkdirAll(outDir, 0o755)
	if err != nil {
		return fmt.Errorf("create %s: %w", outDir, err)
	}
	entries, err := os.ReadDir(outDir)
	if err != nil {
		return fmt.Errorf("list %s: %w", outDir, err)
	}
	for _, e := range entries {
		if e.Name() == name || !strings.HasPrefix(e.Name(), "kastl-gpu-") || !strings.HasSuffix(e.Name(), ".img") {
			continue
		}
		err = os.Remove(filepath.Join(outDir, e.Name()))
		if err != nil {
			return fmt.Errorf("remove outdated bundle: %w", err)
		}
	}

	target := filepath.Join(outDir, name)
	info, err := os.Lstat(target)
	if err == nil && info.Mode().IsRegular() {
		existing, _, hashErr := hashFile(target)
		if hashErr == nil && existing == sum {
			return nil
		}
	}

	src, err := os.Open(image)
	if err != nil {
		return fmt.Errorf("open bundle: %w", err)
	}
	defer func() {
		_ = src.Close() // Read-only.
	}()
	tmp, err := os.CreateTemp(outDir, "."+name+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	defer func() {
		_ = os.Remove(tmp.Name()) // No-op after a successful rename.
	}()
	_, err = io.Copy(tmp, src)
	if err != nil {
		_ = tmp.Close() // The copy error takes precedence.
		return fmt.Errorf("copy bundle to %s: %w", tmp.Name(), err)
	}
	err = tmp.Chmod(0o644)
	if err != nil {
		_ = tmp.Close() // The chmod error takes precedence.
		return fmt.Errorf("chmod %s: %w", tmp.Name(), err)
	}
	err = tmp.Close()
	if err != nil {
		return fmt.Errorf("close %s: %w", tmp.Name(), err)
	}
	err = os.Rename(tmp.Name(), target)
	if err != nil {
		return fmt.Errorf("rename %s: %w", target, err)
	}
	return nil
}

// writeAtomic writes data to path through a temporary file.
func writeAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	err := os.WriteFile(tmp, data, 0o644)
	if err != nil {
		return fmt.Errorf("write %s: %w", tmp, err)
	}
	err = os.Rename(tmp, path)
	if err != nil {
		_ = os.Remove(tmp) // The rename error takes precedence.
		return fmt.Errorf("rename %s: %w", path, err)
	}
	return nil
}
