package gitsync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// remoteRefPrefix is the namespace of the remote-tracking refs of VM branches.
const remoteRefPrefix = "refs/remotes/" + RemoteName + "/"

// RemoteRef returns the full remote-tracking ref of a VM branch, e.g. refs/remotes/vm/master.
// The full name is never ambiguous, unlike vm/master, which a tag or a local branch
// named vm/master would shadow.
func RemoteRef(branch string) string {
	return remoteRefPrefix + branch
}

// HasRemoteBranch reports whether vm/<branch> exists locally (i.e. was fetched).
func (r Repo) HasRemoteBranch(ctx context.Context, branch string) bool {
	_, err := r.ResolveCommit(ctx, RemoteRef(branch))
	return err == nil
}

// Divergence counts the commits between HEAD and the fetched vm/<branch>: incoming are on
// vm/<branch> but not in HEAD (to review), outgoing are in HEAD but not in the VM (to push).
// vm/<branch> must exist, see HasRemoteBranch.
func (r Repo) Divergence(ctx context.Context, branch string) (incoming, outgoing int, err error) {
	out, err := r.quiet().git(ctx, "rev-list", "--left-right", "--count", "HEAD..."+RemoteRef(branch), "--")
	if err != nil {
		return 0, 0, fmt.Errorf("count commits between HEAD and %s: %w", RemoteRef(branch), err)
	}
	_, err = fmt.Sscanf(out, "%d %d", &outgoing, &incoming)
	if err != nil {
		return 0, 0, fmt.Errorf("parse commit counts %q: %w", out, err)
	}
	return incoming, outgoing, nil
}

// ResolveCommit returns the commit hash rev points to.
func (r Repo) ResolveCommit(ctx context.Context, rev string) (string, error) {
	hash, err := r.quiet().git(ctx, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", rev, err)
	}
	return hash, nil
}

// ChangedFiles returns the files changed on head since it diverged from HEAD. Renames
// are listed with both paths (deleted and added), so moving a sensitive file away is
// noticed too. Paths are returned verbatim (-z: no C quoting of special characters).
func (r Repo) ChangedFiles(ctx context.Context, head string) ([]string, error) {
	out, err := r.gitRaw(ctx, "diff", "--no-color", "--no-ext-diff", "--no-textconv", "--ignore-submodules=none", "--no-renames", "-z", "--name-only", "HEAD..."+head, "--")
	if err != nil {
		return nil, fmt.Errorf("list changed files: %w", err)
	}
	var files []string
	for _, file := range strings.Split(out, "\x00") {
		if file != "" {
			files = append(files, file)
		}
	}
	return files, nil
}

// MergeFastForward fast-forwards branch, the branch checked out when the review started,
// from base to head, both commit hashes resolved then. Pinning them guarantees that
// exactly the reviewed commits are merged into the branch the review named, even if
// refs/remotes/vm/* or HEAD moved in the meantime (e.g. a concurrent fetch, or a switch to
// another branch at the same commit). It fails if another branch is checked out, HEAD is
// no longer base or the histories diverged; nothing is merged then.
func (r Repo) MergeFastForward(ctx context.Context, branch, base, head string) error {
	checkedOut, err := r.quiet().CurrentBranch(ctx)
	if err != nil {
		return fmt.Errorf("%s is no longer checked out (%w); review again", branch, err)
	}
	if checkedOut != branch {
		return fmt.Errorf("%s was checked out instead of %s since the review started; review again", checkedOut, branch)
	}
	current, err := r.ResolveCommit(ctx, "HEAD")
	if err != nil {
		return err
	}
	if current != base {
		return fmt.Errorf("HEAD moved from %s to %s since the review started; review again", short(base), short(current))
	}

	// Diverged: the VM's commits are not based on the host's HEAD. A fast-forward is
	// impossible; the VM has to rebase onto the host state (Push puts it there as host/<b>).
	_, err = r.quiet().git(ctx, "merge-base", "--is-ancestor", base, head)
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		branch, branchErr := r.CurrentBranch(ctx)
		if branchErr != nil {
			branch = "<branch>"
		}
		return fmt.Errorf("the histories diverged: your %s has commits the VM's are not based on. 'kastl push' puts it into "+
			"the VM as host/%s; rebase there ('git rebase host/%s' in 'kastl shell', or ask Claude), then 'kastl fetch' "+
			"and merge again", branch, branch, branch)
	}
	if err != nil {
		return err
	}

	_, err = r.git(ctx, "merge", "--ff-only", "--no-edit", head)
	if err != nil {
		return fmt.Errorf("fast-forward to %s: %w", short(head), err)
	}
	return nil
}

