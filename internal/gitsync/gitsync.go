// Package gitsync keeps the repository copy inside the VM in sync with the host repository.
//
// The host pushes commits into a non-bare repository in the guest (receive.denyCurrentBranch=updateInstead)
// and fetches guest commits through the "vm" remote. No guest hooks or config are ever executed on the host.
package gitsync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/termsafe"
)

// RemoteName is the name of the git remote pointing to the VM repository.
const RemoteName = "vm"

// errGitMissing is the exit code of the guest setup script when git is not installed.
const errGitMissing = 3

// unsafeNameRe matches characters not allowed in guest repository directory names.
var unsafeNameRe = regexp.MustCompile(`[^a-zA-Z0-9._-]`)

// Guest runs shell scripts inside the VM.
type Guest interface {
	// Run executes script with the guest user's shell in the user's home directory and returns stdout.
	Run(ctx context.Context, script string) (string, error)
}

// RepoName returns a safe directory name for the guest repository copy.
func RepoName(workspaceDir string) string {
	name := unsafeNameRe.ReplaceAllString(lastElem(workspaceDir), "_")
	if name == "" || name == "." || name == ".." {
		return "repo"
	}
	return name
}

// lastElem returns the last path element.
func lastElem(path string) string {
	path = strings.TrimRight(path, "/")
	return path[strings.LastIndex(path, "/")+1:]
}

// GuestRelPath returns the repository path relative to the guest user's home.
func GuestRelPath(repoName string) string {
	return "src/" + repoName
}

// GuestRepo describes the repository copy inside the VM.
type GuestRepo struct {
	// Path is the absolute path in the guest.
	Path string
	// Created is true if the repository was created by this call.
	Created bool
	// LFS is true if git-lfs is installed in the guest.
	LFS bool
}

// PrepareGuestRepo creates the guest repository if needed and configures it:
// pushes update the working tree, and git-lfs (if installed) checks out LFS files.
// LFS objects reach the VM through git-lfs-transfer, which kastl installs into the image.
func PrepareGuestRepo(ctx context.Context, guest Guest, repoName, branch string) (GuestRepo, error) {
	out, err := guest.Run(ctx, prepareGuestRepoScript(repoName, branch))
	if err != nil {
		return GuestRepo{}, fmt.Errorf("prepare guest repository: %w", err)
	}

	fields := strings.SplitN(strings.TrimSpace(lastLine(out)), " ", 3)
	if len(fields) != 3 || !strings.HasPrefix(fields[2], "/") {
		return GuestRepo{}, fmt.Errorf("prepare guest repository: unexpected output %q", out)
	}
	return GuestRepo{Path: fields[2], Created: fields[0] == "1", LFS: fields[1] == "1"}, nil
}

// prepareGuestRepoScript returns the guest setup script of PrepareGuestRepo. Mount points
// inside the repository (shares with a target relative to the repository) and their content
// are never cleaned.
func prepareGuestRepoScript(repoName, branch string) string {
	rel := config.ShellQuote(GuestRelPath(repoName))
	return fmt.Sprintf(`set -e
command -v git >/dev/null 2>&1 || { echo "git is not installed in the VM" >&2; exit %d; }
created=0
if [ ! -d %[2]s/.git ]; then
	mkdir -p %[2]s
	git init -q -b %[3]s %[2]s
	created=1
fi
git -C %[2]s config receive.denyCurrentBranch updateInstead
# An origin whose remote helper explains that nothing is pushed from the VM. A remote set up
# in the VM is kept.
if ! git -C %[2]s remote get-url origin >/dev/null 2>&1; then
	git -C %[2]s remote add origin %[4]s
	# Without an upstream, a plain 'git push' should reach the helper too.
	git -C %[2]s config push.default current
fi
# Without any commit, files in the working tree are leftovers of an interrupted first copy
# (a failed checkout); they would block the next push. Repositories with commits are never cleaned,
# even if HEAD points to a branch that does not exist (yet).
if [ -z "$(git -C %[2]s for-each-ref --count=1 --format=x)" ]; then
	# Mount points (shares with a target inside the repository) and their content belong to
	# the host: -xdev stays on the repository's filesystem whatever the mount points are
	# called (exclude patterns would need the escaped names of the mount table and glob
	# quoting). Busy mount points and their non-empty parents cannot be removed and stay.
	(
		cd %[2]s
		find . -xdev -mindepth 1 -path ./.git -prune -o ! -type d -exec rm -f -- {} +
		find . -xdev -mindepth 1 -depth ! -path ./.git ! -path './.git/*' -type d -exec rmdir -- {} + 2>/dev/null || true
	)
fi
lfs=0
if command -v git-lfs >/dev/null 2>&1; then
	git -C %[2]s lfs install --local --skip-repo >/dev/null
	lfs=1
fi
cd %[2]s
echo "$created $lfs $(pwd)"
`, errGitMissing, rel, config.ShellQuote(branch),
		config.ShellQuote(GuestOriginURL))
}

