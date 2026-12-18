//go:build e2e

package tests

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kastl-dev/kastl/internal/netfilter"
)

// lfsContent is the content of the LFS file committed on the host.
const lfsContent = "lfs content from the host\n"

// step is one step of a VM test; the steps of a VM run in order.
type step struct {
	name string
	run  func(t *testing.T, p *project)
}

// runSteps runs the steps as subtests in order and stops at the first failure: later
// steps depend on the state the earlier ones left.
func runSteps(t *testing.T, p *project, steps []step) {
	t.Helper()
	for _, s := range steps {
		ok := t.Run(s.name, func(t *testing.T) {
			// Helpers of the project report to the subtest.
			p.t = t
			s.run(t, p)
		})
		p.t = t
		if !ok {
			t.FailNow()
		}
	}
}

// TestVMLifecycle boots a second VM for the lifecycle: stop/start, disk repair, local
// override and restart, memory reclaim, the power button and destroy. It runs in parallel
// to TestVM, whose daily workflow it would otherwise prolong by about a minute. The VM
// tests are balanced to take about as long as each other.
func TestVMLifecycle(t *testing.T) {
	t.Parallel()
	p := newProject(t, "e2e-life", minimalContainerfile, `
vm:
  cpus: 2
  memory: 1G
  rootDisk: 4G
  dataDisk: 4G
network:
  internet: false
env:
  E2E_ENV: from-config
`)
	runSteps(t, p, []step{
		{"start", testStart},
		{"proxy", testProxy},
		{"stopStart", testStopStart},
		{"proxyNewKey", testProxyNewKey},
		{"otherVMBranch", testOtherVMBranch},
		{"fsckRepair", testFsckRepair},
		{"overrideRestart", testOverrideRestart},
		{"restartRebuildFails", testRestartRebuildFails},
		{"restartRebuildCancel", testRestartRebuildCancel},
		{"imageHomeChanged", testImageHomeChanged},
		{"memoryReclaim", testMemoryReclaim},
		{"powerButton", testPowerButton},
		{"destroy", testDestroy},
	})
}

// TestVM boots a VM with internet, mounts, a forwarded port, LFS and nested
// virtualization and walks through the daily workflow: repository copy, exec, guest
// system setup, network, mounts, fetch/merge, push, fstrim and clock sync. The steps depend
// on each other and run in order; the first failure stops the test.
func TestVM(t *testing.T) {
	t.Parallel()                     // Own VM, project and ports; the VM tests run side by side.
	guestPort := freePortRange(t, 2) // Forwarded as a range of two ports.
	p := newProject(t, "e2e-vm", minimalContainerfile, fmt.Sprintf(`
vm:
  cpus: 2
  memory: 1G
  rootDisk: 4G
  dataDisk: 4G
  nested: true
network:
  internet: true
  forwardPorts: ["%d-%d"]
env:
  E2E_ENV: from-config
mounts:
  - source: bin
    target: bin
    readonly: false
  - source: out dir
    target: out dir
    readonly: false
  - source: data
    target: /srv/data
run:
  onCreate: echo created > .oncreate
  onStart: date > .onstart
`, guestPort, guestPort+1))

	// Content for the read-only mount and an LFS file, both in place before the first start.
	p.WriteFile(".gitignore", "bin/\ndata/\nout dir/\n.oncreate\n.onstart\n")
	// A mount point whose name the guest mount table escapes (\040).
	p.WriteFile("out dir/host.txt", "kept\n")
	p.WriteFile("data/ro.txt", "read-only\n")
	p.Git("lfs", "track", "*.bin")
	p.WriteFile("assets/blob.bin", lfsContent)
	p.Git("add", "-A")
	p.Git("commit", "-q", "-m", "Add LFS file")

	runSteps(t, p, []step{
		{"start", testStart},
		{"status", testStatus},
		{"list", testList},
		{"vmFlag", testVMFlag},
		{"exec", testExec},
		{"runHooks", testRunHooks},
		{"finishStart", testFinishStart},
		{"guestSystem", testGuestSystem},
		{"zram", testZram},
		{"nestedKVM", testNestedKVM},
		{"internet", testInternet},
		{"hostLoopbackBlocked", testHostLoopbackBlocked},
		{"privateNetworkBlocked", testPrivateNetworkBlocked},
		{"hostRoutesUpdate", testHostRoutesUpdate},
		{"forwardPort", func(t *testing.T, p *project) { testForwardPort(t, p, guestPort) }},
		{"mount", testMount},
		{"readonlyMount", testReadonlyMount},
		{"mountWatch", testMountWatch},
		{"mountGitGuard", testMountGitGuard},
		{"gitIdentity", testGitIdentity},
		{"noPushFromVM", testNoPushFromVM},
		{"lfsCheckout", testLFSCheckout},
		{"fetchMerge", testFetchMerge},
		{"lfsFetchMerge", testLFSFetchMerge},
		{"push", testPush},
		{"pushDiverged", testPushDiverged},
		{"pushForce", testPushForce},
		{"backups", testBackups},
		{"sshConfig", testSSHConfig},
		{"fstrim", testFstrim},
		{"clockResync", testClockResync},
		{"helperCrash", testHelperCrash},
		{"allowPrivate", testAllowPrivate},
	})
}

// testStart builds the image, boots the VM and copies the repository.
func testStart(t *testing.T, p *project) {
	out := p.Start()
	assert.Contains(t, out, fmt.Sprintf("VM %q is running.", p.ID))
	assert.NotContains(t, out, "warning: vm.nested")

	// A second start is a no-op.
	out = p.Kastl("start")
	assert.Contains(t, out, "already running")
}

// testStatus checks the status of the running VM.
func testStatus(t *testing.T, p *project) {
	out := p.Kastl("status")
	assert.Contains(t, out, "State:     running")
	assert.Contains(t, out, "Internet:  enabled")
	assert.Contains(t, out, "Mount:     bin -> ")
	assert.Contains(t, out, "Mount:     data -> /srv/data (ro)")
	assert.Contains(t, out, "Repo:      ")
	// systemd user unit or detached process, depending on the host (no systemd in the kastl VM).
	assert.Regexp(t, `Unit:      (kastl-vm-`+p.ID+`\.service|none) `, out)
}

// testList checks that the VM appears in the overview of all VMs.
func testList(t *testing.T, p *project) {
	out := p.Kastl("list")
	assert.Regexp(t, regexp.MustCompile(`(?m)^`+regexp.QuoteMeta(p.ID)+`\s+running\s`), out)
}

// testVMFlag runs commands outside the project, selecting the VM with --vm/-v (before or
// after the command).
func testVMFlag(t *testing.T, p *project) {
	elsewhere := t.TempDir()

	assert.Contains(t, p.KastlIn(elsewhere, "--vm", p.ID, "status"), "VM:        "+p.ID+"\n")
	assert.Contains(t, p.KastlIn(elsewhere, "status", "--vm", p.ID), "State:     running")
	assert.Equal(t, p.ID, strings.TrimSpace(p.KastlIn(elsewhere, "exec", "-v", p.ID, "--", "hostname")))
	assert.Contains(t, p.KastlIn(elsewhere, "--vm="+p.ID, "ssh-config"), "Host kastl-"+p.ID)

	// Without --vm outside a project, and for an unknown VM, the error is clear.
	out, err := p.runIn(elsewhere, commandTimeout, "status")
	require.Error(t, err)
	assert.Contains(t, out, "--vm")
	out, err = p.runIn(elsewhere, commandTimeout, "--vm", "no-such-vm", "status")
	require.Error(t, err)
	assert.Contains(t, out, `VM "no-such-vm" not found`)
}

// testExec runs commands in the guest repository.
func testExec(t *testing.T, p *project) {
	assert.Equal(t, strings.TrimSpace(p.ReadFile("README.md")), p.Exec("cat README.md"))
	assert.Equal(t, "dev", p.Exec("id -un"))
	assert.Equal(t, p.ID, p.Exec("hostname"))
	assert.Equal(t, p.Git("rev-parse", "HEAD"), p.Exec("git rev-parse HEAD"))
	assert.Equal(t, "2", p.Exec("nproc"))

	// Remote failures are reported with the exit status.
	_, err := p.ExecErr("exit 7")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "status 7")
}

// testRunHooks checks run.onCreate and run.onStart.
func testRunHooks(t *testing.T, p *project) {
	assert.Equal(t, "created", p.Exec("cat .oncreate"))
	assert.NotEmpty(t, p.Exec("cat .onstart"))
}

// testFinishStart checks that 'kastl start' completes the setup of a running VM whose start
// was interrupted after the boot (Ctrl-C, cancelled in 'kastl ui'), simulated by removing
// the record of the finished start.
func testFinishStart(t *testing.T, p *project) {
	p.Exec("rm .onstart")
	require.NoError(t, os.Remove(filepath.Join(p.RuntimeDir(), "setup.done")))

	out := p.Kastl("start")
	assert.Contains(t, out, "its start did not finish; completing the setup")
	assert.Contains(t, out, fmt.Sprintf("VM %q is running.", p.ID))
	assert.NotEmpty(t, p.Exec("cat .onstart"), "run.onStart ran again")

	out = p.Kastl("start")
	assert.Contains(t, out, "already running")
}

