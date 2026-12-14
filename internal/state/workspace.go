package state

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// CheckWorkspace returns an error if the VM is bound to a different workspace directory.
//
// The VM name comes from the repository config, which is synced back from the VM.
// Without this binding a commit made in the VM could rename the VM to another project's
// name and thereby gain access to that project's data disk and host mounts.
func (p Paths) CheckWorkspace(workspaceDir string) error {
	data, err := os.ReadFile(p.WorkspaceFile())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", p.WorkspaceFile(), err)
	}

	bound := strings.TrimSuffix(string(data), "\n") // Only the newline BindWorkspace writes.
	if CanonicalWorkspace(bound) != CanonicalWorkspace(workspaceDir) {
		return fmt.Errorf("VM %q belongs to workspace %q, not %q (rename 'name' in the config or run 'kastl destroy' there)",
			filepath.Base(p.Data), bound, workspaceDir)
	}
	return nil
}

// BindWorkspace records workspaceDir as owner of the VM, failing if it is bound to another one.
// The canonical path is stored (see CanonicalWorkspace).
func (p Paths) BindWorkspace(workspaceDir string) error {
	err := p.CheckWorkspace(workspaceDir)
	if err != nil {
		return err
	}
	canonical := CanonicalWorkspace(workspaceDir)
	err = WriteFileAtomic(p.WorkspaceFile(), []byte(canonical+"\n"), 0o600)
	if err != nil {
		return err
	}
	// Only a hint for WorkspaceUnmounted: without it, a VM on an unmounted drive may look
	// orphaned, which must not stop binding (and starting) the VM.
	_ = p.recordWorkspaceMount(canonical)
	return nil
}

// CanonicalWorkspace returns the absolute path of workspaceDir with all symlinks resolved,
// so a project reached through a symlink (cd ~/link-to-proj) is the same workspace and gets
// the same VM. If the path cannot be resolved (e.g. the workspace is gone), the cleaned
// path is returned.
func CanonicalWorkspace(workspaceDir string) string {
	clean := filepath.Clean(workspaceDir)
	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return clean
	}
	return resolved
}

// Workspace returns the workspace directory the VM is bound to, or "" if none is recorded.
func (p Paths) Workspace() (string, error) {
	data, err := os.ReadFile(p.WorkspaceFile())
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read %s: %w", p.WorkspaceFile(), err)
	}
	// Only the newline BindWorkspace writes: a project folder may end in whitespace.
	return strings.TrimSuffix(string(data), "\n"), nil
}
