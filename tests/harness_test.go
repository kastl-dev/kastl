//go:build e2e

package tests

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	// envBinary overrides the kastl binary under test.
	envBinary = "KASTL_E2E_BIN"
	// envKeep keeps the temporary home after the run.
	envKeep = "KASTL_E2E_KEEP"
	// envTmpDir overrides the directory the temporary home is created in.
	envTmpDir = "KASTL_E2E_TMPDIR"

	// startTimeout covers the first image build (base image pull, package installation).
	startTimeout = 15 * time.Minute
	// commandTimeout covers all other kastl commands.
	commandTimeout = 3 * time.Minute

	// gitUserName and gitUserEmail are the git identity of the host.
	gitUserName  = "kastl e2e"
	gitUserEmail = "e2e@kastl.invalid"

	// baseImage is the base of all test images.
	baseImage = "docker.io/library/alpine:3.22"

	// The package installation of the test images lives in base images that TestMain builds
	// once and caches (see loadBaseImages), so the tests neither download packages nor wait
	// for apk. The project Containerfiles only build on top of them.

	// minimalBase has the packages kastl requires in the guest, plus git-lfs (LFS test),
	// busybox-extras for httpd (port forwarding test) and sudo (drop_caches and fstrim
	// need root).
	minimalBase           = "localhost/e2e-base-minimal:cached"
	minimalBaseDefinition = `FROM ` + baseImage + `
RUN apk add --no-cache openssh-server git git-lfs busybox-extras sudo \
    && adduser -D -u 1000 -s /bin/sh dev \
    && echo "dev ALL=(ALL) NOPASSWD: ALL" > /etc/sudoers.d/dev
`
	// podmanBase adds rootless podman for the login user. The agent assigns its
	// subordinate IDs (busybox adduser does not).
	podmanBase           = "localhost/e2e-base-podman:cached"
	podmanBaseDefinition = `FROM ` + baseImage + `
RUN apk add --no-cache openssh-server git podman \
    && adduser -D -u 1000 -s /bin/sh dev
`
	// egressBase adds curl, the CA store and podman (egress proxy test).
	egressBase           = "localhost/e2e-base-egress:cached"
	egressBaseDefinition = `FROM ` + baseImage + `
RUN apk add --no-cache openssh-server git curl ca-certificates podman \
    && adduser -D -u 1000 -s /bin/sh dev
`
	// debugfsImage runs debugfs on the host to damage disk images (fsck test).
	debugfsImage      = "localhost/e2e-debugfs:cached"
	debugfsDefinition = `FROM ` + baseImage + `
RUN apk add --no-cache e2fsprogs-extra
`

	// minimalContainerfile and podmanContainerfile are the project Containerfiles.
	minimalContainerfile = `FROM ` + minimalBase + `
USER dev
WORKDIR /home/dev
`
	podmanContainerfile = `FROM ` + podmanBase + `
USER dev
WORKDIR /home/dev
`

	// envImageCache overrides the directory of the cached base images.
	envImageCache = "KASTL_E2E_IMAGE_CACHE"
	// imageCacheMaxAge is how long cached base images are used before they are rebuilt with
	// current packages.
	imageCacheMaxAge = 7 * 24 * time.Hour
)

// baseImages maps the cached images to their Containerfiles.
func baseImages() map[string]string {
	return map[string]string{
		minimalBase:  minimalBaseDefinition,
		podmanBase:   podmanBaseDefinition,
		egressBase:   egressBaseDefinition,
		debugfsImage: debugfsDefinition,
	}
}

// TestMain isolates all host state of kastl and podman in a temporary home, so the tests
// neither see nor change the VMs, images and SSH config of the current user. The
// environment is process wide, which the kastl subprocesses inherit.
func TestMain(m *testing.M) {
	os.Exit(runMain(m))
}