// testGuestSystem checks what the agent sets up in place of systemd: file ownership from
// the image, limits, the runtime directory, machine ID, clock and the session environment.
func testGuestSystem(t *testing.T, p *project) {
	// UIDs/GIDs of the image survive the root disk build.
	assert.Equal(t, "0:0 0:0", p.Exec("echo $(stat -c %u:%g /usr/bin/git /etc/passwd)"))
	assert.Equal(t, "1000:1000", p.Exec("stat -c %u:%g $HOME"))

	assert.Equal(t, "1024 524288", p.Exec("echo $(ulimit -Sn) $(ulimit -Hn)"), "the usual limit in sessions")
	// The agent itself runs with (about) the hard limit: two descriptors per forwarded
	// connection. The Go runtime raises its soft limit itself, to just below the hard limit.
	agentLimit, err := strconv.Atoi(p.Exec(`awk '/^Max open files/ {print $4}' /proc/1/limits`))
	require.NoError(t, err)
	assert.Greater(t, agentLimit, 500000, "the agent keeps the raised limit, children get 1024")
	assert.Equal(t, "/run/user/1000 1000 700", p.Exec(`echo "$XDG_RUNTIME_DIR $(stat -c '%u %a' "$XDG_RUNTIME_DIR")"`))
	assert.Regexp(t, `^[0-9a-f]{32}$`, p.Exec("cat /etc/machine-id"))

	assert.Equal(t, "from-config", p.Exec("echo $E2E_ENV"))
	assert.Equal(t, "C.UTF-8", p.Exec("echo $LANG"))

	// The daemon sets the guest clock.
	guestTime, err := strconv.ParseInt(p.Exec("date +%s"), 10, 64)
	require.NoError(t, err)
	assert.InDelta(t, time.Now().Unix(), guestTime, 5)
}

// testZram checks the compressed swap set up by the agent: zram0 (zstd) holds half the
// guest memory, and memory beyond a cgroup's limit is swapped there instead of failing.
func testZram(t *testing.T, p *project) {
	assert.Equal(t, "zstd", p.Exec(`sed -n 's/.*\[\(.*\)\].*/\1/p' /sys/block/zram0/comp_algorithm`))
	assert.Equal(t, "100", p.Exec("cat /proc/sys/vm/swappiness"))

	swapKiB, err := strconv.ParseInt(p.Exec(`awk '$1 == "/dev/zram0" {print $3}' /proc/swaps`), 10, 64)
	require.NoError(t, err, "zram0 is not an active swap area")
	memKiB, err := strconv.ParseInt(p.Exec(`awk '/^MemTotal:/ {print $2}' /proc/meminfo`), 10, 64)
	require.NoError(t, err)
	assert.InDelta(t, memKiB/2, swapKiB, 64, "zram size is half the memory (minus the header page)")

	// tmpfs pages charged to a cgroup with memory.high at 32 MiB: the kernel reclaims the
	// overage by swapping. (memory.high instead of memory.max: under a hard limit, fast tmpfs
	// writes can outrun reclaim and end in the memcg OOM killer, swap or not.)
	usedKiB, err := strconv.ParseInt(p.Exec(`sudo sh -c '
set -e
cg=/sys/fs/cgroup/e2e-zram
dir=/tmp/e2e-zram
mkdir $cg $dir
echo 32M > $cg/memory.high
mount -t tmpfs -o size=256M tmpfs $dir
sh -c "echo \$\$ > $cg/cgroup.procs && yes zram-e2e | head -c 100663296 > $dir/fill"
awk "\$1 == \"/dev/zram0\" {print \$4}" /proc/swaps
umount $dir
rmdir $cg $dir
'`), 10, 64)
	require.NoError(t, err)
	t.Logf("zram: %d MiB swap, %d MiB used under pressure", swapKiB>>10, usedKiB>>10)
	assert.GreaterOrEqual(t, usedKiB, int64(48<<10), "memory over memory.high was not swapped to zram")
}

// testNestedKVM checks that vm.nested exposes a usable /dev/kvm to the login user.
func testNestedKVM(t *testing.T, p *project) {
	p.Exec("test -c /dev/kvm && test -r /dev/kvm && test -w /dev/kvm")
	assert.Regexp(t, `\b(svm|vmx)\b`, p.Exec("grep -m1 -oE '\\b(svm|vmx)\\b' /proc/cpuinfo"))
}

// testInternet checks outbound connectivity and DNS through passt.
func testInternet(t *testing.T, p *project) {
	p.Exec("nslookup dl-cdn.alpinelinux.org >/dev/null")
	p.Exec("wget -q -T 20 -O /dev/null http://dl-cdn.alpinelinux.org/alpine/")
}

// testHostLoopbackBlocked checks that the guest cannot reach services on the host
// loopback through the gateway address (passt --no-map-gw).
func testHostLoopbackBlocked(t *testing.T, p *project) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "host loopback")
	})}
	go func() { _ = server.Serve(ln) }() // Returns when closed below.
	defer server.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	gateway := p.Exec("ip route | awk '/^default/ {print $3}'")
	require.NotEmpty(t, gateway, "guest has no default route")

	for _, addr := range []string{gateway, "10.0.2.2"} {
		// 1s is plenty: a reachable server answers within milliseconds, a blocked one never.
		out, err := p.ExecErr(fmt.Sprintf("wget -q -T 1 -O - http://%s:%d/", addr, port))
		assert.Error(t, err, "host loopback reachable via %s", addr)
		assert.NotContains(t, out, "host loopback")
	}
}

// testPrivateNetworkBlocked checks that the guest cannot reach private networks (LAN, VPN
// such as NetBird, link-local metadata services) through passt: the passt namespace
// rejects them at once, while the internet stays reachable (testInternet).
func testPrivateNetworkBlocked(t *testing.T, p *project) {
	for _, addr := range []string{"192.168.1.1", "100.64.0.1", "10.1.2.3", "172.16.0.1", "169.254.169.254"} {
		start := time.Now()
		out, err := p.ExecErr(fmt.Sprintf("wget -q -T 5 -O - http://%s/ 2>&1", addr))
		require.Error(t, err, "%s reachable", addr)
		assert.Contains(t, out, "Connection refused", addr)
		assert.Less(t, time.Since(start), 3*time.Second, "%s is rejected at once, not after a timeout", addr)
	}
}

// testHostRoutesUpdate replaces the blocked host routes of the running passt sandbox through
// its control socket, as the daemon does when the routes of the host change (a VPN
// connects): the guest is rejected at once afterwards, and reaches the network again when
// the block is lifted. The host routes themselves cannot change in the test (no root).
func testHostRoutesUpdate(t *testing.T, p *project) {
	socket := filepath.Join(p.RuntimeDir(), "netfilter.sock")
	// An internet address the guest reaches (its own DNS answer, a CDN may answer differently
	// elsewhere); refused is what the block makes of it.
	ip := p.Exec("nslookup dl-cdn.alpinelinux.org | awk '/^Address/ && $NF !~ /:/ && $NF != \"10.0.2.3\" {a = $NF} END {print a}'")
	addr, err := netip.ParseAddr(ip)
	require.NoError(t, err, "guest DNS answer %q", ip)
	target := fmt.Sprintf("wget -q -T 5 -O /dev/null --header 'Host: dl-cdn.alpinelinux.org' http://%s/alpine/ 2>&1", addr)
	out, err := p.ExecErr(target)
	require.NoError(t, err, "reachable before the update: %s", out)

	ctx := context.Background()
	require.NoError(t, netfilter.SendUpdate(ctx, socket, []netip.Prefix{netip.PrefixFrom(addr, 32)}))
	start := time.Now()
	out, err = p.ExecErr(target)
	require.Error(t, err)
	assert.Contains(t, out, "Connection refused", "blocked by the updated filter")
	assert.Less(t, time.Since(start), 2*time.Second)

	require.NoError(t, netfilter.SendUpdate(ctx, socket, nil))
	out, err = p.ExecErr(target)
	require.NoError(t, err, "reachable again after the update: %s", out)
}

// testForwardPort serves HTTP in the guest on both ports of the forwarded range and fetches
// it through each of them.
func testForwardPort(t *testing.T, p *project, firstPort int) {
	assert.Contains(t, p.Kastl("status"),
		fmt.Sprintf("Forward:   127.0.0.1:%d-%d -> guest:%d-%d", firstPort, firstPort+1, firstPort, firstPort+1))
	p.Exec("mkdir -p /tmp/www && echo forwarded > /tmp/www/index.html")
	for _, port := range []int{firstPort, firstPort + 1} {
		p.Exec(fmt.Sprintf("httpd -p %d -h /tmp/www", port))
		getForwarded(t, port)
	}
}