// short abbreviates a commit hash for messages.
func short(hash string) string {
	if len(hash) > 12 {
		return hash[:12]
	}
	return hash
}

// sensitivePatterns match files that are executed or evaluated on the host
// (build tools, test runners, shells, editors, CI, git and its hook managers, package
// managers, container builds and compose files, tool version managers, kastl itself).
// Changes to them coming from the VM deserve a careful review before merging. Patterns
// are lower case; matching ignores case (see SensitiveFiles).
func sensitivePatterns() []string {
	return []string{
		".kastl/*",
		".git*", // Also directories at any depth: .githooks/pre-commit, sub/.github/…
		".lfsconfig",
		".envrc",
		".env*",
		"taskfile*", // Taskfile.yml, taskfile.yaml, Taskfile.dist.yml, …
		"makefile",
		"gnumakefile",
		"*.mk",
		"justfile",
		".justfile",
		"*.just",
		"*.sh",
		"scripts/*",
		".github/*",
		".gitea/*",
		".forgejo/*",
		".gitlab-ci.yml",
		".husky/*",
		"lefthook*.yml",
		"lefthook*.yaml",
		"lefthook*.json",
		"lefthook*.toml",
		".lefthook*",
		".pre-commit-config.yaml",
		".vscode/*",
		".zed/*",
		".idea/*",
		".tool-versions",
		"mise.toml",
		"mise.*.toml",
		".mise.toml",
		".mise.*.toml",
		".mise/*",
		".config/mise/*",
		"flake.nix",
		"shell.nix",
		"default.nix",
		"devbox.json",
		"go.mod",
		"go.work",
		"go.work.sum",
		"package.json",
		".npmrc",
		".yarnrc",
		".yarnrc.yml",
		".yarn/*",
		"cargo.toml",
		".cargo/*",
		"build.rs",
		"rust-toolchain",
		"rust-toolchain.toml",
		"pyproject.toml",
		"setup.py",
		"setup.cfg",
		"conftest.py",
		"noxfile.py",
		"tox.ini",
		"cmakelists.txt",
		"*.cmake",
		"meson.build",
		"meson.options",
		"meson_options.txt",
		"build.gradle",
		"build.gradle.kts",
		"settings.gradle",
		"settings.gradle.kts",
		"gradlew",
		"gradlew.bat",
		"gradle-wrapper.properties", // gradle/wrapper/, in subprojects too.
		"gradle-wrapper.jar",
		"pom.xml",
		"mvnw",
		"mvnw.cmd",
		".mvn/*",
		"gemfile",
		"rakefile",
		".pnpmfile.cjs",
		"deno.json",
		"deno.jsonc",
		"dockerfile",
		"dockerfile.*",
		"*.dockerfile",
		"containerfile",
		"containerfile.*",
		"compose.yml",
		"compose.yaml",
		"compose.*.yml",
		"compose.*.yaml",
		"docker-compose.yml",
		"docker-compose.yaml",
		"docker-compose.*.yml",
		"docker-compose.*.yaml",
		"third_party/*",
	}
}

// SensitiveFiles returns the files that match sensitivePatterns or lie in one of extra
// (repository-relative files or directories, e.g. a hooks directory, see Sensitivity).
// Directory patterns ("dir/*") match dir itself (e.g. replaced by a symlink) and any depth
// below it; those of dot directories (.husky, .vscode, …) also below any directory, as the
// tools look for them in subprojects too; ".git*" matches every path element; other
// patterns match the full path or its trailing path elements (so "makefile" also matches
// sub/dir/Makefile and "build.rs" matches crates/x/build.rs). Case is ignored: GNU
// make and Task accept several spellings, and on case-insensitive file systems ".Kastl/x" is
// ".kastl/x".
func SensitiveFiles(files []string, extra ...string) []string {
	var out []string
	for _, f := range files {
		if isSensitive(f, extra...) {
			out = append(out, f)
		}
	}
	return out
}