// runMain prepares the temporary home, runs the tests and cleans up.
func runMain(m *testing.M) int {
	base, err := tempBase()
	if err != nil {
		fmt.Fprintf(os.Stderr, "temporary home: %v\n", err)
		return 1
	}
	// Short name: the runtime directory holds unix sockets (limit of 108 bytes).
	home, err := os.MkdirTemp(base, "kastl-e2e-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create temporary home: %v\n", err)
		return 1
	}

	// Resolved before isolateHome: the cache outlives the temporary home.
	cacheDir, err := imageCacheDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "image cache: %v\n", err)
		return 1
	}

	err = isolateHome(home)
	if err != nil {
		fmt.Fprintf(os.Stderr, "isolate home: %v\n", err)
		return 1
	}

	err = loadBaseImages(cacheDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "base images: %v\n", err)
		_ = removeHome(home) // The error above is what matters.
		return 1
	}

	code := m.Run()

	if os.Getenv(envKeep) == "1" {
		fmt.Fprintf(os.Stderr, "keeping temporary home %s\n", home)
		return code
	}
	err = removeHome(home)
	if err != nil {
		fmt.Fprintf(os.Stderr, "remove temporary home: %v\n", err)
	}
	return code
}

// tempBase returns the directory for the temporary home: envTmpDir, or the user's cache
// directory. Not the system temp directory: it is often a tmpfs, which holds the VM disks in
// RAM and does not support discard, so fstrim in the guest could not shrink them.
func tempBase() (string, error) {
	base := os.Getenv(envTmpDir)
	if base == "" {
		cache, err := os.UserCacheDir()
		if err != nil {
			return "", fmt.Errorf("resolve cache directory (or set %s): %w", envTmpDir, err)
		}
		base = cache
	}
	err := os.MkdirAll(base, 0o700)
	if err != nil {
		return "", fmt.Errorf("create %s: %w", base, err)
	}
	return base, nil
}

// imageCacheDir returns the directory of the cached base images: envImageCache, or
// kastl-e2e-images in the user's cache directory.
func imageCacheDir() (string, error) {
	dir := os.Getenv(envImageCache)
	if dir == "" {
		cache, err := os.UserCacheDir()
		if err != nil {
			return "", fmt.Errorf("resolve cache directory (or set %s): %w", envImageCache, err)
		}
		dir = filepath.Join(cache, "kastl-e2e-images")
	}
	err := os.MkdirAll(dir, 0o700)
	if err != nil {
		return "", fmt.Errorf("create %s: %w", dir, err)
	}
	return dir, nil
}

// loadBaseImages loads the base images (and baseImage) from an archive in cacheDir into
// the temporary podman storage. Without a current archive (missing, older than
// imageCacheMaxAge, or the Containerfiles changed: their hash names the archive), it builds
// the images, which downloads the packages, and saves them for the next runs.
func loadBaseImages(cacheDir string) error {
	images := baseImages()
	names := make([]string, 0, len(images))
	for name := range images {
		names = append(names, name)
	}
	slices.Sort(names)

	hash := sha256.New()
	hash.Write([]byte(baseImage))
	for _, name := range names {
		fmt.Fprintf(hash, "\x00%s\x00%s", name, images[name])
	}
	archive := filepath.Join(cacheDir, fmt.Sprintf("images-%x.tar", hash.Sum(nil)[:8]))

	info, err := os.Stat(archive)
	if err == nil && time.Since(info.ModTime()) < imageCacheMaxAge {
		out, err := exec.Command("podman", "load", "-q", "-i", archive).CombinedOutput()
		if err == nil {
			return nil
		}
		fmt.Fprintf(os.Stderr, "load %s failed, rebuilding: %v: %s\n", archive, err, out)
	}

	err = buildBaseImages(images)
	if err != nil {
		return err
	}

	// Write a new archive next to the old ones, then replace them. The temporary name is
	// per process: concurrent runs (several checkouts) must not write into the same file.
	tmp := fmt.Sprintf("%s.tmp-%d", archive, os.Getpid())
	args := append([]string{"save", "-q", "-m", "-o", tmp, baseImage}, names...)
	out, err := exec.Command("podman", args...).CombinedOutput()
	if err != nil {
		_ = os.Remove(tmp) // Partial archive.
		return fmt.Errorf("save base images: %w: %s", err, out)
	}
	err = os.Rename(tmp, archive)
	if err != nil {
		return fmt.Errorf("store %s: %w", archive, err)
	}
	stale, err := filepath.Glob(filepath.Join(cacheDir, "images-*.tar"))
	if err != nil {
		return fmt.Errorf("list old archives: %w", err)
	}
	for _, path := range stale {
		if path != archive {
			_ = os.Remove(path) // Only disk space is lost if this fails.
		}
	}
	return nil
}

