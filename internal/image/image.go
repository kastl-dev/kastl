// Package image builds the guest root filesystem from a Containerfile and provides the guest kernel.
package image

import (
	"bytes"
	"context"
	"debug/elf"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/kastl-dev/kastl/internal/seed"
	"github.com/kastl-dev/kastl/internal/state"
)

// errNoSSHD is the exit code of the rootfs script when sshd is missing in the image.
const errNoSSHD = 42

// BuildOptions configures an image build.
type BuildOptions struct {
	// Name is the VM name; images are tagged localhost/kastl-<name>:base and :latest.
	Name          string
	Containerfile string
	Context       string
	// Workspace is the project folder; ignore files of the build may be symlinks to files
	// in it (see readIgnoreFile). Empty: only into the context and the Containerfile's directory.
	Workspace string
	NoCache   bool
	Pull      bool
	// RootDiskBytes is the size of the sparse root disk.
	RootDiskBytes int64
	// AgentBinary is the static executable installed as the guest init.
	AgentBinary string
	// LFSTransferBinary is the static git-lfs-transfer server installed into the guest.
	LFSTransferBinary string
	// E2fsckBinary is the static e2fsck the agent checks the root and data disks with.
	E2fsckBinary string
	// Output receives the progress output of external commands.
	Output io.Writer
}

// Label marks the images kastl builds for a VM; its value is the VM name. Together with
// the repository name it tells kastl's images apart from other images named localhost/kastl-*.
// It is set with 'podman build --label', which a LABEL in the Containerfile cannot override.
// Images built on top of a VM image inherit it.
const Label = "kastl.vm"

// Repository returns the image repository of a VM, e.g. localhost/kastl-proj.
func Repository(name string) string { return "localhost/kastl-" + name }

// BaseImage returns the image reference built from the user's Containerfile.
func BaseImage(name string) string { return Repository(name) + ":base" }

// FinalImage returns the image reference including the guest agent.
func FinalImage(name string) string { return Repository(name) + ":latest" }

// Build builds the container image, adds the guest agent and converts the result
// into an ext4 root disk at paths.RootDisk(). Image metadata is stored in paths.ImageInfo().
func Build(ctx context.Context, paths state.Paths, opts BuildOptions) error {
	for _, bin := range []string{opts.AgentBinary, opts.LFSTransferBinary, opts.E2fsckBinary} {
		err := CheckStatic(bin)
		if err != nil {
			return err
		}
	}

	err := buildBase(ctx, opts)
	if err != nil {
		return err
	}

	info, err := inspect(ctx, BaseImage(opts.Name))
	if err != nil {
		return err
	}

	err = buildFinal(ctx, opts)
	if err != nil {
		return err
	}

	passwdPath := paths.RootDisk() + ".passwd"
	homeHashPath := paths.RootDisk() + ".home-hash"
	defer func() {
		_ = os.Remove(passwdPath)   // Temporary output; missing after a failed build.
		_ = os.Remove(homeHashPath) // Temporary output; missing after a failed build.
	}()
	// The new disk takes the place of the old one only when its metadata is complete: a
	// failure before leaves the old disk with its own metadata.
	rootDiskTmp := paths.RootDisk() + ".tmp"
	defer func() {
		_ = os.Remove(rootDiskTmp) // Left by a failure; renamed away otherwise.
	}()
	err = makeRootDisk(ctx, FinalImage(opts.Name), rootDiskTmp, passwdPath, homeHashPath, opts.RootDiskBytes, opts.Output)
	if err != nil {
		return err
	}

	passwd, err := os.ReadFile(passwdPath)
	if err != nil {
		return fmt.Errorf("read image /etc/passwd: %w", err)
	}
	info.Users = ParsePasswd(string(passwd))

	homeHash, err := os.ReadFile(homeHashPath)
	if err != nil {
		return fmt.Errorf("read hash of the image /home: %w", err)
	}
	info.HomeHash = strings.TrimSpace(string(homeHash))
	info.AgentLevel = seed.AgentLevel

	err = os.Rename(rootDiskTmp, paths.RootDisk())
	if err != nil {
		return fmt.Errorf("rename root disk: %w", err)
	}
	err = state.WriteJSON(paths.ImageInfo(), info)
	if err != nil {
		// The metadata of the old disk (users, /home hash, agent level) must not describe the
		// new one: without any, start asks for a build.
		_ = os.Remove(paths.ImageInfo()) // Best effort; the write error is the one to report.
		return err
	}
	return nil
}