// isSensitive reports whether the file matches one of the sensitive patterns or lies in
// one of extra.
func isSensitive(file string, extra ...string) bool {
	file = strings.ToLower(file)
	for _, dir := range extra {
		dir = strings.ToLower(strings.Trim(dir, "/"))
		switch {
		case dir == "":
			continue
		case dir == ".":
			if !strings.Contains(file, "/") {
				return true // Hooks in the top level.
			}
		case file == dir || strings.HasPrefix(file, dir+"/"):
			return true
		}
	}
	for _, element := range strings.Split(file, "/") {
		if strings.HasPrefix(element, ".git") {
			return true
		}
	}
	for _, pattern := range sensitivePatterns() {
		dir, isDir := strings.CutSuffix(pattern, "/*")
		if isDir && !strings.ContainsAny(dir, "*?[") {
			if file == dir || strings.HasPrefix(file, dir+"/") {
				return true
			}
			// Dot directories are tool settings found in any subproject (husky, yarn, mise,
			// editors); .kastl, scripts and third_party belong to the top level only.
			if strings.HasPrefix(dir, ".") && dir != ".kastl" &&
				(strings.HasSuffix(file, "/"+dir) || strings.Contains(file, "/"+dir+"/")) {
				return true
			}
			continue
		}
		for _, candidate := range pathSuffixes(file) {
			matched, err := path.Match(pattern, candidate)
			if err == nil && matched {
				return true
			}
		}
	}
	return false
}

// Sensitivity holds what makes files of a particular host repository sensitive beyond
// sensitivePatterns, see SensitivityFor.
type Sensitivity struct {
	// Prefix is the project folder relative to the git top level, with a trailing slash
	// ("" at the top level): the patterns apply to the project (proj/.kastl/config.yaml in a
	// monorepo) as well as to the whole repository.
	Prefix string
	// Extra are repository-relative files and directories that are sensitive there: the
	// hooks directory (core.hooksPath) and a Containerfile outside .kastl.
	Extra []string
}

// Files returns the sensitive ones of files (paths relative to the git top level).
func (s Sensitivity) Files(files []string) []string {
	var out []string
	for _, f := range files {
		inProject, ok := strings.CutPrefix(f, s.Prefix)
		if isSensitive(f, s.Extra...) || (s.Prefix != "" && ok && isSensitive(inProject)) {
			out = append(out, f)
		}
	}
	return out
}

// SensitivityFor returns the Sensitivity of the project folder dir: its prefix in the git
// repository, the hooks directory if core.hooksPath points into the work tree (husky's "_"
// counts with its parent, which holds the hooks it runs), and extraPaths (absolute host
// paths, e.g. the Containerfile) inside the work tree. Errors leave parts out: the result
// only adds warnings to the patterns.
func SensitivityFor(ctx context.Context, dir string, extraPaths ...string) Sensitivity {
	var s Sensitivity
	top, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return s
	}
	root := strings.TrimSpace(string(top))
	prefix, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--show-prefix").Output()
	if err == nil {
		s.Prefix = strings.TrimSpace(string(prefix))
	}

	out, err := exec.CommandContext(ctx, "git", "-C", dir, "config", "--path", "--get", "core.hooksPath").Output()
	hooks := strings.TrimSpace(string(out))
	if err == nil && hooks != "" {
		if !filepath.IsAbs(hooks) {
			hooks = filepath.Join(root, hooks) // Relative to the top level, where hooks run.
		}
		for _, rel := range insideWorkTree(root, hooks) {
			if path.Base(rel) == "_" { // husky: _/h runs the hooks of the parent directory.
				rel = path.Dir(rel)
			}
			s.Extra = append(s.Extra, rel)
		}
	}
	for _, p := range extraPaths {
		s.Extra = append(s.Extra, insideWorkTree(root, p)...)
	}
	return s
}

