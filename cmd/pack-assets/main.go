// Command pack-assets compresses the assets embedded into kastl (task build).
//
// Usage: pack-assets <output dir> <file>...
//
// Every file is written as <output dir>/<base name>.gz by embedded.Pack, which records the
// SHA256 of the uncompressed content in the gzip header.
package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/kastl-dev/kastl/internal/embedded"
)

func main() {
	err := run(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "pack-assets:", err)
		os.Exit(1)
	}
}

// run packs the files given after the output directory in args.
func run(args []string) error {
	if len(args) < 2 {
		return errors.New("usage: pack-assets <output dir> <file> [<file> ...]")
	}
	outDir := args[0]
	err := os.MkdirAll(outDir, 0o755)
	if err != nil {
		return fmt.Errorf("create %s: %w", outDir, err)
	}
	for _, path := range args[1:] {
		err = packFile(outDir, path)
		if err != nil {
			return err
		}
	}
	return nil
}

// packFile writes path packed to <outDir>/<base name>.gz, replacing it atomically.
func packFile(outDir, path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read asset: %w", err)
	}
	var buf bytes.Buffer
	err = embedded.Pack(&buf, data)
	if err != nil {
		return fmt.Errorf("pack %s: %w", path, err)
	}

	target := filepath.Join(outDir, filepath.Base(path)+".gz")
	tmp := target + ".tmp"
	err = os.WriteFile(tmp, buf.Bytes(), 0o644)
	if err != nil {
		return fmt.Errorf("write %s: %w", tmp, err)
	}
	err = os.Rename(tmp, target)
	if err != nil {
		_ = os.Remove(tmp) // The rename error takes precedence.
		return fmt.Errorf("rename %s: %w", target, err)
	}
	fmt.Printf("%s: %d -> %d bytes\n", filepath.Base(target), len(data), buf.Len())
	return nil
}