// buildBase runs podman build for the user's Containerfile. podman runs in a private
// mount namespace and gets a view of the context without any .git (see hideGitScript).
func buildBase(ctx context.Context, opts BuildOptions) error {
	for _, tool := range []string{"unshare", "mount", "find"} {
		_, err := exec.LookPath(tool)
		if err != nil {
			return fmt.Errorf("build image %s: %s is needed to keep the host repository out of the build: %w",
				BaseImage(opts.Name), tool, err)
		}
	}

	dir, err := os.MkdirTemp("", "kastl-build-*")
	if err != nil {
		return fmt.Errorf("create build directory: %w", err)
	}
	defer func() {
		_ = os.RemoveAll(dir) // Temporary ignore file and mount point.
	}()

	ignoreFile, err := writeIgnoreFile(dir, opts.Containerfile, opts.Context, opts.Workspace)
	if err != nil {
		return err
	}
	scratch := filepath.Join(dir, "scratch")
	err = os.Mkdir(scratch, 0o700)
	if err != nil {
		return fmt.Errorf("create build directory: %w", err)
	}

	err = runCmdGroup(ctx, opts.Output, "podman", hiddenGitArgs(scratch, opts.Context, baseBuildArgs(opts, ignoreFile, hiddenGitContext(scratch)))...)
	if err != nil {
		return fmt.Errorf("build image %s: %w", BaseImage(opts.Name), err)
	}
	return nil
}

// hideGitScript runs inside 'podman unshare' and a new private mount namespace ('unshare
// --mount --propagation private'), in which the rootless user namespace may mount. It
// mounts a read-only overlayfs of the build context without any .git (names compared
// case-insensitively, for case-insensitive filesystems: the workspace repository,
// submodules, nested clones) at <scratch>/context and runs podman with the remaining
// arguments, which build that directory. The mounts exist only in this namespace and
// vanish with podman.
//
// The ignore file only filters COPY and ADD by name. A RUN step can mount any context path
// (RUN --mount=type=bind,source=.git), also through a symlink in the context (l -> .git);
// buildah makes a writable bind mount (rw) an overlayfs with the context path as its lower
// layer, and overlayfs ignores mounts below a layer, so covering each .git with a mount
// would not do. Here the .git entries are not in the tree at all: the lower layers are a
// directory of whiteouts (character device 0/0, one per .git) on top of a non-recursive
// bind mount of the context, which is unmounted again once the overlay holds it. buildah's
// own overlay then stacks on this one. The whiteout layer's directories get the mode,
// owner and times of the context directories they shadow. podman confines every path
// (also absolute symlinks) to the context, so a .git above it is out of reach and needs
// no hiding.
//
// The scan runs in the namespace with podman's privileges (CAP_DAC_OVERRIDE over the
// mapped IDs): a directory it cannot read fails the build, as it cannot tell whether a
// .git lies below; symlinks are not followed. Paths go to the shell as arguments, never
// through a pipe, so any name works.
// Arguments: $1 an empty directory, $2 the build context, then the podman arguments.
const hideGitScript = `set -eu
scratch=$1 context=$2
shift 2
mount -t tmpfs -o mode=0700 kastl-build "$scratch"
cd "$scratch"
mkdir lower whiteouts context
mount --bind "$context" lower
if ! find lower -mindepth 1 -iname .git -prune -exec sh -c '
set -eu
for path; do
	rel=${path#lower}
	mkdir -p "whiteouts${rel%/*}"
	mknod "whiteouts$rel" c 0 0
done' sh {} +; then
	echo "kastl: cannot search the whole build context for .git (see above): move unreadable directories out of the build context" >&2
	exit 1
fi
find whiteouts -type d -exec sh -c '
set -eu
for dir; do
	source=lower${dir#whiteouts}
	chown "$(stat -c %u:%g "$source")" "$dir" 2>/dev/null || : # Unmapped owners stay.
	chmod "$(stat -c %a "$source")" "$dir"
	touch -r "$source" "$dir"
done' sh {} +
if ! mount -t overlay -o lowerdir=whiteouts:lower,userxattr kastl-context context; then
	echo "kastl: cannot build an overlay of the build context, which hides the host .git: it needs Linux 5.11 or newer and a context on a filesystem overlayfs can stack (not vfat/exFAT, not case-insensitive directories)" >&2
	exit 1
fi
umount lower
exec podman "$@"
`