// HooksDir returns the hooks directory of the repository in dir relative to its top level,
// see SensitivityFor; "" if core.hooksPath does not point into the work tree.
func HooksDir(ctx context.Context, dir string) string {
	s := SensitivityFor(ctx, dir)
	if len(s.Extra) == 0 {
		return ""
	}
	return s.Extra[0]
}

// insideWorkTree returns p relative to the work tree root (slash-separated) as written and,
// if different, with symlinks resolved (a tracked symlink may lead elsewhere in the tree);
// nothing if it is outside.
func insideWorkTree(root, p string) []string {
	var rels []string
	rel, err := filepath.Rel(root, filepath.Clean(p))
	if err == nil && filepath.IsLocal(rel) || rel == "." {
		rels = append(rels, filepath.ToSlash(rel))
	}
	realRoot, rootErr := filepath.EvalSymlinks(root)
	realPath, pathErr := filepath.EvalSymlinks(p)
	if rootErr == nil && pathErr == nil {
		resolved, err := filepath.Rel(realRoot, realPath)
		if err == nil && (filepath.IsLocal(resolved) || resolved == ".") && !slices.Contains(rels, filepath.ToSlash(resolved)) {
			rels = append(rels, filepath.ToSlash(resolved))
		}
	}
	return rels
}

// pathSuffixes returns file and every trailing part of it that starts after a slash,
// e.g. a/b/c → a/b/c, b/c, c.
func pathSuffixes(file string) []string {
	suffixes := []string{file}
	for i := 0; i < len(file); i++ {
		if file[i] == '/' && i+1 < len(file) {
			suffixes = append(suffixes, file[i+1:])
		}
	}
	return suffixes
}

// RemoteBranches returns the branch names fetched from the VM (without the vm/ prefix).
func (r Repo) RemoteBranches(ctx context.Context) ([]string, error) {
	branches, err := r.remoteBranchNames(ctx)
	if err != nil {
		return nil, fmt.Errorf("list VM branches: %w", err)
	}
	return branches, nil
}

// remoteBranchNames lists refs/remotes/vm/* without the prefix and without HEAD. lstrip
// keeps names unambiguous; refname:short would turn into remotes/vm/x if a tag or branch
// named vm/x exists.
func (r Repo) remoteBranchNames(ctx context.Context) ([]string, error) {
	out, err := r.quiet().git(ctx, "for-each-ref", "--format=%(refname:lstrip=3)", remoteRefPrefix)
	if err != nil {
		return nil, err
	}

	var branches []string
	for _, name := range strings.Split(out, "\n") {
		if name != "" && name != "HEAD" {
			branches = append(branches, name)
		}
	}
	return branches, nil
}

// OnlyInVM returns one-line summaries of commits on vm/<branch> that are not on the host
// branch of the same name (or on any host branch, if it does not exist on the host).
func (r Repo) OnlyInVM(ctx context.Context, branch string) ([]string, error) {
	exclude := "refs/heads/" + branch
	_, err := r.ResolveCommit(ctx, exclude)
	if err != nil {
		exclude = "--branches"
	}

	out, err := r.git(ctx, "log", "--oneline", "--no-decorate", "--no-color", "--no-show-signature", RemoteRef(branch), "--not", exclude, "--")
	if err != nil {
		return nil, fmt.Errorf("list commits only in the VM: %w", err)
	}
	if out == "" {
		return nil, nil
	}
	return strings.Split(out, "\n"), nil
}

// BackupPrefix is the ref namespace for VM branches saved before the VM repository is recreated.
const BackupPrefix = "refs/kastl-backup/"

// Backup saves vm/<branch> as refs/kastl-backup/<stamp>/<branch>, so that VM-only commits
// survive pruning of the remote-tracking ref. It returns the backup ref.
func (r Repo) Backup(ctx context.Context, branch, stamp string) (string, error) {
	ref := BackupPrefix + stamp + "/" + branch
	// The empty old value: never overwrite an existing backup (its commits would be lost).
	_, err := r.git(ctx, "update-ref", ref, RemoteRef(branch), "")
	if err != nil {
		return "", fmt.Errorf("back up %s: %w", RemoteRef(branch), err)
	}
	return ref, nil
}