// getForwarded fetches the guest's index.html through a forwarded host port.
func getForwarded(t *testing.T, port int) {
	t.Helper()
	url := fmt.Sprintf("http://127.0.0.1:%d/index.html", port)
	var body string
	require.Eventually(t, func() bool {
		resp, err := http.Get(url)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK {
			return false
		}
		body = string(data)
		return true
	}, 30*time.Second, 500*time.Millisecond, "GET %s", url)
	assert.Equal(t, "forwarded\n", body)
}

// testMount checks both directions of the writable virtiofs mount and the ownership
// mapping between the host user and the guest login user.
func testMount(t *testing.T, p *project) {
	p.Exec("echo from-guest > bin/guest.txt")
	assert.Equal(t, "from-guest\n", p.ReadFile("bin/guest.txt"))

	p.WriteFile("bin/host.txt", "from-host\n")
	assert.Equal(t, "from-host", p.Exec("cat bin/host.txt"))

	// Guest files belong to the host user, host files to the guest login user.
	info, err := os.Stat(p.Path("bin/guest.txt"))
	require.NoError(t, err)
	assert.Equal(t, os.Getuid(), fileUID(t, info))
	assert.Equal(t, "1000:1000", p.Exec("stat -c %u:%g bin/host.txt"))
}

// testReadonlyMount checks that the guest can read but not write a read-only mount.
func testReadonlyMount(t *testing.T, p *project) {
	assert.Equal(t, "read-only", p.Exec("cat /srv/data/ro.txt"))

	_, err := p.ExecErr("touch /srv/data/new.txt")
	assert.Error(t, err)
	_, err = p.ExecErr("echo changed > /srv/data/ro.txt")
	assert.Error(t, err)
	assert.Equal(t, "read-only\n", p.ReadFile("data/ro.txt"))
}

// testMountWatch checks that host changes in a mount reach file watchers in the guest.
// virtiofs does not report them itself; the daemon forwards them to the agent.
func testMountWatch(t *testing.T, p *project) {
	p.Exec("setsid inotifyd - bin >/tmp/inotify.log 2>&1 </dev/null &")
	// inotifyd starts asynchronously; give it a moment to add its watch.
	time.Sleep(500 * time.Millisecond)

	p.WriteFile("bin/watched.txt", "watch me\n")
	require.Eventually(t, func() bool {
		out, err := p.ExecErr("cat /tmp/inotify.log")
		return err == nil && strings.Contains(out, "watched.txt")
	}, 15*time.Second, 500*time.Millisecond, "guest watcher saw no event for a host change")

	p.Exec("pkill inotifyd || true")
}

// testGitIdentity checks that the git identity of the host is set in the VM repository.
func testGitIdentity(t *testing.T, p *project) {
	assert.Equal(t, gitUserName, p.Exec("git config user.name"))
	assert.Equal(t, gitUserEmail, p.Exec("git config user.email"))
}

// testNoPushFromVM checks that git push in the VM repository explains how commits leave
// the VM (origin remote with kastl's remote helper), and that the host fetch is unaffected.
func testNoPushFromVM(t *testing.T, p *project) {
	assert.Equal(t, "kastl-vm::no-push-from-the-vm-use-kastl-merge-on-the-host", p.Exec("git remote get-url origin"))
	for _, script := range []string{"git push", "git pull"} {
		out, err := p.ExecErr(script)
		require.Error(t, err, script)
		assert.Contains(t, out, "nothing is pushed or fetched from here", script)
		assert.Contains(t, out, "kastl merge", script)
	}
}

// testLFSCheckout checks that LFS files of the host are checked out in the VM, not as
// pointer files.
func testLFSCheckout(t *testing.T, p *project) {
	assert.Equal(t, strings.TrimSpace(lfsContent), p.Exec("cat assets/blob.bin"))
	assert.Contains(t, p.Exec("git lfs ls-files"), "assets/blob.bin")
}

// testFetchMerge commits in the VM and merges the commit into the host repository.
func testFetchMerge(t *testing.T, p *project) {
	p.Exec("echo vm-change > vm.txt && git add vm.txt && git commit -q -m 'Commit from the VM'")
	vmHead := p.Exec("git rev-parse HEAD")

	out := p.Kastl("fetch")
	assert.Contains(t, out, "Commit from the VM")
	assert.Equal(t, vmHead, p.Git("rev-parse", "refs/remotes/vm/main"))

	out = p.Kastl("log")
	assert.Contains(t, out, "Commit from the VM")

	out = p.Kastl("diff", "--stat")
	assert.Contains(t, out, "vm.txt")

	// Terminal sequences from the VM (here OSC 52, clipboard write) are neutralized even
	// without a pager.
	p.Exec(`printf 'osc \033]52;c;ZXZpbA==\007\n' > osc.txt && git add osc.txt && ` +
		`git commit -q -m "$(printf 'Hostile \033]52;c;ZXZpbA==\007 subject')"`)
	vmHead = p.Exec("git rev-parse HEAD")
	p.Kastl("fetch")
	for _, args := range [][]string{{"log"}, {"diff"}} {
		out = p.Kastl(args...)
		assert.NotContains(t, out, "\x1b", "kastl %v", args)
		assert.Contains(t, out, "␛]52;c;ZXZpbA==␇", "kastl %v", args)
	}

	p.Kastl("merge", "-y")
	assert.Equal(t, vmHead, p.Git("rev-parse", "HEAD"))
	assert.Equal(t, "vm-change\n", p.ReadFile("vm.txt"))
	assert.Equal(t, gitUserName, p.Git("log", "-1", "--format=%an"))
}

// testLFSFetchMerge commits an LFS file twice in the VM and checks that merging it on the
// host checks out the real file, and that the host has the LFS objects of both commits
// (a later push of the merged commits to another server uploads both).
func testLFSFetchMerge(t *testing.T, p *project) {
	p.Exec("echo 'intermediate lfs content from the VM' > assets/vm.bin && git add assets/vm.bin && " +
		"git commit -q -m 'Add LFS file in the VM' && " +
		"echo 'lfs content from the VM' > assets/vm.bin && git commit -q -a -m 'Change LFS file in the VM'")
	assert.Contains(t, p.Exec("git lfs ls-files"), "assets/vm.bin")

	p.Kastl("fetch")
	p.Kastl("merge", "-y")
	assert.Equal(t, "lfs content from the VM\n", p.ReadFile("assets/vm.bin"))
	assert.Contains(t, p.Git("lfs", "ls-files"), "assets/vm.bin")
	for _, content := range []string{"intermediate lfs content from the VM\n", "lfs content from the VM\n"} {
		sum := sha256.Sum256([]byte(content))
		oid := hex.EncodeToString(sum[:])
		assert.FileExists(t, p.Path(filepath.Join(".git", "lfs", "objects", oid[0:2], oid[2:4], oid)),
			"LFS object of %q on the host", content)
	}
}

// testPush commits on the host and pushes the commit, including a new LFS object, into
// the VM.
func testPush(t *testing.T, p *project) {
	p.WriteFile("host.txt", "host-change\n")
	p.WriteFile("assets/host.bin", "lfs content pushed from the host\n")
	p.Git("add", "host.txt", "assets/host.bin")
	p.Git("commit", "-q", "-m", "Commit from the host")

	p.Kastl("push")
	assert.Equal(t, p.Git("rev-parse", "HEAD"), p.Exec("git rev-parse HEAD"))
	assert.Equal(t, "host-change", p.Exec("cat host.txt"))
	assert.Equal(t, "lfs content pushed from the host", p.Exec("cat assets/host.bin"))

	// Nothing left to review in either direction.
	out := p.Kastl("log")
	assert.NotContains(t, out, "Commit from")
	// Tagged after the push: the next push sends the tag alone, the release version
	// ('git describe') in the VM finds it.
	p.Git("tag", "-a", "-m", "release", "v0.0.1-e2e")
	out = p.Kastl("push")
	assert.Contains(t, out, "Pushed tag(s) v0.0.1-e2e to the VM.")
	assert.Equal(t, "v0.0.1-e2e", p.Exec("git describe --tags"))
}

// testPushDiverged commits on both sides: 'kastl push' is rejected but puts the host branch into
// the VM as host/<branch>, so the VM can rebase onto it; then the commits fast-forward.
func testPushDiverged(t *testing.T, p *project) {
	branch := p.Git("branch", "--show-current")
	p.Exec("git commit -q --allow-empty -m 'VM commit while the host moved on'")
	p.Git("commit", "-q", "--allow-empty", "-m", "Host commit while the VM moved on")

	out, err := p.KastlErr("push")
	require.Error(t, err)
	assert.Contains(t, out, "Your "+branch+" is in the VM as host/"+branch+" now")
	assert.Equal(t, p.Git("rev-parse", "HEAD"), p.Exec("git rev-parse host/"+branch))

	out, err = p.KastlErr("merge", "-y")
	require.Error(t, err)
	assert.Contains(t, out, "the histories diverged")

	p.Exec("git rebase -q host/" + branch)
	p.Kastl("fetch")
	p.Kastl("merge", "-y")
	assert.Equal(t, "VM commit while the host moved on", p.Git("log", "-1", "--format=%s"))
	p.Kastl("push")
	assert.Equal(t, p.Git("rev-parse", "HEAD"), p.Exec("git rev-parse HEAD"))
}