// buildBaseImages builds the images in parallel in the temporary podman storage.
func buildBaseImages(images map[string]string) error {
	errs := make(chan error, len(images))
	for name, containerfile := range images {
		go func() {
			dir, err := os.MkdirTemp("", "e2e-base-")
			if err != nil {
				errs <- fmt.Errorf("build context for %s: %w", name, err)
				return
			}
			defer func() {
				_ = os.RemoveAll(dir) // Temporary build context.
			}()
			err = os.WriteFile(filepath.Join(dir, "Containerfile"), []byte(containerfile), 0o600)
			if err != nil {
				errs <- fmt.Errorf("write Containerfile for %s: %w", name, err)
				return
			}
			out, err := exec.Command("podman", "build", "-q", "-t", name, dir).CombinedOutput()
			if err != nil {
				errs <- fmt.Errorf("build %s: %w: %s", name, err, out)
				return
			}
			errs <- nil
		}()
	}
	var all []error
	for range images {
		all = append(all, <-errs)
	}
	return errors.Join(all...)
}

// isolateHome points HOME and the XDG directories to home.
func isolateHome(home string) error {
	dirs := map[string]string{
		"XDG_DATA_HOME":   filepath.Join(home, ".local", "share"),
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_CACHE_HOME":  filepath.Join(home, ".cache"),
		"XDG_RUNTIME_DIR": filepath.Join(home, "run"),
	}
	for key, dir := range dirs {
		err := os.MkdirAll(dir, 0o700)
		if err != nil {
			return fmt.Errorf("create %s: %w", dir, err)
		}
		err = os.Setenv(key, dir)
		if err != nil {
			return fmt.Errorf("set %s: %w", key, err)
		}
	}

	err := os.Setenv("HOME", home)
	if err != nil {
		return fmt.Errorf("set HOME: %w", err)
	}

	// Own global git config: keeps the config of the user away and provides the identity,
	// which kastl copies into the VM repository (so commits in the VM work without -c).
	gitConfig := filepath.Join(home, ".gitconfig")
	err = os.WriteFile(gitConfig, []byte(fmt.Sprintf("[user]\n\tname = %s\n\temail = %s\n", gitUserName, gitUserEmail)), 0o600)
	if err != nil {
		return fmt.Errorf("write %s: %w", gitConfig, err)
	}
	for key, value := range map[string]string{
		"GIT_CONFIG_GLOBAL":   gitConfig,
		"GIT_CONFIG_NOSYSTEM": "1",
		// Shorter daemon timers, so steps do not wait for the defaults (30s power off of a
		// guest that ignores the power button, 60s clock sync). A clean shutdown takes about
		// 2s, so 10s still lets every regular stop finish gracefully.
		"KASTL_GUEST_SHUTDOWN_TIMEOUT": "10s",
		"KASTL_CLOCK_SYNC_INTERVAL":    "5s",
	} {
		err = os.Setenv(key, value)
		if err != nil {
			return fmt.Errorf("set %s: %w", key, err)
		}
	}

	// LFS filters for the LFS tests.
	out, err := exec.Command("git", "lfs", "install", "--skip-repo").CombinedOutput()
	if err != nil {
		return fmt.Errorf("git lfs install: %w: %s", err, out)
	}
	return nil
}

