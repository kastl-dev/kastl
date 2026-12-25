package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/kastl-dev/kastl/internal/seed"
)

// protectedDirs are workspace directories that must never be shared into the VM:
// .git would let the VM write hooks and config executed on the host,
// .kastl would let the VM change this config without review.
func protectedDirs() []string {
	return []string{".git", Dir}
}

// reservedTargets returns guest paths that must not be shadowed by mounts, neither
// themselves nor anything below them: the system, the API filesystems, root's home and
// state the guest manages itself (/var/tmp is cleaned daily by the agent, seed.RuntimeMountDir
// holds the mounts of kastl mount).
func reservedTargets() []string {
	return []string{
		"/bin", "/boot", "/dev", "/etc", "/lib", "/lib32", "/lib64", "/libx32", "/proc", "/root",
		"/run", "/sbin", "/sys", "/tmp", "/usr", "/var/lib", "/var/log", "/var/run", "/var/tmp",
		seed.RuntimeMountDir, // kastl mount
	}
}

// reservedExactTargets returns guest directories that must not be mount points themselves
// although their subdirectories may be (e.g. /var/cache/x, /home/<user>/cache).
func reservedExactTargets() []string {
	return []string{"/", "/home", "/var", filepath.Dir(seed.RuntimeMountDir)} // /mnt would hide kastl mount
}

// guestRepoParent is the directory below the guest user's home that holds the repository
// copy (see gitsync.GuestRelPath).
const guestRepoParent = "src"

// Mount shares a directory of the workspace into the VM.
type Mount struct {
	// Source is a directory relative to the workspace root. It must stay inside the
	// workspace and must not be, contain or be inside .git or .kastl.
	Source string `yaml:"source"`
	// Target is the mount point in the guest: an absolute path, or a path relative to
	// the repository copy in the guest (~/src/<repo>).
	Target string `yaml:"target"`
	// ReadOnly defaults to true.
	ReadOnly *bool `yaml:"readonly"`
	// Host is set for mounts of the local override (see Override.Mounts): Source is then an
	// absolute host directory, which may lie outside the workspace. The repository config
	// cannot set it.
	Host bool `yaml:"-"`
}

// InRepo reports whether Target is relative to the guest repository.
func (m Mount) InRepo() bool {
	return !filepath.IsAbs(m.Target)
}

// IsReadOnly reports whether the mount is read-only (the default).
func (m Mount) IsReadOnly() bool {
	return m.ReadOnly == nil || *m.ReadOnly
}

// String describes the mount, e.g. "bin -> bin (rw)". Repository sources are untrusted.
func (m Mount) String() string {
	mode := "rw"
	if m.IsReadOnly() {
		mode = "ro"
	}
	return m.Source + " -> " + m.Target + " (" + mode + ")"
}

// MountStrings describes the mounts (see Mount.String), never nil.
func MountStrings(mounts []Mount) []string {
	out := make([]string, 0, len(mounts))
	for _, m := range mounts {
		out = append(out, m.String())
	}
	return out
}

// MountField names mounts[i] for messages: repository and local override mounts are
// numbered separately, as in their files, e.g. "mounts[1]" or "override mounts[0]".
func MountField(mounts []Mount, i int) string {
	index := 0
	for _, m := range mounts[:i] {
		if m.Host == mounts[i].Host {
			index++
		}
	}
	if mounts[i].Host {
		return fmt.Sprintf("override mounts[%d]", index)
	}
	return fmt.Sprintf("mounts[%d]", index)
}