// hiddenGitContext returns the directory hideGitScript mounts the context at.
func hiddenGitContext(scratch string) string {
	return filepath.Join(scratch, "context")
}

// hiddenGitArgs returns the podman arguments that run podman with podmanArgs, which build
// hiddenGitContext(scratch), on a view of contextDir without .git (see hideGitScript).
// scratch is an empty directory.
func hiddenGitArgs(scratch, contextDir string, podmanArgs []string) []string {
	args := []string{"unshare", "unshare", "--mount", "--propagation", "private", "sh", "-c", hideGitScript, "sh", scratch, contextDir}
	return append(args, podmanArgs...)
}

// baseBuildArgs returns the podman arguments building the user's Containerfile in
// contextDir (the hidden-.git view of opts.Context).
func baseBuildArgs(opts BuildOptions, ignoreFile, contextDir string) []string {
	args := []string{
		"build", "-t", BaseImage(opts.Name), "--label", Label + "=" + opts.Name,
		"-f", opts.Containerfile, "--ignorefile", ignoreFile,
	}
	if opts.NoCache {
		args = append(args, "--no-cache")
	}
	if opts.Pull {
		args = append(args, "--pull=always")
	}
	return append(args, contextDir)
}

// gitExclusions are appended to the ignore file of every build. The build context may be
// the workspace root (build.context: ..), and the untrusted Containerfile could COPY the
// host repository into the image: its config (credentials in remote URLs), hooks and
// branches the VM must not see. The patterns come last, so no earlier '!' pattern of the
// project can re-include anything below .git. The patterns only filter COPY and ADD by
// name; hideGitScript keeps .git out of the context for RUN --mount and symlinks too.
const gitExclusions = "\n# Added by kastl: the host repository never goes into the image.\n.git\n**/.git\n"

// maxIgnoreFileSize bounds the project's ignore file, which is read from the untrusted
// workspace (it could be a symlink to /dev/zero).
const maxIgnoreFileSize = 1 << 20

// writeIgnoreFile writes the ignore file for the build into dir: the project's own ignore
// file (if any) followed by gitExclusions. podman uses only the --ignorefile then, so the
// project's patterns are carried over. workspace (may be empty) bounds the targets of
// symlinked ignore files (see readIgnoreFile). It returns the path of the written file.
func writeIgnoreFile(dir, containerfile, contextDir, workspace string) (string, error) {
	content, err := readIgnoreFile(containerfile, contextDir, workspace)
	if err != nil {
		return "", err
	}
	if len(content) > 0 && !bytes.HasSuffix(content, []byte("\n")) {
		content = append(content, '\n')
	}
	content = append(content, gitExclusions...)

	path := filepath.Join(dir, "containerignore")
	err = os.WriteFile(path, content, 0o600)
	if err != nil {
		return "", fmt.Errorf("write build ignore file: %w", err)
	}
	return path, nil
}