// removeHome deletes the temporary home. The rootless podman storage contains files owned
// by subordinate IDs and overlay mounts in podman's user namespace, so it is removed with
// 'podman system reset', which also stops the pause process of this runtime directory.
func removeHome(home string) error {
	_, err := os.Stat(filepath.Join(home, ".local", "share", "containers"))
	if err == nil {
		out, err := exec.Command("podman", "system", "reset", "--force").CombinedOutput()
		if err != nil {
			return fmt.Errorf("reset podman storage: %w: %s", err, out)
		}
	}

	err = os.RemoveAll(home)
	if err != nil {
		return fmt.Errorf("remove %s: %w", home, err)
	}
	return nil
}

// kastlBinary returns the absolute path of the kastl binary under test.
func kastlBinary(t *testing.T) string {
	t.Helper()

	path := os.Getenv(envBinary)
	if path == "" {
		path = filepath.Join("..", "bin", "kastl")
	}
	abs, err := filepath.Abs(path)
	require.NoError(t, err)

	_, err = os.Stat(abs)
	if err != nil {
		t.Fatalf("kastl binary %s: %v (run 'task build' or set %s)", abs, err, envBinary)
	}
	return abs
}

// requireHost fails the test if a host prerequisite of kastl is missing. The e2e tag is an
// explicit opt-in, so a missing prerequisite is an error, not a reason to skip.
func requireHost(t *testing.T) {
	t.Helper()

	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	require.NoError(t, err, "/dev/kvm must be usable")
	require.NoError(t, f.Close())

	for _, command := range []string{"podman", "mkfs.ext4", "ssh", "git", "passt", "unshare"} {
		_, err := exec.LookPath(command)
		require.NoError(t, err, "missing host prerequisite %s", command)
	}
}

// project is a git repository with a kastl config, the workspace of one test VM.
type project struct {
	t   *testing.T
	bin string
	// Dir is the project folder on the host.
	Dir string
	// Name is the VM name from the config.
	Name string
	// ID is the VM ID: Name, or Name-2, … for further workspaces with the same name.
	ID string
	// Env is added to the environment of every kastl command of the project (host-only test
	// switches such as gpu.BundleWithoutGPUEnv).
	Env []string
}

// newProject creates a git repository named name with config as .kastl/config.yaml,
// containerfile as .kastl/Containerfile and an initial commit. The VM is destroyed when the
// test ends.
func newProject(t *testing.T, name, containerfile, config string) *project {
	t.Helper()
	requireHost(t)

	p := &project{
		t:    t,
		bin:  kastlBinary(t),
		Dir:  filepath.Join(t.TempDir(), name),
		Name: name,
		ID:   name,
	}

	p.WriteFile(".kastl/config.yaml", "name: "+name+"\n"+config)
	p.WriteFile(".kastl/Containerfile", containerfile)
	p.WriteFile("README.md", "# "+name+"\n")
	p.WriteFile(".gitignore", "bin/\n")
	p.Git("init", "-q", "-b", "main")
	p.Git("add", "-A")
	p.Git("commit", "-q", "-m", "Initial commit")

	t.Cleanup(p.cleanup)
	return p
}

// cloneProject clones the repository of src into a new project folder with the same
// directory name. The clone uses the same VM name and therefore gets the VM ID id.
func cloneProject(t *testing.T, src *project, id string) *project {
	t.Helper()

	p := &project{
		t:    t,
		bin:  src.bin,
		Dir:  filepath.Join(t.TempDir(), src.Name),
		Name: src.Name,
		ID:   id,
	}
	out, err := exec.Command("git", "clone", "-q", src.Dir, p.Dir).CombinedOutput()
	require.NoError(t, err, "git clone: %s", out)

	t.Cleanup(p.cleanup)
	return p
}