// testPushForce recreates the VM repository from the host: VM-only commits are backed up
// on the host, uncommitted changes in the VM are gone.
func testPushForce(t *testing.T, p *project) {
	p.Exec("git commit -q --allow-empty -m 'VM-only commit before push --force' && echo dirty > dirty.txt")

	out := p.Kastl("push", "--force", "-y")
	assert.Contains(t, out, "VM-only commit before push --force")

	backups := p.Git("for-each-ref", "--format=%(subject)", "refs/kastl-backup/")
	assert.Contains(t, backups, "VM-only commit before push --force")

	assert.Equal(t, p.Git("rev-parse", "HEAD"), p.Exec("git rev-parse HEAD"))
	assert.Empty(t, p.Exec("git status --porcelain"))
	assert.Equal(t, strings.TrimSpace(lfsContent), p.Exec("cat assets/blob.bin"))

	// The writable mount inside the repository and its host files are left alone.
	assert.Equal(t, "from-host\n", p.ReadFile("bin/host.txt"))
	assert.Equal(t, "from-host", p.Exec("cat bin/host.txt"))
	p.Exec("echo after-recreate > bin/after.txt")
	assert.Equal(t, "after-recreate\n", p.ReadFile("bin/after.txt"))
	// Mount points are skipped by device, not by name: the escaped "out\040dir" in the
	// mount table once failed to match and the host file was deleted.
	assert.Equal(t, "kept\n", p.ReadFile("out dir/host.txt"))
	assert.Equal(t, "kept", p.Exec("cat 'out dir/host.txt'"))
}

// testBackups lists the backup that 'kastl push --force' made, restores it as a branch and
// prunes it once it is redundant.
func testBackups(t *testing.T, p *project) {
	ref := p.Git("for-each-ref", "--format=%(refname)", "refs/kastl-backup/")
	require.NotEmpty(t, ref, "push --force made no backup")
	id := strings.TrimPrefix(strings.Split(ref, "\n")[0], "refs/kastl-backup/")

	out := p.Kastl("backups")
	assert.Regexp(t, regexp.QuoteMeta(id)+`\s+\S+ \S+\s+main\s+1 only here\s+VM-only commit before push --force`, out)

	// Nothing is pruned while the commit is only in the backup.
	assert.Contains(t, p.Kastl("backups", "prune", "--force"), "Nothing to prune.")

	out = p.Kastl("backups", "restore", id, "rescued")
	assert.Contains(t, out, "Created branch rescued")
	assert.Equal(t, "VM-only commit before push --force", p.Git("log", "-1", "--format=%s", "rescued"))
	assert.Contains(t, p.Kastl("backups"), "in a branch")

	out = p.Kastl("backups", "prune", "--force")
	assert.Contains(t, out, "Deleted 1 backup(s).")
	assert.Contains(t, p.Kastl("backups"), "No backups.")
	p.Git("branch", "-q", "-D", "rescued")
}

// testSSHConfig checks the SSH config for editors and plain ssh, and 'kastl setup'.
func testSSHConfig(t *testing.T, p *project) {
	cfg := p.Kastl("ssh-config")
	assert.Contains(t, cfg, "Host kastl-"+p.ID)
	assert.Contains(t, cfg, "StrictHostKeyChecking yes")

	cfgPath := p.Path("../ssh_config")
	require.NoError(t, os.WriteFile(cfgPath, []byte(cfg), 0o600))
	out, err := runCommand(p.Dir, "ssh", "-F", cfgPath, "-o", "BatchMode=yes", "kastl-"+p.ID, "hostname")
	require.NoError(t, err, out)
	assert.Equal(t, p.ID, strings.TrimSpace(out))

	out = p.Kastl("setup")
	assert.Contains(t, out, "Added 'Include config.d/kastl-*.conf'")
	data, err := os.ReadFile(os.Getenv("HOME") + "/.ssh/config")
	require.NoError(t, err)
	assert.Contains(t, string(data), "Include config.d/kastl-*.conf")
	out = p.Kastl("setup")
	assert.Contains(t, out, "already includes")
}

// testStopStart checks that stop ends the VMM and that the data disk and machine ID
// survive a stop and start.
func testStopStart(t *testing.T, p *project) {
	p.Exec("echo persisted > uncommitted.txt")
	machineID := p.Exec("cat /etc/machine-id")
	vmmPID := readPID(t, p.RuntimeDir()+"/vmm.pid")

	out := p.Kastl("stop")
	assert.Contains(t, out, "VM stopped.")
	assert.False(t, processExists(vmmPID), "cloud-hypervisor (pid %d) still runs after stop", vmmPID)
	out = p.Kastl("status")
	assert.Contains(t, out, "State:     stopped")
	out = p.Kastl("stop")
	assert.Contains(t, out, "not running")

	// The daemon saved the repository status before the shutdown: destroy can warn about
	// the uncommitted file although the VM is stopped.
	saved, err := os.ReadFile(filepath.Join(p.DataDir(), "repo-status.json"))
	require.NoError(t, err)
	assert.Contains(t, string(saved), `"dirty": 1`)
	assert.Contains(t, string(saved), `"tags": {`, "the agent reports the guest tags")
	out, err = p.KastlErr("destroy", "--vm", p.ID) // No terminal: the confirmation fails.
	require.Error(t, err)
	assert.Contains(t, out, "1 uncommitted file(s)")

	_, err = p.ExecErr("true")
	require.Error(t, err, "exec must fail while the VM is stopped")

	p.Start()
	assert.Equal(t, "persisted", p.Exec("cat uncommitted.txt"))
	assert.Equal(t, machineID, p.Exec("cat /etc/machine-id"))
	assert.Equal(t, p.Git("rev-parse", "HEAD"), p.Exec("git rev-parse HEAD"))
}