// validateMounts checks all mounts lexically. Symlinks are checked by MountSource.
func validateMounts(mounts []Mount) error {
	targets := make(map[string]string, len(mounts))
	for i := range mounts {
		m := &mounts[i]
		field := MountField(mounts, i)

		validate := validateSource
		if m.Host {
			validate = validateHostSource
		}
		err := validate(m.Source)
		if err != nil {
			return fmt.Errorf("%s.source: %w", field, err)
		}
		m.Source = filepath.Clean(m.Source)

		err = validateTarget(m.Target)
		if err != nil {
			return fmt.Errorf("%s.target: %w", field, err)
		}
		m.Target = filepath.Clean(m.Target)

		previous, ok := targets[m.Target]
		if ok {
			return fmt.Errorf("%s.target: duplicate target %q (also used by %s)", field, m.Target, previous)
		}
		targets[m.Target] = field

		// Lexically for sources of the same kind; MountSource checks the resolved paths of all.
		for j, other := range mounts[:i] {
			if other.Host != m.Host {
				continue
			}
			if conflictingSources(within(m.Source, other.Source), within(other.Source, m.Source), m.IsReadOnly(), other.IsReadOnly()) {
				return fmt.Errorf("%s.source: %w", field, overlapError(m.Source, other.Source, MountField(mounts, j)))
			}
		}
	}
	return nil
}

// conflictingSources reports whether two mount sources must not be shared together: the
// same directory with one of them writable, or one inside the other with the outer one
// writable. aInB and bInA tell whether a is or lies in b and vice versa (both if they are
// the same). A writable outer share lets the guest replace the root of the inner share
// (and change a read-only inner share's files); a writable share inside a read-only one is
// harmless, the guest sees its changes in the outer share anyway.
func conflictingSources(aInB, bInA, aReadOnly, bReadOnly bool) bool {
	return aInB && !bReadOnly || bInA && !aReadOnly
}

// overlapError describes conflicting mount sources (see conflictingSources).
func overlapError(source, otherSource, otherField string) error {
	return fmt.Errorf("%q overlaps the source %q of %s: sources must not be the same if one of them "+
		"is writable, and no source may lie in a writable one", source, otherSource, otherField)
}

// validateSource checks that source is a subdirectory of the workspace outside protected
// directories and outside any .git directory.
func validateSource(source string) error {
	if source == "" || filepath.IsAbs(source) || !filepath.IsLocal(source) {
		return fmt.Errorf("%q must be a relative path inside the workspace", source)
	}

	clean := filepath.Clean(source)
	if clean == "." {
		return errors.New("the workspace root cannot be mounted (it contains .git)")
	}

	first, _, _ := strings.Cut(clean, string(filepath.Separator))
	for _, protected := range protectedDirs() {
		if strings.EqualFold(first, protected) {
			return fmt.Errorf("%q is inside the protected directory %s", source, protected)
		}
	}
	// The .git of a nested repository (submodule, vendored clone) holds its config and
	// hooks just as well; also read-only the VM must not see it.
	if inGitDir(clean) {
		return fmt.Errorf("%q is inside the .git directory of a nested repository", source)
	}
	return nil
}

// validateHostSource checks the source of a mount of the local override: an absolute host
// directory other than /. Its relation to the workspace is checked by MountSource.
func validateHostSource(source string) error {
	if !filepath.IsAbs(source) {
		return fmt.Errorf("%q must be an absolute path (or start with ~/)", source)
	}
	if filepath.Clean(source) == "/" {
		return errors.New("the host root directory cannot be mounted")
	}
	return nil
}

// validateTarget checks a guest mount point.
func validateTarget(target string) error {
	if !filepath.IsAbs(target) {
		return validateRepoTarget(target)
	}

	if slices.Contains(strings.Split(target, "/"), "..") {
		return fmt.Errorf("%q must not contain '..'", target)
	}
	clean := filepath.Clean(target)
	if slices.Contains(reservedExactTargets(), clean) {
		return fmt.Errorf("%q cannot be used as mount target", target)
	}
	for _, reserved := range reservedTargets() {
		if clean == reserved || strings.HasPrefix(clean, reserved+"/") {
			return fmt.Errorf("%q is below the reserved guest path %s", target, reserved)
		}
	}
	return validateHomeTarget(target, clean)
}