// noPushTransport is the transport of GuestOriginURL; git runs git-remote-<transport>
// (seed.NoPushHelperPath) for it.
const noPushTransport = "kastl-vm"

// GuestOriginURL is the URL of the origin remote kastl adds to the guest repository. Its
// remote helper only explains that nothing is pushed from the VM; the URL says the same in
// 'git remote -v'.
const GuestOriginURL = noPushTransport + "::no-push-from-the-vm-use-kastl-merge-on-the-host"

// lastLine returns the last non-empty line of s.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}

// Repo is the host repository.
type Repo struct {
	// Dir is the working tree of the host repository.
	Dir string
	// RemoteURL is the URL of the guest repository, e.g. kastl-<name>:src/<repo>.
	RemoteURL string
	// Env is appended to the git environment (e.g. GIT_SSH_COMMAND).
	Env []string
	// Output receives git progress output. May be nil.
	Output io.Writer
}

// git runs a git command in the host repository and returns its stdout without
// surrounding whitespace.
func (r Repo) git(ctx context.Context, args ...string) (string, error) {
	out, err := r.gitRaw(ctx, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// gitInput runs a git command like git with input as its stdin.
func (r Repo) gitInput(ctx context.Context, input string, args ...string) (string, error) {
	out, err := r.runGit(ctx, strings.NewReader(input), args)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// gitRaw runs a git command in the host repository and returns its stdout unchanged
// (for -z output, where whitespace belongs to path names). stderr is streamed to
// r.Output and quoted in errors; it carries text from the VM ("remote:" lines of git
// and git-lfs, ssh messages), so both are neutralized with termsafe.
func (r Repo) gitRaw(ctx context.Context, args ...string) (string, error) {
	return r.runGit(ctx, nil, args)
}

// runGit implements gitRaw with stdin (nil: none).
func (r Repo) runGit(ctx context.Context, stdin io.Reader, args []string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", r.Dir}, args...)...)
	cmd.Env = append(os.Environ(), r.Env...)
	cmd.Stdin = stdin
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	var output *termsafe.Writer
	if r.Output != nil {
		output = termsafe.NewWriter(r.Output)
		cmd.Stderr = io.MultiWriter(&stderr, output)
	}

	err := cmd.Run()
	if output != nil {
		// Flushes a last line without newline. A failing terminal write must not turn a
		// successful git command into an error; the outcome is reported by err.
		_ = output.Close()
	}
	if err != nil {
		return "", &GitError{
			Args: args, Err: err, Stdout: stdout.String(),
			Stderr: safeLines(strings.TrimSpace(stderr.String())), Streamed: output != nil,
		}
	}
	return stdout.String(), nil
}

// GitError is a failed git command of the host repository.
type GitError struct {
	Args []string
	Err  error
	// Stdout is git's output up to the failure, unchanged (e.g. the ref status lines of
	// 'git push --porcelain'). It may quote the VM: neutralize it before printing.
	Stdout string
	// Stderr is git's error output, neutralized with termsafe (it quotes the VM).
	Stderr string
	// Streamed reports that Stderr was shown already (Repo.Output), so the error does not
	// repeat it: git's multi-line hints would end up in one long line.
	Streamed bool
}

// Error implements error.
func (e *GitError) Error() string {
	if e.Streamed || e.Stderr == "" {
		return fmt.Sprintf("git %s: %v", strings.Join(e.Args, " "), e.Err)
	}
	return fmt.Sprintf("git %s: %v: %s", strings.Join(e.Args, " "), e.Err, e.Stderr)
}

// Unwrap returns the error of the git process.
func (e *GitError) Unwrap() error {
	return e.Err
}

// safeLines neutralizes untrusted multi-line text with termsafe, keeping the line breaks.
func safeLines(s string) string {
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = termsafe.String(strings.TrimSuffix(line, "\r"))
	}
	return strings.Join(lines, "\n")
}

// quiet returns a copy of r that does not stream git's stderr. Used for probes whose
// failure is expected (e.g. checking whether a remote exists).
func (r Repo) quiet() Repo {
	r.Output = nil
	return r
}

// CurrentBranch returns the checked out branch of the host repository.
func (r Repo) CurrentBranch(ctx context.Context) (string, error) {
	branch, err := r.git(ctx, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return "", fmt.Errorf("determine current branch (detached HEAD?): %w", err)
	}
	return branch, nil
}

// InWorkTree reports whether the project folder is in a Git work tree.
func (r Repo) InWorkTree(ctx context.Context) bool {
	inside, err := r.quiet().git(ctx, "rev-parse", "--is-inside-work-tree")
	return err == nil && inside == "true"
}

// CopyableBranch returns the checked out branch of the host repository if it can be copied
// into the VM: the project folder must be in a Git work tree, HEAD must name a branch and
// that branch must have a commit. The errors say how to get there, so 'kastl start' can
// check this before the VM boots.
func (r Repo) CopyableBranch(ctx context.Context) (string, error) {
	if !r.InWorkTree(ctx) {
		return "", fmt.Errorf("%s is not in a git repository; kastl copies the repository into the VM: "+
			"run 'git init' and commit the project first (e.g. 'git add -A && git commit -m Initial')", r.Dir)
	}
	branch, err := r.quiet().git(ctx, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return "", errors.New("HEAD is detached; kastl copies the current branch into the VM: check out a branch first")
	}
	_, err = r.quiet().git(ctx, "rev-parse", "--verify", "--quiet", "--end-of-options", "refs/heads/"+branch+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("branch %s has no commits yet; kastl copies the current branch into the VM: "+
			"commit the project first (e.g. 'git add -A && git commit -m Initial')", branch)
	}
	return branch, nil
}

// EnsureRemote adds or updates the vm remote. An existing vm remote pointing
// somewhere else than a kastl VM is not touched.
func (r Repo) EnsureRemote(ctx context.Context) error {
	url, err := r.quiet().git(ctx, "remote", "get-url", RemoteName)
	switch {
	case err != nil:
		_, err = r.git(ctx, "remote", "add", RemoteName, r.RemoteURL)
		if err != nil {
			return fmt.Errorf("add remote %s: %w", RemoteName, err)
		}
	case url == r.RemoteURL:
	case !strings.HasPrefix(url, "kastl-"):
		// Not a kastl remote: leave it alone, including its fetch settings.
		return fmt.Errorf("remote %q already exists with url %q; rename it to let kastl manage it", RemoteName, url)
	default:
		_, err = r.git(ctx, "remote", "set-url", RemoteName, r.RemoteURL)
		if err != nil {
			return fmt.Errorf("update remote %s: %w", RemoteName, err)
		}
	}

	// Tags created in the VM must never land in refs/tags of the host: a later
	// "git push --tags" would publish them, and a tag named like a VM branch would shadow it.
	_, err = r.git(ctx, "config", "remote."+RemoteName+".tagOpt", "--no-tags")
	if err != nil {
		return fmt.Errorf("disable tag fetching for %s: %w", RemoteName, err)
	}

	// The LFS server in the VM (git-lfs-transfer) does not implement locking.
	key := lfsLocksVerifyKey(r.RemoteURL)
	if key == "" {
		return nil
	}
	_, err = r.git(ctx, "config", key, "false")
	if err != nil {
		return fmt.Errorf("disable LFS lock verification for %s: %w", RemoteName, err)
	}
	return nil
}

// HostRefPrefix is where Push puts the host branches in the VM repository, next to the branches
// themselves: refs/remotes/host/<branch>, i.e. host/<branch> for git in the VM. When the VM has
// commits of its own on a branch, the push of the branch is rejected, but the VM still gets the
// host state to rebase onto. The host never reads these refs back (Fetch takes refs/heads/*).
const HostRefPrefix = "refs/remotes/host/"

// DivergedError reports branches whose push was rejected because the VM has commits on them
// that the host does not have.
type DivergedError struct {
	Branches []string
}

// Error implements error.
func (e *DivergedError) Error() string {
	branch := e.Branches[0]
	return fmt.Sprintf("the VM has commits on %s that the host does not have (the histories diverged). "+
		"Your %s is in the VM as host/%s now: rebase there ('git rebase host/%s' in 'kastl shell', or ask Claude), "+
		"then 'kastl fetch' and 'kastl merge'. Or 'kastl push --force' replaces the VM's branch (its commits are backed up)",
		strings.Join(e.Branches, ", "), branch, branch, branch)
}

// Push pushes the given branches (or the current branch if empty) to the VM, each also as
// host/<branch> (see HostRefPrefix), then the host tags on those branches (see pushTags).
// A branch the VM has diverged from yields a DivergedError.
func (r Repo) Push(ctx context.Context, branches []string) error {
	if len(branches) == 0 {
		branch, err := r.CurrentBranch(ctx)
		if err != nil {
			return err
		}
		branches = []string{branch}
	}

	err := r.pushLFS(ctx, branches)
	if err != nil {
		return err
	}

	args := []string{"push", RemoteName}
	for _, branch := range branches {
		args = append(args, branch)
		// Only for local branches: an argument may also be a refspec or a commit.
		_, err = r.quiet().git(ctx, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
		if err == nil {
			args = append(args, "+refs/heads/"+branch+":"+HostRefPrefix+branch)
		}
	}
	_, err = r.git(ctx, args...)
	if err != nil {
		diverged := divergedBranches(err, branches)
		if len(diverged) > 0 {
			return fmt.Errorf("push to vm: %w", &DivergedError{Branches: diverged})
		}
		return fmt.Errorf("push to vm: %w", err)
	}
	return r.pushTags(ctx, branches)
}

// divergedBranches returns the branches git push rejected as non-fast-forward (the VM has
// commits the host lacks), from git's report lines like
// " ! [rejected]        main -> main (non-fast-forward)".
func divergedBranches(err error, branches []string) []string {
	var gitErr *GitError
	if !errors.As(err, &gitErr) {
		return nil
	}
	var diverged []string
	for _, line := range strings.Split(gitErr.Stderr, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 || fields[0] != "!" || fields[1] != "[rejected]" || fields[3] != "->" {
			continue
		}
		reason := strings.Join(fields[5:], " ")
		if reason != "(non-fast-forward)" && reason != "(fetch first)" {
			continue
		}
		for _, branch := range branches {
			if fields[4] == branch && !slices.Contains(diverged, branch) {
				diverged = append(diverged, branch)
			}
		}
	}
	return diverged
}

// pushLFS uploads all LFS objects referenced by the branches before the refs are pushed,
// so that the checkout in the VM (receive.denyCurrentBranch=updateInstead) finds them.
// The pre-push hook of git-lfs is not sufficient: it skips objects it assumes the remote
// already has because of vm/* tracking refs, which are stale after the VM repository was
// recreated. The server answers noop for objects it already stores, so nothing is uploaded
// twice. Skipped if git-lfs is not installed on the host.
func (r Repo) pushLFS(ctx context.Context, branches []string) error {
	_, err := exec.LookPath("git-lfs")
	if err != nil {
		return nil
	}

	args := append([]string{"lfs", "push", "--all", RemoteName}, branches...)
	_, err = r.git(ctx, args...)
	if err != nil {
		return fmt.Errorf("push LFS objects to vm: %w", err)
	}
	return nil
}

// Fetch fetches all branches from the VM into refs/remotes/vm/*.
func (r Repo) Fetch(ctx context.Context) error {
	return r.fetch(ctx, true)
}

// FetchKeep fetches like Fetch but keeps vm/* refs of branches that no longer exist in the
// VM (no pruning). Used before recreating the VM repository, so nothing is lost before backup.
// A kept ref that blocks a new VM branch (vm/x after 'git branch -m x x/y' in the VM, or
// the other way round) would make the fetch fail; it is backed up under refs/kastl-backup/
// and removed first.
func (r Repo) FetchKeep(ctx context.Context) error {
	err := r.moveConflictingRefs(ctx)
	if err != nil {
		return err
	}
	return r.fetch(ctx, false)
}

// moveConflictingRefs backs up and deletes vm/* refs of branches that no longer exist in
// the VM and whose names clash with a VM branch (one is a directory of the other).
func (r Repo) moveConflictingRefs(ctx context.Context) error {
	out, err := r.git(ctx, "ls-remote", "--heads", RemoteName)
	if err != nil {
		return fmt.Errorf("list VM branches: %w", err)
	}
	remote := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		_, ref, ok := strings.Cut(line, "\t")
		name, isHead := strings.CutPrefix(ref, "refs/heads/")
		if ok && isHead {
			remote[name] = true
		}
	}
	local, err := r.remoteBranchNames(ctx)
	if err != nil {
		return fmt.Errorf("list fetched VM branches: %w", err)
	}

	var conflicting []string
	for _, name := range local {
		if remote[name] {
			continue
		}
		for other := range remote {
			if strings.HasPrefix(other, name+"/") || strings.HasPrefix(name, other+"/") {
				conflicting = append(conflicting, name)
				break
			}
		}
	}
	if len(conflicting) == 0 {
		return nil
	}

	stamp, err := r.unusedBackupStamp(ctx, time.Now().Add(-time.Second))
	if err != nil {
		return err
	}
	for _, name := range conflicting {
		old, err := r.ResolveCommit(ctx, RemoteRef(name))
		if err != nil {
			return err
		}
		ref, err := r.Backup(ctx, name, stamp)
		if err != nil {
			return err
		}
		_, err = r.git(ctx, "update-ref", "-d", RemoteRef(name), old)
		if err != nil {
			return fmt.Errorf("remove %s: %w", RemoteRef(name), err)
		}
		if r.Output != nil {
			fmt.Fprintf(r.Output, "Saved %s as %s: it blocks a renamed VM branch (see 'kastl backups')\n",
				termsafe.String(RemoteRef(name)), termsafe.String(ref)) // Branch from the VM.
		}
	}
	return nil
}

// unusedBackupStamp returns the backup stamp of t, or of an earlier second, that no backup
// uses yet. Backups made later with the stamp of the current time cannot clash with it
// (refs/kastl-backup/<stamp>/x and …/<stamp>/x/y cannot both exist).
func (r Repo) unusedBackupStamp(ctx context.Context, t time.Time) (string, error) {
	for range 3600 {
		stamp := t.Format(backupStampLayout)
		out, err := r.quiet().git(ctx, "for-each-ref", "--count=1", "--format=x", BackupPrefix+stamp+"/")
		if err != nil {
			return "", fmt.Errorf("list backups: %w", err)
		}
		if out == "" {
			return stamp, nil
		}
		t = t.Add(-time.Second)
	}
	return "", errors.New("no unused backup stamp in the last hour")
}

// fetch fetches all VM branches and their LFS objects. Tags are never fetched (see EnsureRemote).
func (r Repo) fetch(ctx context.Context, prune bool) error {
	// fsckObjects: objects from the VM are checked like a careful server checks pushes
	// (malformed commits and trees, .gitmodules tricks), before review and merge parse them.
	args := []string{"-c", "fetch.fsckObjects=true", "fetch", "--no-tags", "--no-recurse-submodules"}
	if prune {
		args = append(args, "--prune")
	} else {
		// Explicit: fetch.prune or remote.vm.prune in the host config would prune otherwise.
		args = append(args, "--no-prune")
	}
	_, err := r.git(ctx, append(args, RemoteName)...)
	if err != nil {
		return fmt.Errorf("fetch from vm: %w", err)
	}
	return r.fetchLFS(ctx)
}

// lfsPointerMaxSize is the size limit of LFS pointer files: larger blobs are no pointers.
const lfsPointerMaxSize = 1024

// fetchLFS downloads the LFS objects of all vm/* branches (via git-lfs-transfer in the VM),
// so that merging VM commits can check out LFS files and a later push of the merged commits
// to another server finds every object it must upload (git-lfs uploads those of every pushed
// commit). Skipped if git-lfs is not installed.
//
// git lfs fetch with refs only downloads the objects in the tree at each ref: an LFS file
// changed twice between two fetches would lack its intermediate version. --all walks the
// whole history and fails on old objects that neither the host (a clone has only those of
// its checkout) nor the VM has. Several refs in one call fail over the pure SSH protocol once
// a second ref needs a transfer (git-lfs 3.7: connection unavailable), and one call per
// commit is slow (each scans a whole tree). So the candidate pointer blobs (those at the
// branch tips and those of commits the host has on no branch, tag or other remote) are put
// into the tree of one commit made for this purpose (lfsPointerCommit), and git-lfs fetches
// the objects at that commit. It and its tree are unreachable objects that git gc removes.
// Objects already present are not transferred again.
func (r Repo) fetchLFS(ctx context.Context) error {
	_, err := exec.LookPath("git-lfs")
	if err != nil {
		return nil
	}

	names, err := r.remoteBranchNames(ctx)
	if err != nil {
		return fmt.Errorf("list VM branches for LFS fetch: %w", err)
	}
	if len(names) == 0 {
		return nil // No VM branches fetched yet.
	}

	// Full ref names and object IDs only: VM branch names never reach git as arguments.
	refs := make([]string, 0, len(names))
	for _, name := range names {
		refs = append(refs, RemoteRef(name))
	}
	blobs, err := r.lfsPointerCandidates(ctx, refs)
	if err != nil {
		return fmt.Errorf("list LFS pointers of VM commits: %w", err)
	}
	if len(blobs) == 0 {
		return nil // No small files: nothing can be an LFS pointer.
	}
	commit, err := r.lfsPointerCommit(ctx, blobs)
	if err != nil {
		return fmt.Errorf("collect LFS pointers of VM commits: %w", err)
	}

	_, err = r.git(ctx, "lfs", "fetch", RemoteName, commit)
	if err != nil {
		return fmt.Errorf("fetch LFS objects from vm: %w", err)
	}
	return nil
}

// lfsPointerCandidates returns the IDs of the blobs of at most lfsPointerMaxSize bytes in
// the trees at refs and in the commits reachable from refs that are on no local branch,
// tag or remote-tracking branch of another remote.
func (r Repo) lfsPointerCandidates(ctx context.Context, refs []string) ([]string, error) {
	newObjects := append([]string{"rev-list", "--objects", "--no-object-names"}, refs...)
	newObjects = append(newObjects, "--not", "--branches", "--tags", "--exclude="+RemoteName+"/*", "--remotes", "--")
	out, err := r.quiet().git(ctx, newObjects...)
	if err != nil {
		return nil, err
	}
	ids := strings.Fields(out)
	tipObjects := append([]string{"rev-list", "--objects", "--no-object-names", "--no-walk"}, refs...)
	out, err = r.quiet().git(ctx, append(tipObjects, "--")...)
	if err != nil {
		return nil, err
	}
	ids = append(ids, strings.Fields(out)...)
	slices.Sort(ids)
	ids = slices.Compact(ids)

	out, err = r.quiet().gitInput(ctx, strings.Join(ids, "\n"),
		"cat-file", "--batch-check=%(objecttype) %(objectname) %(objectsize)")
	if err != nil {
		return nil, err
	}
	var blobs []string
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[0] != "blob" {
			continue
		}
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err == nil && size <= lfsPointerMaxSize {
			blobs = append(blobs, fields[1])
		}
	}
	return blobs, nil
}

// lfsPointerCommit writes a tree holding the given blobs, each named by its ID, and a
// commit of it with a fixed identity and date (the same blobs give the same commit), and
// returns the commit ID. Neither is referenced by any ref.
func (r Repo) lfsPointerCommit(ctx context.Context, blobs []string) (string, error) {
	var entries strings.Builder
	for _, blob := range blobs {
		fmt.Fprintf(&entries, "100644 blob %s\t%s\n", blob, blob)
	}
	tree, err := r.quiet().gitInput(ctx, entries.String(), "mktree")
	if err != nil {
		return "", err
	}
	fixed := r.quiet()
	fixed.Env = append(slices.Clone(r.Env),
		"GIT_AUTHOR_NAME=kastl", "GIT_AUTHOR_EMAIL=kastl@localhost", "GIT_AUTHOR_DATE=@0 +0000",
		"GIT_COMMITTER_NAME=kastl", "GIT_COMMITTER_EMAIL=kastl@localhost", "GIT_COMMITTER_DATE=@0 +0000")
	return fixed.gitInput(ctx, "", "commit-tree", "--no-gpg-sign", "-m", "kastl: LFS pointers of VM commits", strings.TrimSpace(tree))
}

// lfsLocksVerifyKey returns the git config key disabling LFS lock verification for an
// SSH remote URL like host:path. git-lfs derives https://host/path.git/info/lfs from it.
func lfsLocksVerifyKey(remoteURL string) string {
	host, path, ok := strings.Cut(remoteURL, ":")
	if !ok || host == "" || strings.Contains(host, "/") {
		return ""
	}
	path = strings.TrimSuffix(strings.TrimPrefix(path, "/"), ".git")
	return "lfs.https://" + host + "/" + path + ".git/info/lfs.locksverify"
}

// Incoming returns one-line summaries of commits on vm/<branch> that are not in HEAD.
func (r Repo) Incoming(ctx context.Context, branch string) ([]string, error) {
	if !r.HasRemoteBranch(ctx, branch) {
		return nil, nil // Branch does not exist in the VM.
	}
	return r.IncomingCommits(ctx, RemoteRef(branch))
}

// IncomingCommits returns one-line summaries of commits reachable from head but not from HEAD.
func (r Repo) IncomingCommits(ctx context.Context, head string) ([]string, error) {
	return r.LatestIncomingCommits(ctx, head, 0)
}

// LatestIncomingCommits is IncomingCommits limited to the newest n commits (all if n <= 0).
func (r Repo) LatestIncomingCommits(ctx context.Context, head string, n int) ([]string, error) {
	args := []string{"log", "--oneline", "--no-decorate", "--no-color", "--no-show-signature"}
	if n > 0 {
		args = append(args, "--max-count="+strconv.Itoa(n))
	}
	out, err := r.git(ctx, append(args, "HEAD.."+head, "--")...)
	if err != nil {
		return nil, fmt.Errorf("list incoming commits: %w", err)
	}
	if out == "" {
		return nil, nil
	}
	return strings.Split(out, "\n"), nil
}

// IsGitMissing reports whether err was caused by git missing in the guest.
func IsGitMissing(err error) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == errGitMissing
}