// testCancelStart interrupts 'kastl start' while the VM boots, the way 'kastl ui' cancels a
// job: SIGINT to the process group of its own session. kastl must exit promptly and leave
// nothing behind that blocks the next start (VM lock, half-done setup).
func testCancelStart(t *testing.T, p *project) {
	p.Kastl("stop")
	consoleLog := filepath.Join(p.RuntimeDir(), "console.log")
	require.NoError(t, os.Remove(consoleLog))

	// A file, not a pipe: the detached daemon must not keep Wait from returning.
	logFile, err := os.Create(filepath.Join(t.TempDir(), "start.log"))
	require.NoError(t, err)
	defer func() {
		_ = logFile.Close() // Read below; a close error changes nothing.
	}()
	cmd := exec.Command(p.bin, "start")
	cmd.Dir = p.Dir
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	require.NoError(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	require.Eventually(t, func() bool {
		_, err := os.Stat(consoleLog)
		return err == nil
	}, time.Minute, 20*time.Millisecond, "the VM does not boot")
	require.NoError(t, syscall.Kill(-cmd.Process.Pid, syscall.SIGINT))

	select {
	case err = <-done:
		assert.Error(t, err, "an interrupted start fails")
	case <-time.After(75 * time.Second): // As long as kastl ui waits before SIGKILL.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // The test fails anyway.
		t.Fatal("kastl start did not exit within 75s after SIGINT")
	}
	out, err := os.ReadFile(logFile.Name())
	require.NoError(t, err)
	t.Logf("interrupted kastl start:\n%s", out)
	// Interrupted while waiting for the agent, the start stops the VM and says so.
	assert.Contains(t, string(out), "Interrupted: stopping the booting VM")
	// The daemon is a child of kastl start here: once it exits, Stop must not wait for the zombie.
	assert.NotContains(t, string(out), "did not exit within")

	// Interrupted while booting (the VM is stopped again) or during the setup (the VM runs,
	// the setup is completed): either way the next start ends with a ready VM.
	out2 := p.Start()
	assert.NotContains(t, out2, "another kastl command")
	assert.Contains(t, out2, "is running.")
	assert.Equal(t, p.Git("rev-parse", "HEAD"), p.Exec("git rev-parse HEAD"))
}

// testFsckRepair damages the root and data disks of the stopped VM. The agent checks the
// root disk while it is mounted read-only: the repair powers the VM off, and the next start
// boots from the repaired disk. The data disk is repaired before it is mounted. The data
// survives and no warning remains.
func testFsckRepair(t *testing.T, p *project) {
	// A clean boot checks both disks with kastl's static e2fsck and remounts root read-write.
	// e2fsck reports the filesystem labels set by kastl (mkfs.ext4 -L).
	console, err := os.ReadFile(p.RuntimeDir() + "/console.log")
	require.NoError(t, err)
	assert.Contains(t, string(console), "kastl-root: clean")
	assert.Contains(t, string(console), "kastl-data: clean")
	assert.Equal(t, "rw", p.Exec(`awk '$2 == "/" {split($4, o, ","); print o[1]}' /proc/mounts`))

	p.Kastl("stop")
	damageFilesystem(t, p, p.DataDir()+"/root.img")
	damageFilesystem(t, p, p.DataDir()+"/data.img")

	// The repair of the mounted root ends the boot; the data disk is not reached.
	out, err := p.run(startTimeout, "start")
	require.Error(t, err, "the start must fail after the root disk was repaired")
	assert.Contains(t, out, "kastl-root: Inode 2 ref count is 10, should be")
	assert.Contains(t, out, "e2fsck repaired the mounted root disk")
	assert.Contains(t, out, "start it again")

	out = p.Start()
	assert.NotContains(t, out, "filesystem check")
	console, err = os.ReadFile(p.RuntimeDir() + "/console.log")
	require.NoError(t, err)
	assert.Contains(t, string(console), "kastl-root: clean")
	assert.Contains(t, string(console), "kastl-data: Inode 2 ref count is 10, should be")
	assert.Contains(t, string(console), "filesystem errors corrected")
	assert.Equal(t, "rw", p.Exec(`awk '$2 == "/" {split($4, o, ","); print o[1]}' /proc/mounts`))
	assert.Equal(t, "persisted", p.Exec("cat uncommitted.txt"))

	// The logs of the failed boot survive the start after it (read from cloud-hypervisor's
	// console socket and the daemon's captured output).
	previous, err := os.ReadFile(p.RuntimeDir() + "/console.log.prev")
	require.NoError(t, err)
	assert.Contains(t, string(previous), "kastl-root: Inode 2 ref count is 10, should be")
	assert.NotContains(t, string(previous), "kastl-root: clean")
	daemonLog, err := os.ReadFile(p.RuntimeDir() + "/daemon.log")
	require.NoError(t, err)
	assert.Contains(t, string(daemonLog), "vm started")
	previous, err = os.ReadFile(p.RuntimeDir() + "/daemon.log.prev")
	require.NoError(t, err)
	assert.Contains(t, string(previous), "vm started")
	assert.Contains(t, p.Kastl("status"), "Prev logs: "+p.RuntimeDir()+"/daemon.log.prev, "+p.RuntimeDir()+"/console.log.prev")
}

// damageFilesystem gives the root directory of the ext4 image at path a wrong link count and
// marks the filesystem as having errors, so "e2fsck -p" checks and repairs it. The host has
// no debugfs, so it runs in a container of the cached debugfsImage.
func damageFilesystem(t *testing.T, p *project, path string) {
	t.Helper()
	script := `printf 'sif <2> links_count 10\nssv state 2\n' | debugfs -w -f - /disk.img`
	out, err := runCommand(p.Path("."), "podman", "run", "--rm", "--network=none", "-v", path+":/disk.img:z", debugfsImage, "sh", "-c", script)
	require.NoError(t, err, "%s", out)
}

// testOverrideRestart changes resources and the environment through the local override:
// the running VM shows a pending restart, and restart boots a new guest that uses them.
func testOverrideRestart(t *testing.T, p *project) {
	before := p.Exec("cat /proc/sys/kernel/random/boot_id")
	oldPort := sshPortOf(t, p.Kastl("status"))
	newPort := freePort(t)
	homeBefore := guestHomeSize(t, p)

	// A host directory outside the project, only possible in the local override.
	hostDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(hostDir, "hello.txt"), []byte("from the host\n"), 0o644))

	require.NoError(t, os.MkdirAll(p.OverridePath()[:strings.LastIndex(p.OverridePath(), "/")], 0o700))
	require.NoError(t, os.WriteFile(p.OverridePath(), []byte(fmt.Sprintf(
		"vm:\n  cpus: 1\n  dataDisk: 5G\nssh:\n  port: %d\nenv:\n  E2E_ENV: from-override\n"+
			"mounts:\n  - source: %s\n    target: /srv/host\n", newPort, hostDir)), 0o600))

	out := p.Kastl("config", "show")
	assert.Contains(t, out, "Override:  "+p.OverridePath())
	assert.Contains(t, out, "CPUs:      1")
	assert.Contains(t, out, "Mount:     "+hostDir+" -> /srv/host (ro)")
	out = p.Kastl("status")
	assert.Contains(t, out, "Pending:")
	assert.Contains(t, out, "mounts, dataDisk 4G → 5G")
	assert.Equal(t, oldPort, sshPortOf(t, out), "the running VM still listens on its old port")

	out = p.Kastl("restart")
	assert.Contains(t, out, "Grew data disk")
	assert.NotEqual(t, before, p.Exec("cat /proc/sys/kernel/random/boot_id"))
	assert.Equal(t, "1", p.Exec("nproc"))
	assert.Equal(t, "from-override", p.Exec("echo $E2E_ENV"))
	assert.Equal(t, "from the host", p.Exec("cat /srv/host/hello.txt"))
	homeAfter := guestHomeSize(t, p)
	assert.Greater(t, homeAfter, homeBefore+768<<20, "the guest grows /home to the enlarged disk")
	out = p.Kastl("status")
	assert.NotContains(t, out, "Pending:")
	assert.Equal(t, newPort, sshPortOf(t, out))

	// A larger value of the repository config (it may come from the VM) grows the disk only
	// once confirmed, and nothing shrinks it (the override's 5G is gone).
	require.NoError(t, os.WriteFile(p.OverridePath(), []byte(fmt.Sprintf(
		"vm:\n  cpus: 1\nssh:\n  port: %d\nenv:\n  E2E_ENV: from-override\n", newPort)), 0o600))
	repoConfig := p.ReadFile(".kastl/config.yaml")
	p.WriteFile(".kastl/config.yaml", strings.Replace(repoConfig, "dataDisk: 4G", "dataDisk: 6G", 1))
	defer p.WriteFile(".kastl/config.yaml", repoConfig)
	out = p.Kastl("restart")
	assert.NotContains(t, out, "Grew data disk")
	assert.Contains(t, out, "with --grow-data-disk 6G", "no terminal to ask on")
	assert.Equal(t, homeAfter, guestHomeSize(t, p))

	out = p.Kastl("restart", "--grow-data-disk", "6G")
	assert.Contains(t, out, "Grew data disk from 5.0 GiB to 6.0 GiB (confirmed vm.dataDisk of .kastl/config.yaml)")
	assert.Greater(t, guestHomeSize(t, p), homeAfter+768<<20, "the guest grows /home to the enlarged disk")
}

// guestHomeSize returns the size of the filesystem on /home in the guest in bytes (busybox df).
func guestHomeSize(t *testing.T, p *project) int64 {
	t.Helper()
	kib, err := strconv.ParseInt(p.Exec("df -Pk /home | awk 'NR==2 {print $2}'"), 10, 64)
	require.NoError(t, err)
	return kib << 10
}

// sshPortOf returns the SSH port in the output of 'kastl status'.
func sshPortOf(t *testing.T, status string) int {
	t.Helper()
	match := regexp.MustCompile(`SSH: .*\(127\.0\.0\.1:(\d+)\)`).FindStringSubmatch(status)
	require.NotNil(t, match, "no SSH port in %q", status)
	port, err := strconv.Atoi(match[1])
	require.NoError(t, err)
	return port
}

// testMemoryReclaim fills the guest page cache and drops it: free page reporting
// (virtio-balloon) returns the freed guest memory to the host, so cloud-hypervisor shrinks.
func testMemoryReclaim(t *testing.T, p *project) {
	const fillMiB = 400
	p.Exec(fmt.Sprintf("dd if=/dev/zero of=$HOME/fill bs=1M count=%d 2>/dev/null && cat $HOME/fill >/dev/null", fillMiB))
	filled := p.VMMRSS()
	t.Logf("cloud-hypervisor RSS with %d MiB page cache: %d MiB", fillMiB, filled>>20)

	p.Exec("sudo sh -c 'sync && echo 3 > /proc/sys/vm/drop_caches'")
	var reclaimed int64
	assert.Eventually(t, func() bool {
		reclaimed = filled - p.VMMRSS()
		return reclaimed >= 200<<20
	}, 30*time.Second, time.Second, "host memory not reclaimed after drop_caches")
	t.Logf("reclaimed: %d MiB", reclaimed>>20)
	p.Exec("rm -f $HOME/fill")
}