// cleanup destroys the VM and logs its console and daemon logs if the test failed.
func (p *project) cleanup() {
	if p.t.Failed() {
		p.logFile("daemon log", filepath.Join(p.RuntimeDir(), "daemon.log"))
		p.logFile("console log", filepath.Join(p.RuntimeDir(), "console.log"))
	}
	if os.Getenv(envKeep) == "1" {
		return
	}
	_, err := os.Stat(p.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return // Removed by the test, e.g. to prune the VM.
	}
	_, err = p.run(commandTimeout, "destroy", "--force")
	if err != nil {
		p.t.Errorf("destroy VM in cleanup: %v", err)
	}
}

// DataDir returns the persistent host directory of the VM (disks, keys).
func (p *project) DataDir() string {
	return filepath.Join(os.Getenv("XDG_DATA_HOME"), "kastl", "vms", p.ID)
}

// RuntimeDir returns the volatile host directory of the VM (sockets, PID files, logs).
func (p *project) RuntimeDir() string {
	return filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "kastl", p.ID)
}

// OverridePath returns the path of the local override of the VM.
func (p *project) OverridePath() string {
	return filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "kastl", "vms", p.ID+".yaml")
}

// logFile writes the tail of a log file to the test log.
func (p *project) logFile(title, path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		p.t.Logf("%s: %v", title, err)
		return
	}
	const maxTail = 16 << 10
	if len(data) > maxTail {
		data = data[len(data)-maxTail:]
	}
	p.t.Logf("%s (%s):\n%s", title, path, data)
}

// Path returns the absolute host path of a project relative path.
func (p *project) Path(rel string) string {
	return filepath.Join(p.Dir, filepath.FromSlash(rel))
}

// WriteFile writes content to a project relative path, creating parent directories.
func (p *project) WriteFile(rel, content string) {
	p.t.Helper()
	path := p.Path(rel)
	require.NoError(p.t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(p.t, os.WriteFile(path, []byte(content), 0o644))
}

// ReadFile returns the content of a project relative path.
func (p *project) ReadFile(rel string) string {
	p.t.Helper()
	data, err := os.ReadFile(p.Path(rel))
	require.NoError(p.t, err)
	return string(data)
}

// Git runs git in the host repository and returns the trimmed output.
func (p *project) Git(args ...string) string {
	p.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = p.Dir
	out, err := cmd.CombinedOutput()
	require.NoError(p.t, err, "git %s: %s", strings.Join(args, " "), out)
	return strings.TrimSpace(string(out))
}

// Kastl runs kastl in the project folder, fails the test on error and returns the output.
func (p *project) Kastl(args ...string) string {
	p.t.Helper()
	out, err := p.run(commandTimeout, args...)
	require.NoError(p.t, err)
	return out
}

// KastlErr runs kastl in the project folder and returns the output and the error.
func (p *project) KastlErr(args ...string) (string, error) {
	p.t.Helper()
	return p.run(commandTimeout, args...)
}

// Start runs 'kastl start' with the longer timeout of a first image build.
func (p *project) Start(args ...string) string {
	p.t.Helper()
	out, err := p.run(startTimeout, append([]string{"start"}, args...)...)
	require.NoError(p.t, err)
	return out
}

// Exec runs a shell script in the VM repository and returns the trimmed output.
func (p *project) Exec(script string) string {
	p.t.Helper()
	out, err := p.ExecErr(script)
	require.NoError(p.t, err)
	return strings.TrimSpace(out)
}

// ExecErr runs a shell script in the VM repository and returns the output and the error.
func (p *project) ExecErr(script string) (string, error) {
	p.t.Helper()
	return p.run(commandTimeout, "exec", "--", "sh", "-c", script)
}

// KastlIn runs kastl in dir instead of the project folder and fails the test on error.
func (p *project) KastlIn(dir string, args ...string) string {
	p.t.Helper()
	out, err := p.runIn(dir, commandTimeout, args...)
	require.NoError(p.t, err)
	return out
}

// run executes the kastl binary with args in the project folder.
func (p *project) run(timeout time.Duration, args ...string) (string, error) {
	p.t.Helper()
	return p.runIn(p.Dir, timeout, args...)
}

// runIn executes the kastl binary with args in dir. stdin is empty, so kastl never waits for
// input; the combined output is logged.
func (p *project) runIn(dir string, timeout time.Duration, args ...string) (string, error) {
	p.t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	var output bytes.Buffer
	cmd := exec.CommandContext(ctx, p.bin, args...)
	if len(p.Env) > 0 {
		cmd.Env = append(os.Environ(), p.Env...)
	}
	cmd.Dir = dir
	cmd.Stdin = nil
	cmd.Stdout = &output
	cmd.Stderr = &output
	// The daemon outlives kastl; do not wait for it holding the output pipes open.
	cmd.WaitDelay = 5 * time.Second

	start := time.Now()
	err := cmd.Run()
	p.t.Logf("$ kastl %s  (%s)\n%s", strings.Join(args, " "), time.Since(start).Round(time.Millisecond), output.String())
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return output.String(), fmt.Errorf("kastl %s: timed out after %s", strings.Join(args, " "), timeout)
	}
	if err != nil {
		return output.String(), fmt.Errorf("kastl %s: %w\n%s", strings.Join(args, " "), err, output.String())
	}
	return output.String(), nil
}