// validateHomeTarget applies the repository rules to absolute targets that may lie in the
// guest repository /home/<user>/src/<repo>. The user and repository names are not known
// here, so every such path counts: the home, ~/src and ~/src/<dir> themselves would hide
// the repository, and below ~/src/<dir> the rules of relative targets apply.
func validateHomeTarget(target, clean string) error {
	parts := strings.Split(strings.TrimPrefix(clean, "/"), "/")
	if parts[0] != "home" || len(parts) < 2 {
		return nil
	}
	if len(parts) == 2 || parts[2] == guestRepoParent && len(parts) <= 4 {
		return fmt.Errorf("%q cannot be used as mount target: it may hide the guest repository "+
			"~/%s/<repo>; use a target relative to the repository instead", target, guestRepoParent)
	}
	if parts[2] != guestRepoParent {
		return nil
	}
	err := checkRepoPath(strings.Join(parts[4:], "/"))
	if err != nil {
		return fmt.Errorf("%q may be in the guest repository: %w", target, err)
	}
	return nil
}

// validateRepoTarget checks a mount point relative to the guest repository. It must stay
// inside the repository and must not shadow the repository itself, its .git or .kastl directory.
func validateRepoTarget(target string) error {
	if target == "" || !filepath.IsLocal(target) {
		return fmt.Errorf("%q must be an absolute path or a relative path inside the repository", target)
	}

	clean := filepath.Clean(target)
	if clean == "." {
		return fmt.Errorf("%q cannot be used as mount target (it is the repository itself)", target)
	}
	err := checkRepoPath(clean)
	if err != nil {
		return fmt.Errorf("%q: %w", target, err)
	}
	return nil
}

// checkRepoPath rejects a clean path relative to the guest repository that lies in one of
// the protected directories: a mount over the guest's .git would replace the repository
// that is fetched to the host, one over .kastl the config the VM works with.
func checkRepoPath(clean string) error {
	first, _, _ := strings.Cut(clean, string(filepath.Separator))
	for _, protected := range protectedDirs() {
		if first == protected {
			return fmt.Errorf("inside the guest repository's %s directory", protected)
		}
	}
	return nil
}

// MountSource returns the absolute host directory of the mount, creating it if missing.
// It fails if the directory resolves (including symlinks) outside the workspace, into a
// protected directory, or contains a .git entry (e.g. a submodule). Errors may contain
// untrusted paths and symlink targets and are safe to print. kastlDirs are kastl's own host
// directories (VM state, overrides, runtime, cache), which no mount source may be, contain
// or lie in (a project folder may contain them). The resolved sources of m and the other mounts of c
// (repository and override) must not conflict (see conflictingSources); the pair is
// checked again by the call for the other mount, once both exist.
func (c *Config) MountSource(workspaceDir string, m Mount, kastlDirs []string) (string, error) {
	path, err := mountSource(workspaceDir, m, kastlDirs)
	if err != nil {
		return "", untrusted(err)
	}
	err = c.checkOverlap(workspaceDir, m, path)
	if err != nil {
		return "", untrusted(err)
	}
	return path, nil
}

// checkOverlap checks the resolved source path of m against the sources of the other
// mounts of c (told apart by their unique target). Sources not created yet are compared
// as they will be (see resolveExisting).
func (c *Config) checkOverlap(workspaceDir string, m Mount, path string) error {
	for i, other := range c.Mounts {
		if filepath.Clean(other.Target) == filepath.Clean(m.Target) || m.IsReadOnly() && other.IsReadOnly() {
			continue
		}
		otherPath := other.Source
		if !other.Host {
			otherPath = filepath.Join(workspaceDir, other.Source)
		}
		otherPath = resolveExisting(otherPath)
		inOther, err := isOrLiesIn(path, otherPath)
		if err != nil {
			return err
		}
		containsOther, err := isOrLiesIn(otherPath, path)
		if err != nil {
			return err
		}
		if conflictingSources(inOther, containsOther, m.IsReadOnly(), other.IsReadOnly()) {
			return overlapError(m.Source, other.Source, MountField(c.Mounts, i))
		}
	}
	return nil
}