// BranchCommits lists the commits of a fetched VM branch that are only in the VM.
type BranchCommits struct {
	// Branch is the VM branch name (untrusted).
	Branch string
	// Commits are one-line summaries (untrusted), newest first, as OnlyInVM returns them.
	Commits []string
}

// NewInVM returns the fetched VM branches with commits only in the VM (OnlyInVM: not on
// the host branch of the same name, or on no host branch if there is none), the branch
// first first, the others sorted by name. The VM chooses the number of branches, so at
// most maxBranches are checked (all if maxBranches <= 0); unchecked counts the rest.
func (r Repo) NewInVM(ctx context.Context, first string, maxBranches int) (found []BranchCommits, unchecked int, err error) {
	branches, err := r.RemoteBranches(ctx)
	if err != nil {
		return nil, 0, err
	}
	slices.Sort(branches)
	index := slices.Index(branches, first)
	if index > 0 {
		branches = slices.Insert(slices.Delete(branches, index, index+1), 0, first)
	}
	if maxBranches > 0 && len(branches) > maxBranches {
		unchecked = len(branches) - maxBranches
		branches = branches[:maxBranches]
	}
	for _, branch := range branches {
		commits, err := r.OnlyInVM(ctx, branch)
		if err != nil {
			return nil, 0, err
		}
		if len(commits) > 0 {
			found = append(found, BranchCommits{Branch: branch, Commits: commits})
		}
	}
	return found, unchecked, nil
}

// HasLocalBranch reports whether the host repository has the branch refs/heads/<branch>.
func (r Repo) HasLocalBranch(ctx context.Context, branch string) bool {
	_, err := r.quiet().git(ctx, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}")
	return err == nil
}

// GuestBranch returns the branch checked out in the VM repository (a name from the VM,
// untrusted), or "" if its HEAD is detached or not reported. It asks the VM (git
// ls-remote), so it is current, unlike vm/HEAD, which only a fetch updates (and only with
// newer git).
func (r Repo) GuestBranch(ctx context.Context) (string, error) {
	out, err := r.quiet().git(ctx, "ls-remote", "--symref", RemoteName, "HEAD")
	if err != nil {
		return "", fmt.Errorf("read the branch checked out in the VM: %w", err)
	}
	return parseSymrefHead(out), nil
}

// parseSymrefHead returns the branch of the "ref: refs/heads/<branch>\tHEAD" line of git
// ls-remote --symref, "" without one.
func parseSymrefHead(out string) string {
	for _, line := range strings.Split(out, "\n") {
		target, name, ok := strings.Cut(strings.TrimPrefix(line, "ref: "), "\t")
		if !ok || name != "HEAD" || !strings.HasPrefix(line, "ref: ") {
			continue
		}
		branch, ok := strings.CutPrefix(target, "refs/heads/")
		if ok && branch != "" {
			return branch
		}
	}
	return ""
}

// FastForwards reports whether the current branch can be fast-forwarded to vm/<branch>:
// HEAD is contained in it. Otherwise the histories diverged and the VM has to rebase onto
// host/<current> first (see MergeFastForward).
func (r Repo) FastForwards(ctx context.Context, branch string) bool {
	head, err := r.ResolveCommit(ctx, "HEAD")
	if err != nil {
		return false
	}
	return r.isAncestor(ctx, head, RemoteRef(branch))
}

// BranchesFingerprint returns a hash of the host branch heads and the fetched VM branch
// heads. Whatever NewInVM, HasLocalBranch and FastForwards report for the current branch
// can only change when it changes (or the current branch does), so callers can cache.
func (r Repo) BranchesFingerprint(ctx context.Context) (string, error) {
	out, err := r.quiet().gitRaw(ctx, "for-each-ref", "--format=%(objectname) %(refname)", "refs/heads/", remoteRefPrefix)
	if err != nil {
		return "", fmt.Errorf("list branch heads: %w", err)
	}
	sum := sha256.Sum256([]byte(out))
	return hex.EncodeToString(sum[:]), nil
}