// VMMAPI sends a request to the cloud-hypervisor API of the VM, e.g. PUT vm.pause.
func (p *project) VMMAPI(method, endpoint string) {
	p.t.Helper()
	client := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", filepath.Join(p.RuntimeDir(), "ch.sock"))
		}},
	}
	req, err := http.NewRequest(method, "http://localhost/api/v1/"+endpoint, nil)
	require.NoError(p.t, err)
	resp, err := client.Do(req)
	require.NoError(p.t, err, "cloud-hypervisor %s", endpoint)
	body, _ := io.ReadAll(resp.Body) // Only for the error message.
	_ = resp.Body.Close()            // Fully read.
	require.Less(p.t, resp.StatusCode, 300, "cloud-hypervisor %s: %s %s", endpoint, resp.Status, body)
}

// VMMRSS returns the resident memory of the VM's cloud-hypervisor process in bytes.
func (p *project) VMMRSS() int64 {
	p.t.Helper()
	pid := readPID(p.t, filepath.Join(p.RuntimeDir(), "vmm.pid"))
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	require.NoError(p.t, err)
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] == "VmRSS:" {
			kib, err := strconv.ParseInt(fields[1], 10, 64)
			require.NoError(p.t, err)
			return kib << 10
		}
	}
	p.t.Fatalf("no VmRSS for cloud-hypervisor %d", pid)
	return 0
}

// AllocatedBytes returns the space a (sparse) file occupies on the host disk.
func AllocatedBytes(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	stat, ok := info.Sys().(*syscall.Stat_t)
	require.True(t, ok)
	return stat.Blocks * 512
}

// freePort returns a currently unused TCP port on 127.0.0.1.
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	return port
}

// freePortRange returns the first of count consecutive ports that are free on 127.0.0.1.
func freePortRange(t *testing.T, count int) int {
	t.Helper()
	for range 100 {
		first := freePort(t)
		if first+count-1 > 65535 {
			continue
		}
		listeners := make([]net.Listener, 0, count)
		for port := first; port < first+count; port++ {
			ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
			if err != nil {
				break
			}
			listeners = append(listeners, ln)
		}
		for _, ln := range listeners {
			require.NoError(t, ln.Close())
		}
		if len(listeners) == count {
			return first
		}
	}
	t.Fatalf("no %d consecutive free ports found", count)
	return 0
}

// fileUID returns the owner of a file.
func fileUID(t *testing.T, info os.FileInfo) int {
	t.Helper()
	stat, ok := info.Sys().(*syscall.Stat_t)
	require.True(t, ok, "no syscall.Stat_t for %s", info.Name())
	return int(stat.Uid)
}