// mountSource implements MountSource.
func mountSource(workspaceDir string, m Mount, kastlDirs []string) (string, error) {
	if m.Host {
		return hostMountSource(workspaceDir, m, kastlDirs)
	}
	err := validateSource(m.Source)
	if err != nil {
		return "", err
	}
	realRoot, err := filepath.EvalSymlinks(workspaceDir)
	if err != nil {
		return "", fmt.Errorf("resolve workspace %q: %w", workspaceDir, err)
	}

	// Check the existing part of the path before creating anything, so a symlinked
	// parent cannot make MkdirAll create directories outside the workspace.
	path := filepath.Join(workspaceDir, m.Source)
	existing := path
	for {
		_, err = os.Lstat(existing)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("stat %q: %w", existing, err)
		}
		existing = filepath.Dir(existing)
	}
	err = checkInsideUnprotected(realRoot, existing, true)
	if err != nil {
		return "", err
	}

	err = os.MkdirAll(path, 0o755)
	if err != nil {
		return "", fmt.Errorf("create mount source %q: %w", path, err)
	}

	err = checkInsideUnprotected(realRoot, path, false)
	if err != nil {
		return "", err
	}

	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("resolve %q: %w", path, err)
	}
	err = checkNotKastlDir(m.Source, realPath, kastlDirs)
	if err != nil {
		return "", err
	}
	_, err = os.Lstat(filepath.Join(realPath, ".git"))
	if err == nil {
		return "", fmt.Errorf("mount source %q contains .git and cannot be mounted", m.Source)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("stat %q: %w", filepath.Join(realPath, ".git"), err)
	}

	// In a writable mount the guest could also rewrite a nested repository (e.g. a
	// submodule's gitdir pointer or config with core.fsmonitor), which host git commands
	// recurse into. Read-only mounts only need the top-level check above.
	if !m.IsReadOnly() {
		nested, err := findGitEntry(realPath)
		if err != nil {
			return "", err
		}
		if nested != "" {
			rel, _ := filepath.Rel(realPath, nested) // Both paths are absolute and nested is below realPath.
			return "", fmt.Errorf("writable mount source %q contains the git repository %q (e.g. a submodule) and cannot be mounted",
				m.Source, filepath.Join(m.Source, rel))
		}
	}
	return realPath, nil
}

// hostMountSource returns the resolved host directory of a mount of the local override. The
// directory must exist (it is not created outside the workspace) and may lie anywhere on the
// host, except that it must not be or contain the workspace, or lie in its .git or .kastl: the
// VM would see (or, if writable, change) the host repository and config. The same holds for
// kastl's own directories (kastlDirs): they hold the keys and disks of all VMs and the overrides
// with their environment; a VM that could write its override would grant itself any mount.
// The source must not be or lie in a .git directory of any repository, also read-only.
// A writable mount must not contain a git repository either: the VM could plant hooks or
// config that git runs on the host.
func hostMountSource(workspaceDir string, m Mount, kastlDirs []string) (string, error) {
	realRoot, err := filepath.EvalSymlinks(workspaceDir)
	if err != nil {
		return "", fmt.Errorf("resolve workspace %q: %w", workspaceDir, err)
	}
	realPath, err := filepath.EvalSymlinks(m.Source)
	if err != nil {
		return "", fmt.Errorf("resolve mount source %q: %w", m.Source, err)
	}
	info, err := os.Stat(realPath)
	if err != nil {
		return "", fmt.Errorf("stat mount source %q: %w", realPath, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("mount source %q is not a directory", m.Source)
	}

	// By name and by identity: on a case-insensitive filesystem /mnt/x/PROJ/.GIT is the
	// .git of the project /mnt/x/proj.
	contains, err := protectedAncestor(realRoot, realPath)
	if err != nil {
		return "", err
	}
	if within(realRoot, realPath) || contains != "" {
		return "", fmt.Errorf("mount source %q is or contains the project folder %q", m.Source, realRoot)
	}
	if within(realPath, realRoot) {
		err = checkInsideUnprotected(realRoot, realPath, false)
		if err != nil {
			return "", err
		}
	}
	protected, err := protectedAncestor(realPath, protectedPaths(realRoot)...)
	if err != nil {
		return "", err
	}
	if protected != "" {
		return "", fmt.Errorf("mount source %q is or lies in the protected directory %q", m.Source, protected)
	}
	if inGitDir(realPath) {
		return "", fmt.Errorf("mount source %q resolves to %q inside a .git directory", m.Source, realPath)
	}
	err = checkNotKastlDir(m.Source, realPath, kastlDirs)
	if err != nil {
		return "", err
	}

	if !m.IsReadOnly() {
		nested := filepath.Join(realPath, ".git")
		_, err = os.Lstat(nested)
		if errors.Is(err, os.ErrNotExist) {
			nested, err = findGitEntry(realPath)
		}
		if err != nil {
			return "", fmt.Errorf("check writable mount source %q for git repositories: %w", m.Source, err)
		}
		if nested != "" {
			return "", fmt.Errorf("writable mount source %q contains the git repository %q; mount it read-only",
				m.Source, nested)
		}
	}
	return realPath, nil
}

// resolveExisting resolves the symlinks of the longest existing prefix of the absolute path
// and appends the rest, so a directory not created yet compares like the one it will be.
func resolveExisting(path string) string {
	path = filepath.Clean(path)
	rest := ""
	for {
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			return filepath.Join(resolved, rest)
		}
		parent := filepath.Dir(path)
		if parent == path {
			return filepath.Join(path, rest)
		}
		rest = filepath.Join(filepath.Base(path), rest)
		path = parent
	}
}