// testFstrim writes and deletes a file on the data disk: fstrim discards the freed blocks,
// so the sparse data.img on the host shrinks (the agent also runs fstrim daily).
func testFstrim(t *testing.T, p *project) {
	dataDisk := filepath.Join(p.DataDir(), "data.img")
	p.Exec("dd if=/dev/urandom of=$HOME/trim bs=1M count=300 2>/dev/null && sync")
	written := AllocatedBytes(t, dataDisk)

	p.Exec("rm $HOME/trim && sync && sudo fstrim /home")
	var freed int64
	assert.Eventually(t, func() bool {
		freed = written - AllocatedBytes(t, dataDisk)
		return freed >= 200<<20
	}, 30*time.Second, time.Second, "data disk did not shrink after fstrim")
	t.Logf("data.img: %d MiB allocated after writing, %d MiB freed by fstrim", written>>20, freed>>20)
}

// guestClockOffset returns how far the guest wall clock is behind the host.
func guestClockOffset(t *testing.T, p *project) time.Duration {
	t.Helper()
	guest, err := strconv.ParseInt(p.Exec("date +%s"), 10, 64)
	require.NoError(t, err)
	return time.Since(time.Unix(guest, 0)).Truncate(time.Second)
}

// testClockResync sets the guest clock back, as after a host suspend (kvm-clock does not
// advance while the host sleeps), and checks that the daemon corrects it with its regular
// sync (every 60 s, 5 s in these tests: KASTL_CLOCK_SYNC_INTERVAL). Pausing the VM is no
// substitute: cloud-hypervisor keeps the guest clock running. The immediate sync after a
// host clock jump needs a real suspend.
func testClockResync(t *testing.T, p *project) {
	const skew = 30 * time.Second
	// Set and read in one command: the daemon corrects the clock every 5s (test interval),
	// possibly between two separate commands.
	set, err := strconv.ParseInt(p.Exec(fmt.Sprintf("sudo date -s @%d >/dev/null && date +%%s", time.Now().Add(-skew).Unix())), 10, 64)
	require.NoError(t, err)
	behind := time.Since(time.Unix(set, 0)).Truncate(time.Second)
	t.Logf("guest clock set back by %s", behind)
	require.GreaterOrEqual(t, behind, skew/2, "setting the guest clock failed")

	start := time.Now()
	assert.Eventually(t, func() bool {
		behind = guestClockOffset(t, p)
		return behind.Abs() <= 2*time.Second
	}, 75*time.Second, 2*time.Second, "guest clock not corrected")
	t.Logf("guest clock corrected after %s", time.Since(start).Round(time.Second))
}

// testPowerButton presses the ACPI power button through the cloud-hypervisor API, as the
// daemon does when the agent does not answer: the guest powers off, cloud-hypervisor exits
// (--guest-shutdown-action exit-vmm) and the daemon cleans up. The VM is started again for
// the following steps.
func testPowerButton(t *testing.T, p *project) {
	vmmPID := readPID(t, filepath.Join(p.RuntimeDir(), "vmm.pid"))
	daemonPID := readPID(t, filepath.Join(p.RuntimeDir(), "daemon.pid"))

	p.VMMAPI(http.MethodPut, "vm.power-button")
	assert.Eventually(t, func() bool {
		return !processExists(vmmPID) && !processExists(daemonPID)
	}, 60*time.Second, 500*time.Millisecond, "VM did not power off")
	assert.Contains(t, p.Kastl("status"), "State:     stopped")

	p.Start()
	assert.Equal(t, p.ID, p.Exec("hostname"))
}

// testDestroy deletes the VM and checks that its state is gone and VM-only commits are
// backed up. The local override is kept.
func testDestroy(t *testing.T, p *project) {
	p.Exec("git commit -q --allow-empty -m 'Unmerged VM commit'")

	// The images of the VM carry its name as label; destroy removes them.
	images := []string{"localhost/kastl-" + p.ID + ":latest", "localhost/kastl-" + p.ID + ":base"}
	for _, ref := range images {
		out, err := runCommand(p.Dir, "podman", "image", "inspect", "--format", "{{index .Labels \"kastl.vm\"}}", ref)
		require.NoError(t, err, out)
		assert.Equal(t, p.ID, strings.TrimSpace(out), ref)
	}

	out := p.Kastl("destroy", "--force")
	assert.Contains(t, out, "VM destroyed.")
	// The daemon saved a fresh status at the stop, so late VM commits would be detected.
	assert.NotContains(t, out, "no usable fresh repository status")

	backups := p.Git("for-each-ref", "--format=%(subject)", "refs/kastl-backup/")
	assert.Contains(t, backups, "Unmerged VM commit")

	assert.NoDirExists(t, p.DataDir())
	assert.NoDirExists(t, p.RuntimeDir())
	assert.FileExists(t, p.OverridePath())
	for _, ref := range images {
		assert.False(t, imageExists(p, ref), "%s survived destroy", ref)
	}
	assert.NotContains(t, p.Git("remote"), "vm")

	out = p.Kastl("status")
	assert.Contains(t, out, "not built")
}

// TestVMOffline boots a VM without network device and checks that SSH and the
// repository copy still work over vsock. Then it interrupts a start, and checks VM IDs of
// a second clone (with its home outside /home: the agent refuses a mount hiding the
// repository), destroying (by ID, running) and pruning VMs whose project folder is gone.
func TestVMOffline(t *testing.T) {
	t.Parallel()
	p := newProject(t, "e2e-offline", minimalContainerfile, `
vm:
  cpus: 1
  memory: 512M
  rootDisk: 4G
  dataDisk: 2G
network:
  internet: false
`)

	p.Start()
	assert.Contains(t, p.Kastl("status"), "Internet:  disabled")
	assert.Equal(t, strings.TrimSpace(p.ReadFile("README.md")), p.Exec("cat README.md"))

	// Without the GPU bundle, the kernel command line locks module loading before init.
	assert.Equal(t, "1", p.Exec("cat /proc/sys/kernel/modules_disabled"))

	// Only the loopback interface exists.
	assert.Equal(t, "lo", p.Exec("ls /sys/class/net"))
	_, err := p.ExecErr("wget -q -T 5 -O /dev/null http://dl-cdn.alpinelinux.org/alpine/")
	assert.Error(t, err)

	// Copying needs no network either; this VM has the least to do.
	runSteps(t, p, []step{{"cp", testCopy}})

	// Interrupting a start works the same without a network device. It runs here, where
	// the VM has nothing else to do while the booting guest ignores the power button.
	runSteps(t, p, []step{{"cancelStart", testCancelStart}})

	// A second clone with the same name gets its own VM ID.
	clone := cloneProject(t, p, p.Name+"-2")
	assert.Contains(t, clone.Kastl("status"), "VM:        "+clone.ID+"\n")
	assert.Contains(t, p.Kastl("status"), "VM:        "+p.ID+"\n")

	// The host validates mount targets assuming the home /home/<user>. With the home in
	// /workspace, a target hiding the repository copy passes it, and the agent refuses it.
	clone.WriteFile(".kastl/Containerfile", `FROM `+minimalBase+`
RUN mkdir /workspace && chown dev:dev /workspace && sed -i 's|:/home/dev:|:/workspace:|' /etc/passwd
USER dev
WORKDIR /workspace
`)
	clone.WriteFile(".kastl/config.yaml", clone.ReadFile(".kastl/config.yaml")+`
mounts:
  - source: data
    target: /workspace/src
`)
	out := clone.Start()
	assert.Contains(t, out, "warning: mount /workspace/src: target /workspace/src would hide the repository copy /workspace/src/"+clone.Name)
	assert.Equal(t, "/workspace/src/"+clone.Name, clone.Exec("pwd"))
	assert.Equal(t, strings.TrimSpace(clone.ReadFile("README.md")), clone.Exec("cat README.md"))

	// A running VM whose project folder is gone is destroyed by its ID: stopped first,
	// then removed with its images, SSH host entry and local override.
	require.NoError(t, os.MkdirAll(filepath.Dir(clone.OverridePath()), 0o700))
	require.NoError(t, os.WriteFile(clone.OverridePath(), []byte("vm:\n  cpus: 1\n"), 0o600))
	require.NoError(t, os.RemoveAll(clone.Dir))
	elsewhere := t.TempDir()
	_, err = clone.runIn(elsewhere, commandTimeout, "destroy", "--vm", clone.ID) // No terminal: refused.
	require.Error(t, err)
	assert.DirExists(t, clone.DataDir())
	out = clone.KastlIn(elsewhere, "destroy", "--vm", clone.ID, "--force")
	assert.Contains(t, out, "Shutting down kastl VM...")
	assert.Contains(t, out, "VM destroyed.")
	assert.NoDirExists(t, clone.DataDir())
	assert.NoDirExists(t, clone.RuntimeDir())
	assert.NoFileExists(t, clone.OverridePath())
	assert.False(t, imageExists(clone, "localhost/kastl-"+clone.ID+":latest"), "image survived destroy")
	assert.NotContains(t, p.KastlIn(elsewhere, "list"), clone.ID+" ")

	// A VM whose project folder is gone is orphaned and pruned with its images, but only
	// once stopped. An image of the user that merely looks like a kastl image is kept.
	p.Kastl("stop")
	lookalike := "localhost/kastl-" + p.ID + "-tools:latest"
	tagImage(t, p, baseImage, lookalike)
	require.NoError(t, os.RemoveAll(p.Dir))
	out = p.KastlIn(elsewhere, "prune", "--dry-run")
	assert.Contains(t, out, p.ID)
	assert.DirExists(t, p.DataDir())

	p.KastlIn(elsewhere, "prune", "--force")
	assert.NoDirExists(t, p.DataDir())
	assert.NotContains(t, p.KastlIn(elsewhere, "list"), p.ID+" ")
	for _, ref := range []string{"localhost/kastl-" + p.ID + ":latest", "localhost/kastl-" + p.ID + ":base"} {
		assert.False(t, imageExists(p, ref), "%s survived prune", ref)
	}
	assert.True(t, imageExists(p, lookalike), "prune removed an image of the user")
}