// readIgnoreFile returns the content of the first existing ignore file podman or docker
// would use for the build: <containerfile>.containerignore, <containerfile>.dockerignore,
// <context>/.containerignore, <context>/.dockerignore. It returns nil if there is none.
// A candidate may be a symlink only to a file inside the workspace (if given), the build
// context or the directory of the Containerfile, outside a .git directory: the workspace is
// untrusted and could point it at any host file. A monorepo with the context in a
// subdirectory may link the context's ignore file to one at the workspace root.
func readIgnoreFile(containerfile, contextDir, workspace string) ([]byte, error) {
	candidates := []string{
		containerfile + ".containerignore",
		containerfile + ".dockerignore",
		filepath.Join(contextDir, ".containerignore"),
		filepath.Join(contextDir, ".dockerignore"),
	}
	roots := []string{contextDir, filepath.Dir(containerfile)}
	if workspace != "" {
		roots = append(roots, workspace)
	}
	for _, candidate := range candidates {
		path, err := resolveIgnoreFile(candidate, roots)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("ignore file: %w", err)
		}
		data, err := readSmallRegularFile(path, maxIgnoreFileSize)
		if err != nil {
			return nil, fmt.Errorf("ignore file: %w", err)
		}
		return data, nil
	}
	return nil, nil
}

// resolveIgnoreFile returns path, or the target of path if it is a symlink into one of the
// roots and not into a .git directory: none of its components is named .git (in any letter
// case) and none of its directories is the .git of a root by identity (a case-insensitive
// filesystem or a bind mount shows it under another name). Errors wrap os.ErrNotExist if
// path or its target does not exist.
func resolveIgnoreFile(path string, roots []string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", fmt.Errorf("stat %q: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return path, nil
	}
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("resolve %q: %w", path, err)
	}

	inside := false
	var gitDirs []os.FileInfo
	for _, root := range roots {
		realRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			return "", fmt.Errorf("resolve %q: %w", root, err)
		}
		gitInfo, err := os.Stat(filepath.Join(realRoot, ".git"))
		if err == nil {
			gitDirs = append(gitDirs, gitInfo)
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("stat %q: %w", filepath.Join(realRoot, ".git"), err)
		}
		rel, err := filepath.Rel(realRoot, target)
		if err == nil && filepath.IsLocal(rel) {
			inside = true
		}
	}
	if !inside {
		return "", fmt.Errorf("%q points to %q outside the build context and the workspace", path, target)
	}

	for dir := target; ; dir = filepath.Dir(dir) {
		if strings.EqualFold(filepath.Base(dir), ".git") {
			return "", fmt.Errorf("%q points into the .git directory %q", path, target)
		}
		dirInfo, err := os.Stat(dir)
		if err == nil && slices.ContainsFunc(gitDirs, func(gitDir os.FileInfo) bool { return os.SameFile(dirInfo, gitDir) }) {
			return "", fmt.Errorf("%q points into the .git directory %q", path, target)
		}
		if dir == filepath.Dir(dir) {
			return target, nil
		}
	}
}

// readSmallRegularFile reads path if it is a regular file of at most limit bytes. It opens
// non-blocking and without following a symlink and checks the opened file, so a FIFO or
// device cannot block or flood it.
func readSmallRegularFile(path string, limit int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("open %q: %w", path, err)
	}
	defer func() {
		_ = f.Close() // Read-only file.
	}()

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%q is not a regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read %q: %w", path, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%q is larger than %d bytes", path, limit)
	}
	return data, nil
}

// NoPushHelper is the git remote helper installed as seed.NoPushHelperPath. git runs it for
// every push, fetch or pull of the origin remote kastl adds to the guest repository; it explains
// how commits get out of the VM instead of a generic "no configured push destination".
const NoPushHelper = `#!/bin/sh
# Generated by kastl: remote helper of the origin remote (kastl-vm::…) in the VM repository.
printf '%s\n' \
	'kastl: this repository is a copy inside the kastl VM; nothing is pushed or fetched from here.' \
	'kastl: commit your work here, then review and merge it on the host: kastl merge (or m in kastl ui).' >&2
exit 1
`