// within reports whether the clean absolute path is dir or below it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}

// findGitEntry returns the first .git file or directory below root, or "" if there is none.
// Symlinks are not followed. Unreadable directories are skipped: virtiofsd runs as the
// same host user and cannot expose them to the guest either.
func findGitEntry(root string) (string, error) {
	var found string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrPermission) {
				return fs.SkipDir
			}
			return err
		}
		if isGitName(entry.Name()) && path != root {
			found = path
			return fs.SkipAll
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("scan %q for nested repositories: %w", root, err)
	}
	return found, nil
}

// checkInsideUnprotected resolves path and ensures it lies within realRoot and not in a
// protected directory. The root itself is only accepted if allowRoot is set.
func checkInsideUnprotected(realRoot, path string, allowRoot bool) error {
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return fmt.Errorf("resolve %q: %w", path, err)
	}

	rel, err := filepath.Rel(realRoot, realPath)
	if err != nil || rel != "." && !filepath.IsLocal(rel) {
		return fmt.Errorf("%q resolves to %q outside the workspace", path, realPath)
	}
	if rel == "." {
		if allowRoot {
			return nil
		}
		return fmt.Errorf("%q resolves to the workspace root", path)
	}

	first, _, _ := strings.Cut(rel, string(filepath.Separator))
	for _, protected := range protectedDirs() {
		if strings.EqualFold(first, protected) {
			return fmt.Errorf("%q resolves into the protected directory %s", path, protected)
		}
	}
	if inGitDir(rel) {
		return fmt.Errorf("%q resolves to %q inside the .git directory of a nested repository", path, realPath)
	}
	protected, err := protectedAncestor(realPath, protectedPaths(realRoot)...)
	if err != nil {
		return err
	}
	if protected != "" {
		return fmt.Errorf("%q resolves to %q, which is or lies in the protected directory %q", path, realPath, protected)
	}
	return nil
}

// protectedPaths returns the protected directories of the workspace realRoot.
func protectedPaths(realRoot string) []string {
	paths := make([]string, 0, len(protectedDirs()))
	for _, dir := range protectedDirs() {
		paths = append(paths, filepath.Join(realRoot, dir))
	}
	return paths
}

// protectedAncestor returns the first of dirs that path or one of its parents is, compared
// by identity (os.SameFile), or "" if there is none. Names alone do not tell: on a
// case-insensitive filesystem (exFAT, NTFS, SMB, casefold directories) .GIT and .git are
// the same directory, and a bind mount shows a directory under another path. Missing dirs
// are skipped, and so are parents of path that cannot be examined.
func protectedAncestor(path string, dirs ...string) (string, error) {
	type identity struct {
		path string
		info os.FileInfo
	}
	var identities []identity
	for _, dir := range dirs {
		info, err := os.Stat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("stat %q: %w", dir, err)
		}
		identities = append(identities, identity{path: dir, info: info})
	}
	if len(identities) == 0 {
		return "", nil
	}

	for current := filepath.Clean(path); ; current = filepath.Dir(current) {
		info, err := os.Stat(current)
		if err == nil {
			for _, id := range identities {
				if os.SameFile(info, id.info) {
					return id.path, nil
				}
			}
		}
		if current == filepath.Dir(current) {
			return "", nil
		}
	}
}

