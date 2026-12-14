package main

import (
	"fmt"
	"path/filepath"

	"github.com/kastl-dev/kastl/internal/gitguard"
	"github.com/kastl-dev/kastl/internal/termsafe"
	"github.com/kastl-dev/kastl/internal/vmfs"
)

// requireNoRepositories refuses writable shares that contain a Git repository: a .git, a
// bare repository or a worktree (gitguard.Find). The VM could rewrite its config, which Git
// on the host runs. config.MountSource finds .git entries already; this also covers the
// other layouts. Nothing is renamed: the directory may be the user's own (local override
// mounts). While the VM runs, the daemon renames repositories that appear (gitguard).
func requireNoRepositories(shares []vmfs.Share) error {
	for _, share := range shares {
		if share.ReadOnly {
			continue
		}
		found, err := gitguard.Find(share.Source)
		if err != nil {
			return err
		}
		if found != "" {
			// The path may have been chosen by the VM.
			return fmt.Errorf("the writable mount source %s contains the Git repository %s; remove it or mount the source read-only",
				termsafe.Line(share.Source), termsafe.Line(filepath.Join(share.Source, found)))
		}
	}
	return nil
}