// buildFinal layers the guest agent on top of the base image.
func buildFinal(ctx context.Context, opts BuildOptions) error {
	dir, err := os.MkdirTemp("", "kastl-agent-build-*")
	if err != nil {
		return fmt.Errorf("create agent build context: %w", err)
	}
	defer func() {
		_ = os.RemoveAll(dir) // Temporary build context.
	}()

	err = copyFile(opts.AgentBinary, filepath.Join(dir, "kastl-agent"), 0o755)
	if err != nil {
		return fmt.Errorf("copy agent binary: %w", err)
	}
	err = copyFile(opts.LFSTransferBinary, filepath.Join(dir, "git-lfs-transfer"), 0o755)
	if err != nil {
		return fmt.Errorf("copy git-lfs-transfer binary: %w", err)
	}
	err = copyFile(opts.E2fsckBinary, filepath.Join(dir, "e2fsck"), 0o755)
	if err != nil {
		return fmt.Errorf("copy e2fsck binary: %w", err)
	}

	err = os.WriteFile(filepath.Join(dir, "git-remote-kastl-vm"), []byte(NoPushHelper), 0o755)
	if err != nil {
		return fmt.Errorf("write git remote helper: %w", err)
	}

	containerfile := fmt.Sprintf("FROM %s\nUSER root\n"+
		"COPY --chmod=0755 kastl-agent %s\nCOPY --chmod=0755 git-lfs-transfer %s\nCOPY --chmod=0755 e2fsck %s\n"+
		"COPY --chmod=0755 git-remote-kastl-vm %s\n",
		BaseImage(opts.Name), seed.AgentPath, seed.LFSTransferPath, seed.E2fsckPath, seed.NoPushHelperPath)
	err = os.WriteFile(filepath.Join(dir, "Containerfile"), []byte(containerfile), 0o644)
	if err != nil {
		return fmt.Errorf("write agent containerfile: %w", err)
	}

	// One layer for all steps: the binaries change with every kastl version, so cached
	// intermediate layers would never be reused, and committing each COPY separately
	// makes this build about three times slower.
	err = runCmdGroup(ctx, opts.Output, "podman", "build", "--layers=false", "-t", FinalImage(opts.Name),
		"--label", Label+"="+opts.Name, "-f", filepath.Join(dir, "Containerfile"), dir)
	if err != nil {
		return fmt.Errorf("build image %s: %w", FinalImage(opts.Name), err)
	}
	return nil
}

// inspect reads USER and ENV of the given image.
func inspect(ctx context.Context, image string) (state.ImageInfo, error) {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "podman", "image", "inspect", image)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return state.ImageInfo{}, fmt.Errorf("inspect image %s: %w: %s", image, err, strings.TrimSpace(stderr.String()))
	}
	return parseInspect(image, out)
}

// parseInspect extracts the image info from podman image inspect JSON output.
func parseInspect(image string, data []byte) (state.ImageInfo, error) {
	var entries []struct {
		Config struct {
			User string   `json:"User"`
			Env  []string `json:"Env"`
		} `json:"Config"`
	}
	err := json.Unmarshal(data, &entries)
	if err != nil {
		return state.ImageInfo{}, fmt.Errorf("decode image inspect output: %w", err)
	}
	if len(entries) == 0 {
		return state.ImageInfo{}, fmt.Errorf("image %s not found", image)
	}

	return state.ImageInfo{
		Image: image,
		User:  entries[0].Config.User,
		Env:   entries[0].Config.Env,
	}, nil
}