// sameOrNested reports whether the resolved absolute paths a and b are the same directory or
// one lies in the other, by name or by identity (see protectedAncestor).
func sameOrNested(a, b string) (bool, error) {
	aInB, err := isOrLiesIn(a, b)
	if err != nil || aInB {
		return aInB, err
	}
	return isOrLiesIn(b, a)
}

// isOrLiesIn reports whether the resolved absolute path is dir or lies in it, by name or by
// identity (see protectedAncestor).
func isOrLiesIn(path, dir string) (bool, error) {
	if within(path, dir) {
		return true, nil
	}
	match, err := protectedAncestor(path, dir)
	if err != nil {
		return false, err
	}
	return match != "", nil
}

// checkNotKastlDir fails if the resolved mount source realPath (source as configured) is,
// contains or lies in one of kastl's own directories (kastlDirs): they hold the keys and disks of
// all VMs and the overrides; a VM that could write its override would grant itself any mount.
func checkNotKastlDir(source, realPath string, kastlDirs []string) error {
	realDir, err := kastlDirOverlap(realPath, kastlDirs)
	if err != nil {
		return err
	}
	if realDir != "" {
		return fmt.Errorf("mount source %q is, contains or lies in kastl's own directory %q", source, realDir)
	}
	return nil
}

// kastlDirOverlap returns the resolved one of kastlDirs that the resolved path realPath is,
// contains or lies in (by name or by identity, see sameOrNested), or "" if there is none.
func kastlDirOverlap(realPath string, kastlDirs []string) (string, error) {
	for _, dir := range kastlDirs {
		realDir := resolveExisting(dir)
		overlaps, err := sameOrNested(realPath, realDir)
		if err != nil {
			return "", err
		}
		if overlaps {
			return realDir, nil
		}
	}
	return "", nil
}

// OutsideKastlDirs resolves the symlinks of the host path and returns the result. It fails if
// the path is, contains or lies in one of kastl's own directories (kastlDirs: keys and disks
// of all VMs, overrides with their environment, Claude and Codex logins), like a mount source of the
// local override: 'kastl cp' must not hand them to a VM either.
func OutsideKastlDirs(path string, kastlDirs []string) (string, error) {
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("resolve %q: %w", path, err)
	}
	realPath, err = filepath.Abs(realPath)
	if err != nil {
		return "", fmt.Errorf("resolve %q: %w", path, err)
	}
	realDir, err := kastlDirOverlap(realPath, kastlDirs)
	if err != nil {
		return "", err
	}
	if realDir != "" {
		return "", fmt.Errorf("%q is, contains or lies in kastl's own directory %q", path, realDir)
	}
	return realPath, nil
}

// RuntimeMountSource resolves the host directory of a share added while the VM runs
// ('kastl mount') and returns it. Such a share is read-only and follows the rules of a mount
// of the local override (hostMountSource): it must exist and must not be the project folder,
// above it or in its .git or .kastl, nor in any .git, nor be, contain or lie in kastl's own
// directories. Like a read-only mount of the config, it must neither be nor lie in a
// writable mount of the VM (writableSources, resolved): the VM could change what it reads.
func RuntimeMountSource(workspaceDir, source string, kastlDirs, writableSources []string) (string, error) {
	if !filepath.IsAbs(source) {
		return "", fmt.Errorf("mount source %q is not an absolute path", source)
	}
	readOnly := true
	realPath, err := hostMountSource(workspaceDir, Mount{Source: source, Target: "/", ReadOnly: &readOnly, Host: true}, kastlDirs)
	if err != nil {
		return "", err
	}
	for _, writable := range writableSources {
		inside, err := isOrLiesIn(realPath, writable)
		if err != nil {
			return "", err
		}
		if inside {
			return "", fmt.Errorf("mount source %q is or lies in the writable mount %q of the VM", source, writable)
		}
	}
	return realPath, nil
}