// RemoveRemote deletes the vm remote if its URL starts with urlPrefix.
func (r Repo) RemoveRemote(ctx context.Context, urlPrefix string) error {
	url, err := r.quiet().git(ctx, "remote", "get-url", RemoteName)
	if err != nil || !strings.HasPrefix(url, urlPrefix) {
		return nil // No remote or not ours.
	}

	_, err = r.git(ctx, "remote", "remove", RemoteName)
	if err != nil {
		return fmt.Errorf("remove remote %s: %w", RemoteName, err)
	}
	return nil
}

// Identity is the git author identity.
type Identity struct {
	Name  string
	Email string
}

// Identity returns user.name and user.email effective in the host repository.
// Missing values are returned empty.
func (r Repo) Identity(ctx context.Context) Identity {
	q := r.quiet()
	name, _ := q.git(ctx, "config", "--get", "user.name")   // Unset is not an error here.
	email, _ := q.git(ctx, "config", "--get", "user.email") // Unset is not an error here.
	return Identity{Name: name, Email: email}
}

// SetGuestIdentity sets user.name and user.email in the guest repository at repoPath.
// Empty values are left untouched.
func SetGuestIdentity(ctx context.Context, guest Guest, repoPath string, id Identity) error {
	var cmds []string
	if id.Name != "" {
		cmds = append(cmds, "git -C "+config.ShellQuote(repoPath)+" config user.name "+config.ShellQuote(id.Name))
	}
	if id.Email != "" {
		cmds = append(cmds, "git -C "+config.ShellQuote(repoPath)+" config user.email "+config.ShellQuote(id.Email))
	}
	if len(cmds) == 0 {
		return nil
	}

	_, err := guest.Run(ctx, "set -e\n"+strings.Join(cmds, "\n"))
	if err != nil {
		return fmt.Errorf("set git identity in guest: %w", err)
	}
	return nil
}