// rootfsScript runs inside podman unshare, so file ownership is recorded as seen by the image.
// Arguments: $1 image, $2 output file, $3 size in KiB, $4 file receiving the image /etc/passwd,
// $5 exit code if sshd is missing, $6 file receiving the content hash of the image /home
// ("none" without /home).
//
// /etc/passwd is only read if neither it nor /etc is a symlink: an image could otherwise
// point it at a host file (absolute or ../ symlinks resolve outside the image mount). The
// hash of /home covers names, types, modes, owners, sizes and symlink targets of all
// entries and the content of regular files; find does not follow symlinks. A cancelled
// build sends SIGTERM to the script's process group (runCmdGroup): the TERM/INT trap exits
// through the EXIT trap, so the image is unmounted also then.
const rootfsScript = `set -eu
mnt=$(podman image mount "$1")
trap 'podman image unmount "$1" >/dev/null' EXIT
trap 'exit 143' TERM INT
if [ ! -x "$mnt/usr/sbin/sshd" ]; then
	echo "image $1 does not contain /usr/sbin/sshd (install openssh-server)" >&2
	exit "$5"
fi
: > "$4"
if [ -L "$mnt/etc" ] || [ -L "$mnt/etc/passwd" ]; then
	echo "ignoring /etc/passwd of $1: symlinks are not followed" >&2
elif [ -f "$mnt/etc/passwd" ]; then
	cat -- "$mnt/etc/passwd" > "$4"
fi
echo none > "$6" # No /home in the image (or a symlink, which the data disk replaces).
if [ -d "$mnt/home" ] && [ ! -L "$mnt/home" ]; then
	(cd "$mnt" && {
		find home -print0 | LC_ALL=C sort -z | xargs -0 -r stat -c '%N %f %u %g %s'
		find home -type f -print0 | LC_ALL=C sort -z | xargs -0 -r sha256sum
	}) | sha256sum | cut -d ' ' -f 1 > "$6"
fi
mkfs.ext4 -q -F -L kastl-root -d "$mnt" "$2" "$3k"
`

// makeRootDisk converts the image into a sparse ext4 disk at out (a temporary path: the
// caller renames it into place). The image /etc/passwd goes to passwdOut, the content hash
// of its /home to homeHashOut.
func makeRootDisk(ctx context.Context, image, out, passwdOut, homeHashOut string, sizeBytes int64, output io.Writer) error {
	err := runCmdGroup(ctx, output, "podman", "unshare", "sh", "-c", rootfsScript, "sh", image, out,
		strconv.FormatInt(sizeBytes/1024, 10), passwdOut, strconv.Itoa(errNoSSHD), homeHashOut)
	if err != nil {
		_ = os.Remove(out) // Best effort cleanup of the partial image.
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == errNoSSHD {
			return fmt.Errorf("image %s needs openssh-server installed", image)
		}
		return fmt.Errorf("create root disk from %s: %w", image, err)
	}
	return nil
}

// ParsePasswd parses /etc/passwd content into a map of user name to IDs.
// Malformed lines are skipped.
func ParsePasswd(content string) map[string]state.UserID {
	users := make(map[string]state.UserID)
	for _, line := range strings.Split(content, "\n") {
		fields := strings.Split(line, ":")
		if len(fields) < 4 || fields[0] == "" || strings.HasPrefix(fields[0], "#") {
			continue
		}
		uid, err := strconv.Atoi(fields[2])
		if err != nil {
			continue
		}
		gid, err := strconv.Atoi(fields[3])
		if err != nil {
			continue
		}
		users[fields[0]] = state.UserID{UID: uid, GID: gid}
	}
	return users
}

// CheckStatic returns an error if the executable at path is dynamically linked,
// because the guest image may not provide a compatible libc.
func CheckStatic(path string) error {
	f, err := elf.Open(path)
	if err != nil {
		return fmt.Errorf("open guest binary %s: %w", path, err)
	}
	defer func() {
		_ = f.Close() // Read-only file.
	}()

	for _, prog := range f.Progs {
		if prog.Type == elf.PT_INTERP {
			return fmt.Errorf("guest binary %s is dynamically linked; it must be static (Go: CGO_ENABLED=0)", path)
		}
	}
	return nil
}

// copyFile copies src to dst with the given permissions.
func copyFile(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}
	defer func() {
		_ = in.Close() // Read-only file.
	}()

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return fmt.Errorf("create %s: %w", dst, err)
	}

	_, err = io.Copy(out, in)
	if err != nil {
		_ = out.Close() // The copy error takes precedence.
		return fmt.Errorf("copy %s to %s: %w", src, dst, err)
	}

	err = out.Close()
	if err != nil {
		return fmt.Errorf("close %s: %w", dst, err)
	}
	return nil
}
