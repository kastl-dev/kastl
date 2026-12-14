//go:build e2e

package tests

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// localImage is the image TestVMPodman creates in the guest from the guest's own files.
const localImage = "localhost/e2e-local:1"

// TestVMPodman runs rootless podman in a VM without internet. The guest has no registry to
// pull from, so it imports an image from a few of its own files (busybox, musl and the
// alpine release).
func TestVMPodman(t *testing.T) {
	t.Parallel()
	p := newProject(t, "e2e-podman", podmanContainerfile, `
vm:
  cpus: 2
  memory: 1G
  rootDisk: 4G
  dataDisk: 4G
network:
  internet: false
`)

	out := p.Start()
	// The image assigns no subordinate IDs (busybox adduser); the agent does, so the
	// rootless podman below works.
	assert.NotContains(t, out, "warning:")
	assert.Equal(t, "dev:100000:65536", p.Exec("cat /etc/subuid"))
	assert.Equal(t, "dev:100000:65536", p.Exec("cat /etc/subgid"))

	p.Exec("tar -C / -cf - bin lib etc/alpine-release etc/passwd etc/group | podman import -q - " + localImage + " >/dev/null")

	release := p.Exec("podman run --rm --network none " + localImage + " cat /etc/alpine-release")
	assert.True(t, strings.HasPrefix(release, "3.22"), "alpine release %q", release)

	// Build an image on top of the imported one and run it.
	p.Exec("printf 'FROM " + localImage + "\\nRUN echo built > /built\\n' > /tmp/Containerfile && " +
		"podman build -q --network none -t e2e-built -f /tmp/Containerfile /tmp")
	assert.Equal(t, "built", p.Exec("podman run --rm --network none e2e-built cat /built"))

	// Resource limits work for rootless containers: the agent delegates the cgroup
	// controllers to the login user.
	// stderr: podman warns that there is no swap limit (the guest kernel has no swap).
	limits := p.Exec("podman run --rm --network none --memory 64m --cpus 0.5 --pids-limit 50 " + localImage +
		" cat /sys/fs/cgroup/memory.max /sys/fs/cgroup/cpu.max /sys/fs/cgroup/pids.max 2>/dev/null")
	assert.Equal(t, "67108864\n50000 100000\n50", limits)

	// podman stats reads the usage of a running container.
	p.Exec("podman run -d --name e2e-stats --network none --memory 64m " + localImage + " sleep 300 >/dev/null")
	stats := p.Exec("podman stats --no-stream --format '{{.Name}} {{.MemLimit}}' e2e-stats")
	assert.Regexp(t, `^e2e-stats (67108864|67\.1\s?MB)$`, stats)
	p.Exec("podman rm -f -t 0 e2e-stats >/dev/null")

	// Networks use netavark with the nftables driver from the agent's drop-in.
	p.Exec("podman network create e2e-net >/dev/null && podman network rm e2e-net >/dev/null")

	// Restart policies: the agent stops containers on shutdown and starts those with
	// "always" or "unless-stopped" on boot, like podman-restart.service.
	for _, policy := range []string{"always", "unless-stopped", "no"} {
		p.Exec("podman run -d --name e2e-" + policy + " --restart " + policy + " --network none " +
			localImage + " sleep 3000 >/dev/null")
	}
	p.Kastl("stop")
	p.Start()
	// The agent starts them in the background after boot.
	var running string
	assert.Eventually(t, func() bool {
		running = p.Exec("podman ps --format '{{.Names}}' | sort | tr '\\n' ' '")
		return running == "e2e-always e2e-unless-stopped"
	}, 30*time.Second, 500*time.Millisecond, "running containers after restart: %q", running)
}