// tagImage adds the reference to to the local image from.
func tagImage(t *testing.T, p *project, from, to string) {
	t.Helper()
	out, err := runCommand(p.Dir, "podman", "tag", from, to)
	require.NoError(t, err, out)
}

// imageExists reports whether the local podman storage has the image reference.
func imageExists(p *project, ref string) bool {
	_, err := runCommand(os.TempDir(), "podman", "image", "exists", ref)
	return err == nil
}

// runCommand runs a command in dir and returns the combined output.
func runCommand(dir, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// readPID reads a PID file.
func readPID(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	require.NoError(t, err)
	return pid
}

// processExists reports whether a process with pid exists.
func processExists(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

// testRestartRebuildFails checks that a restart whose rebuild fails leaves the VM running:
// the image is built before the VM is stopped.
func testRestartRebuildFails(t *testing.T, p *project) {
	before := p.Exec("cat /proc/sys/kernel/random/boot_id")
	original := p.ReadFile(".kastl/Containerfile")
	p.WriteFile(".kastl/Containerfile", original+"RUN false\n")
	defer p.WriteFile(".kastl/Containerfile", original)

	out, err := p.KastlErr("restart", "--rebuild")
	require.Error(t, err)
	assert.Contains(t, out, "the VM keeps running")
	assert.Equal(t, before, p.Exec("cat /proc/sys/kernel/random/boot_id"), "the VM was not restarted")
}

// testRestartRebuildCancel interrupts 'kastl restart --rebuild' during a RUN step, the way
// 'kastl ui' cancels a job: SIGINT to the process group of its own session. The RUN step
// runs in a session of its own (crun): it must end with the build, podman must remove its
// build container, and the VM keeps running.
func testRestartRebuildCancel(t *testing.T, p *project) {
	before := p.Exec("cat /proc/sys/kernel/random/boot_id")
	// A FROM name of its own: build containers are named after it
	// (<name>-working-container), apart from those of the builds of parallel tests.
	const base = "localhost/e2e-cancel-base:latest"
	const container = "e2e-cancel-base-working-container"
	const step = "86399" // The argument of the RUN step's sleep, unique on the host.
	tagImage(t, p, minimalBase, base)
	original := p.ReadFile(".kastl/Containerfile")
	p.WriteFile(".kastl/Containerfile", "FROM "+base+"\nRUN sleep "+step+"\nUSER dev\nWORKDIR /home/dev\n")
	defer p.WriteFile(".kastl/Containerfile", original)

	logFile, err := os.Create(filepath.Join(t.TempDir(), "restart.log"))
	require.NoError(t, err)
	defer func() {
		_ = logFile.Close() // Read below; a close error changes nothing.
	}()
	cmd := exec.Command(p.bin, "restart", "--rebuild")
	cmd.Dir = p.Dir
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	require.NoError(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	require.Eventually(t, func() bool { return processWith("sleep", step) != 0 },
		2*time.Minute, 50*time.Millisecond, "the RUN step does not start")
	require.NoError(t, syscall.Kill(-cmd.Process.Pid, syscall.SIGINT))

	select {
	case err = <-done:
		assert.Error(t, err, "an interrupted rebuild fails")
	case <-time.After(30 * time.Second):
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // The test fails anyway.
		t.Fatal("kastl restart --rebuild did not exit within 30s after SIGINT")
	}
	out, err := os.ReadFile(logFile.Name())
	require.NoError(t, err)
	t.Logf("interrupted kastl restart --rebuild:\n%s", out)

	assert.Eventually(t, func() bool { return processWith("sleep", step) == 0 },
		5*time.Second, 50*time.Millisecond, "the RUN step survived the cancelled build")
	names, err := runCommand(p.Dir, "podman", "ps", "--all", "--external", "--format", "{{.Names}}")
	require.NoError(t, err, names)
	assert.NotContains(t, names, container, "the cancelled build left its container")
	assert.Equal(t, before, p.Exec("cat /proc/sys/kernel/random/boot_id"), "the VM was not restarted")
}

// processWith returns the PID of a process whose argv[0] has the base name name and whose
// command line contains arg, or 0.
func processWith(name, arg string) int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if err != nil {
			continue
		}
		args := strings.Split(string(cmdline), "\x00")
		if filepath.Base(args[0]) == name && strings.Contains(string(cmdline), arg) {
			return pid
		}
	}
	return 0
}

// testHelperCrash kills passt: the VM keeps running without network, and the daemon
// reports it in kastl status. passt runs below the sandbox (see vmnet), which ends with it. The
// network comes back with the restart of testAllowPrivate.
func testHelperCrash(t *testing.T, p *project) {
	assert.NotContains(t, p.Kastl("status"), "passt ended")

	// The sandbox keeps the host user's ID in its user namespace (not root: passt could not
	// map it into its own namespace under SELinux), and passt gets no ambient capabilities.
	sandbox := findProcess(t, filepath.Base(p.bin), "__passt-sandbox")
	uidMap, err := os.ReadFile(fmt.Sprintf("/proc/%d/uid_map", sandbox))
	require.NoError(t, err)
	uid := os.Getuid()
	assert.Equal(t, []string{strconv.Itoa(uid), strconv.Itoa(uid), "1"}, strings.Fields(string(uidMap)))
	pid := findProcess(t, "passt", filepath.Join(p.RuntimeDir(), "passt.sock"))
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	require.NoError(t, err)
	assert.Regexp(t, `(?m)^CapAmb:\t0+$`, string(status))

	require.NoError(t, syscall.Kill(pid, syscall.SIGKILL))

	require.Eventually(t, func() bool {
		status := p.Kastl("status")
		return strings.Contains(status, "Warning:   passt ended: the VM has no network (") &&
			strings.Contains(status, "); run 'kastl restart'")
	}, 10*time.Second, 200*time.Millisecond)
	assert.Equal(t, p.ID, p.Exec("hostname"), "SSH works without passt")
	// pasta keeps running (--no-netns-quit): no warning of its own.
	assert.Never(t, func() bool {
		return strings.Contains(p.Kastl("status"), "pasta ended")
	}, 3*time.Second, 500*time.Millisecond)
}

// testAllowPrivate allows a private address and host names (one unresolvable) in the local
// override: the running VM shows a pending restart, start resolves the names on the host, and
// the passt namespace routes the exception while the rest of its range is still rejected. The
// restart also brings back the network of testHelperCrash.
func testAllowPrivate(t *testing.T, p *project) {
	require.NoError(t, os.MkdirAll(filepath.Dir(p.OverridePath()), 0o700))
	require.NoError(t, os.WriteFile(p.OverridePath(), []byte(
		"network:\n  allowPrivate: [192.168.1.7, dl-cdn.alpinelinux.org, does-not-exist.invalid]\n"), 0o600))
	assert.Contains(t, p.Kastl("status"), "Pending:   allowPrivate")

	out := p.Kastl("restart")
	assert.Contains(t, out, "warning: network.allowPrivate: cannot resolve does-not-exist.invalid: ")
	out = p.Kastl("status")
	assert.NotContains(t, out, "Pending:")
	assert.NotContains(t, out, "Warning:", "the restart cleared the warning of testHelperCrash")
	assert.Contains(t, out, "Internet:  enabled (private networks blocked except 192.168.1.7/32, dl-cdn.alpinelinux.org, does-not-exist.invalid)")
	assert.Regexp(t, `Allowed:   dl-cdn\.alpinelinux\.org → [0-9a-f]`, out, "resolved on the host")
	assert.Contains(t, out, "Allowed:   does-not-exist.invalid → no usable address at start (blocked)")
	routes := passtRoutes(t, p)
	assert.Contains(t, routes, "192.168.1.7 via 169.254.2.1", "the exception is routed")
	assert.Contains(t, routes, "prohibit 192.168.0.0/16", "the rest of the range is rejected")
	assert.Contains(t, routes, "prohibit 100.64.0.0/10")

	out, err := p.ExecErr("wget -q -T 5 -O - http://192.168.1.8/ 2>&1")
	require.Error(t, err)
	assert.Contains(t, out, "Connection refused")
	testInternet(t, p)
}

// findProcess returns the PID of the process whose executable name is name and whose
// command line contains arg.
func findProcess(t *testing.T, name, arg string) int {
	t.Helper()
	pid := processWith(name, arg)
	if pid == 0 {
		t.Fatalf("no %s process with %s", name, arg)
	}
	return pid
}

// testImageHomeChanged adds a file to /home in the image: the data disk keeps the /home it
// was initialized with, and start and status warn about the difference.
func testImageHomeChanged(t *testing.T, p *project) {
	assert.NotContains(t, p.Kastl("status"), "Warning:")

	original := p.ReadFile(".kastl/Containerfile")
	p.WriteFile(".kastl/Containerfile", original+"USER root\nRUN touch /home/dev/from-image\nUSER dev\n")
	defer p.WriteFile(".kastl/Containerfile", original)

	const warning = "/home in the image changed since the data disk was created"
	out, err := p.run(startTimeout, "restart", "--rebuild")
	require.NoError(t, err, out)
	assert.Contains(t, out, "warning: "+warning)
	assert.Contains(t, p.Kastl("status"), "Warning:   "+warning)
	assert.Equal(t, "missing", p.Exec("test -e ~/from-image && echo present || echo missing"))
}

// testMountGitGuard creates Git repositories in a writable mount from the guest: the
// daemon renames them on the host, so host tools never run git with their config, and
// kastl status reports them.
func testMountGitGuard(t *testing.T, p *project) {
	// git init may fail when its .git is renamed while it writes; that is the point.
	_, _ = p.ExecErr("git init -q bin/evil")
	_, _ = p.ExecErr("git init -q --bare bin/evil.git")
	// Created unreadable (nothing can watch or check it), made readable later.
	p.Exec("mkdir -m 000 bin/locked && sleep 0.3 && chmod 755 bin/locked && sleep 0.3")
	_, _ = p.ExecErr("git init -q bin/locked/repo")

	// All markers are renamed once the new tree was checked completely; the renames of a
	// share are one counting warning (the guest must not crowd out host warnings).
	gone := func(rel string) bool {
		_, err := os.Lstat(p.Path(rel))
		return errors.Is(err, os.ErrNotExist)
	}
	var out string
	require.Eventually(t, func() bool {
		out = p.Kastl("status")
		return gone("bin/evil/.git") && gone("bin/evil.git/HEAD") && gone("bin/locked/repo/.git") &&
			strings.Contains(out, "Warning:   renamed ") &&
			strings.Contains(out, " in the writable mount "+p.Path("bin"))
	}, 10*time.Second, 200*time.Millisecond)
	assert.Equal(t, 1, strings.Count(out, " in the writable mount "+p.Path("bin")), "one warning per share")
	for _, dir := range []string{"bin/evil", "bin/evil/.git.kastl-blocked", "bin/evil.git", "bin/locked/repo"} {
		cmd := exec.Command("git", "rev-parse", "--git-dir")
		cmd.Dir = p.Path(dir)
		cmd.Env = append(os.Environ(), "GIT_CEILING_DIRECTORIES="+p.Path("bin"))
		gitOut, err := cmd.CombinedOutput()
		assert.Error(t, err, "%s is still a repository for the host: %s", dir, gitOut)
	}

	p.Exec("rm -rf bin/evil bin/evil.git bin/locked")
}

// passtRoutes returns the routes of the network namespace passt runs in (see vmnet). The
// namespace belongs to a user namespace of the test user, so nsenter needs no privileges.
func passtRoutes(t *testing.T, p *project) string {
	t.Helper()
	pid := findProcess(t, "passt", filepath.Join(p.RuntimeDir(), "passt.sock"))
	out, err := exec.Command("nsenter", "--target", strconv.Itoa(pid), "--user", "--net",
		"--preserve-credentials", "ip", "route").CombinedOutput()
	require.NoError(t, err, "%s", out)
	return string(out)
}

// testOtherVMBranch replays a common flow: the host pushes a branch, the VM works on it,
// the host merges and deletes it and pushes its main branch, the VM keeps working on the
// deleted branch. push, fetch and merge point to the VM's branch, and 'kastl merge <branch>'
// fast-forwards the host's main branch to it.
func testOtherVMBranch(t *testing.T, p *project) {
	main := p.Git("branch", "--show-current")
	p.Git("switch", "-q", "-c", "e2e-wip")
	out := p.Kastl("push")
	assert.Contains(t, out, "the VM has branch "+main+" checked out, so it keeps working there")

	p.Exec("git switch -q e2e-wip && git commit -q --allow-empty -m 'VM first on e2e-wip'")
	p.Kastl("merge", "-y")

	p.Git("switch", "-q", main)
	p.Git("merge", "-q", "--ff-only", "e2e-wip")
	p.Git("branch", "-q", "-d", "e2e-wip")
	out = p.Kastl("push")
	assert.Contains(t, out, "the VM has branch e2e-wip checked out, which the host does not have")

	p.Exec("git commit -q --allow-empty -m 'VM second on kastl'")
	out = p.Kastl("fetch")
	assert.Contains(t, out, "No new commits on vm/"+main)
	assert.Contains(t, out, "1 commit(s) only in the VM on vm/e2e-wip:")
	assert.Contains(t, out, "VM second on kastl")
	assert.NotContains(t, out, "VM first on kastl", "merged into "+main+" already")
	assert.Contains(t, out, "fast-forward "+main+" to it with 'kastl merge e2e-wip'")

	// Without a branch argument merge takes the only VM branch with new commits, and
	// tells how to bring the VM back to the host's branch.
	out = p.Kastl("merge", "-y")
	assert.Contains(t, out, "Nothing new on vm/"+main+"; taking vm/e2e-wip")
	assert.Contains(t, out, "'kastl push --switch' pushes "+main+" and switches the VM to it")
	assert.Equal(t, "VM second on kastl", p.Git("log", "-1", "--format=%s"))
	out = p.Kastl("merge", "-y")
	assert.Contains(t, out, main+" is up to date with vm/"+main)
	assert.NotContains(t, out, "Other VM branches", "nothing left on e2e-wip")

	// Both sides move on: no fast-forward until the VM rebases onto host/<main>.
	p.Exec("git commit -q --allow-empty -m 'VM third on kastl'")
	p.Git("commit", "-q", "--allow-empty", "-m", "Host commit on main")
	p.Kastl("push")
	out = p.Kastl("fetch")
	assert.Contains(t, out, "not based on your "+main+" (diverged)")
	p.Exec("git rebase -q host/" + main)
	out = p.Kastl("fetch")
	assert.Contains(t, out, "fast-forward "+main+" to it with 'kastl merge e2e-wip'")
	p.Kastl("merge", "-y", "e2e-wip")
	assert.Equal(t, "VM third on kastl", p.Git("log", "-1", "--format=%s"))

	// Back to the start: the VM on the host's main branch, nothing left to review.
	// push --switch takes it there, but never over uncommitted work or unmerged commits.
	p.Exec("echo scratch >> README.md")
	out, err := p.KastlErr("push", "--switch")
	require.Error(t, err, "%s", out)
	assert.Contains(t, out, "the VM was not switched: it has uncommitted changes on e2e-wip")
	assert.Equal(t, "e2e-wip", p.Exec("git branch --show-current"))
	// An untracked file is not in the way: a switch leaves it alone.
	p.Exec("git checkout -q README.md && echo scratch > e2e-scratch.txt && git commit -q --allow-empty -m 'VM fourth on kastl'")
	out, err = p.KastlErr("push", "--switch")
	require.Error(t, err, "%s", out)
	assert.Contains(t, out, "its branch e2e-wip has commits that "+main+" lacks")
	assert.Equal(t, "e2e-wip", p.Exec("git branch --show-current"))
	p.Kastl("merge", "-y")
	assert.Equal(t, "VM fourth on kastl", p.Git("log", "-1", "--format=%s"))

	out = p.Kastl("push", "--switch")
	assert.Contains(t, out, "The VM switched from e2e-wip to "+main+" (e2e-wip is kept in the VM).")
	assert.Equal(t, main, p.Exec("git branch --show-current"))
	out = p.Kastl("push", "--switch")
	assert.Contains(t, out, "The VM has "+main+" checked out.")
	assert.Equal(t, "scratch", p.Exec("cat e2e-scratch.txt && rm e2e-scratch.txt"))
	p.Exec("git branch -q -d e2e-wip")
	out = p.Kastl("fetch")
	assert.NotContains(t, out, "only in the VM")
	assert.Equal(t, p.Git("rev-parse", "HEAD"), p.Exec("git rev-parse HEAD"))
}
