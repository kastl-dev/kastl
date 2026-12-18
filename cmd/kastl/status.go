package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/desertbit/grumble"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/daemon"
	"github.com/kastl-dev/kastl/internal/egress"
	"github.com/kastl-dev/kastl/internal/inventory"
	"github.com/kastl-dev/kastl/internal/sshcfg"
	"github.com/kastl-dev/kastl/internal/state"
	"github.com/kastl-dev/kastl/internal/termsafe"
	"github.com/kastl-dev/kastl/internal/vm"
)

// registerStatus adds the status command.
func registerStatus(app *grumble.App) {
	app.AddCommand(&grumble.Command{
		Name:      "status",
		Help:      "show the kastl VM status",
		HelpGroup: groupLifecycle,
		Run: func(c *grumble.Context) error {
			ws, err := loadWorkspace(vmFlag(c))
			if err != nil {
				return err
			}
			return ws.status()
		},
	})
}

// printOverride prints the local override of the VM, if any.
func (w *workspace) printOverride() {
	switch {
	case w.OverrideErr != nil:
		fmt.Printf("Override:  INVALID: %v\n", w.OverrideErr)
	case w.Override != nil:
		fmt.Printf("Override:  %s (%s)\n", w.overrideSummary(), w.OverridePath)
	}
}

// status prints the state of the VM and its host files.
func (w *workspace) status() error {
	fmt.Printf("VM:        %s\n", w.ID)

	_, err := os.Stat(w.Paths.RootDisk())
	switch {
	case err == nil:
		fmt.Printf("Root disk: %s\n", w.Paths.RootDisk())
	case errors.Is(err, os.ErrNotExist):
		fmt.Println("Root disk: not built (run 'kastl build')")
	default:
		return fmt.Errorf("stat root disk: %w", err)
	}
	imageInfo, err := w.imageInfo()
	if err == nil {
		changed, err := w.Paths.ImageHomeChanged(imageInfo.HomeHash)
		if err != nil {
			return err
		}
		if changed {
			fmt.Printf("Warning:   %s\n", imageHomeWarning)
		}
	}

	pid, err := w.runningPID()
	if err != nil {
		return err
	}
	w.printOverride()
	res := inventory.ReadResources(w.Paths, w.ID, w.Dir, pid != 0)
	if pid == 0 {
		fmt.Println("State:     stopped")
		fmt.Printf("Resources: %s (configured)\n", formatResources(res))
		printLogs(os.Stdout, w.Paths)
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	vmState, err := vm.NewClient(w.Paths.APISocket()).State(ctx)
	if err != nil {
		vmState = "unknown (" + err.Error() + ")"
	}
	fmt.Printf("State:     running (daemon pid %d, vm %s)\n", pid, termsafe.Line(vmState))
	unit := daemon.UnitOf(pid)
	if unit != "" {
		fmt.Printf("Unit:      %s (systemd user unit, shuts down cleanly with the host)\n", unit)
	} else {
		fmt.Println("Unit:      none (detached process, run 'kastl stop' before shutting down the host)")
	}
	usage := ""
	if res.RSSBytes > 0 {
		usage = fmt.Sprintf(", host uses %s", humanBytes(res.RSSBytes))
	}
	fmt.Printf("Resources: %s%s\n", formatResources(res), usage)
	pending := res.PendingChanges()
	if len(pending) > 0 {
		fmt.Printf("Pending:   %s (run 'kastl restart' to apply)\n", strings.Join(pending, ", "))
	}

	// What the running VM was started with; config changes are listed under Pending.
	internet := internetSummary(w.Cfg.Network)
	credentials, hostPorts := configCredentials(w.Cfg), w.Cfg.Network.HostPorts
	var spec daemon.Spec
	specErr := state.ReadJSON(w.Paths.DaemonSpec(), &spec)
	if specErr == nil {
		internet = runningInternetSummary(spec)
		credentials, hostPorts = nil, spec.HostPorts
		if spec.Egress != nil {
			credentials = spec.Egress.Credentials
		}
	}
	fmt.Printf("Internet:  %s\n", internet)
	for _, line := range allowHostLines(res.AllowHosts) {
		fmt.Printf("Allowed:   %s\n", line)
	}
	var proxyStatus *egress.Status
	if specErr == nil && spec.Egress != nil {
		status, err := egress.ReadStatus(w.Paths.EgressStatusFile())
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: %v\n", err)
		} else {
			proxyStatus = &status
		}
	}
	for _, line := range egressStatusLines(credentials, hostPorts, proxyStatus, time.Now()) {
		fmt.Println(line)
	}
	port, err := w.sshPort()
	if err != nil {
		return err
	}
	fmt.Printf("SSH:       %s (127.0.0.1:%d)\n", sshcfg.Alias(w.ID), port)
	forwards := make([]daemon.Forward, 0, len(w.Cfg.Network.ForwardPorts))
	for _, port := range w.Cfg.Network.ForwardPorts {
		forwards = append(forwards, daemon.Forward{HostPort: port, GuestPort: port})
	}
	if specErr == nil { // The ports the running VM listens on.
		forwards = slices.DeleteFunc(slices.Clone(spec.Forwards), func(fwd daemon.Forward) bool {
			return fwd.GuestPort == sshGuestPort
		})
	}
	for _, line := range forwardLines(forwards) {
		fmt.Printf("Forward:   %s\n", line)
	}
	for _, m := range mountInfos(w.Cfg.Mounts, w.Dir) {
		mode := "rw"
		if m.ReadOnly {
			mode = "ro"
		}
		// Mount paths come from the untrusted repository config.
		fmt.Printf("Mount:     %s -> %s (%s)\n", termsafe.Line(m.Source), termsafe.Line(m.Target), mode)
	}
	runtimeMounts, err := daemon.ReadRuntimeMounts(w.Paths.RuntimeMountsFile())
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: %v\n", err)
	}
	for _, m := range runtimeMounts { // Written by the daemon, from host paths.
		fmt.Printf("Mount:     %s -> %s (ro, kastl mount: until the VM stops)\n", termsafe.Line(m.Source), termsafe.Line(m.Target))
	}

	info, err := w.guestInfo()
	if err == nil {
		fmt.Printf("Repo:      %s\n", termsafe.Line(info.RepoPath)) // Reported by the guest.
	}
	printLogs(os.Stdout, w.Paths)
	warnings, err := daemon.ReadWarnings(w.Paths.DaemonWarnings())
	if err != nil {
		return err
	}
	for _, warning := range warnings {
		// Written by the host daemon, but may quote untrusted share paths.
		fmt.Printf("Warning:   %s\n", termsafe.Line(warning))
	}
	return nil
}

// internetSummary describes the outbound network access of the config, e.g. "enabled
// (private networks blocked except 100.64.12.34/32, git.intern)" or "only github.com,
// *.npmjs.org (private networks blocked)".
func internetSummary(network config.Network) string {
	if !network.InternetEnabled() {
		return "disabled"
	}
	access := "enabled"
	if len(network.InternetHosts) > 0 {
		access = "only " + termsafe.Line(hostListSummary(network.InternetHosts)) // Validated, but from the VM.
	}
	allowed := make([]string, 0, len(network.AllowPrivate)+len(network.AllowHosts))
	for _, prefix := range network.AllowPrivate {
		allowed = append(allowed, prefix.String())
	}
	allowed = append(allowed, network.AllowHosts...)
	if len(allowed) == 0 {
		return access + " (private networks blocked)"
	}
	return access + " (private networks blocked except " + strings.Join(allowed, ", ") + ")"
}

// maxListedHosts bounds the hosts internetSummary names.
const maxListedHosts = 6

// hostListSummary names the hosts of the lists of network.internet (a host must be on each).
func hostListSummary(lists [][]string) string {
	if len(lists) > 1 {
		return "hosts on both the repository's and the override's list"
	}
	hosts := lists[0]
	if len(hosts) <= maxListedHosts {
		return strings.Join(hosts, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(hosts[:maxListedHosts], ", "), len(hosts)-maxListedHosts)
}

// runningInternetSummary describes the outbound network access of the running VM started
// with spec, like internetSummary: the exceptions it was started with, not those of the
// config, which apply only after a restart (see "Pending").
func runningInternetSummary(spec daemon.Spec) string {
	network := config.Network{
		Internet:     &config.Internet{Enabled: spec.VM.PasstSocket != "" || spec.Egress != nil},
		AllowPrivate: spec.AllowPrivate,
		AllowHosts:   slices.Sorted(maps.Keys(spec.AllowHosts)),
	}
	if spec.Egress != nil {
		network.InternetHosts = spec.Egress.Hosts
	}
	return internetSummary(network)
}

// allowHostLines describes the host names of network.allowPrivate of a running VM with the
// addresses they were resolved to at its start, e.g. "git.intern → 100.92.1.5".
func allowHostLines(hosts map[string][]netip.Addr) []string {
	lines := make([]string, 0, len(hosts))
	for _, host := range slices.Sorted(maps.Keys(hosts)) {
		if len(hosts[host]) == 0 {
			lines = append(lines, host+" → no usable address at start (blocked)")
			continue
		}
		addrs := make([]string, 0, len(hosts[host]))
		for _, addr := range hosts[host] {
			addrs = append(addrs, addr.String())
		}
		lines = append(lines, host+" → "+strings.Join(addrs, ", "))
	}
	return lines
}

// forwardLines describes forwards, runs of consecutive host and guest ports as one range,
// e.g. "127.0.0.1:3000-3010 -> guest:3000-3010".
func forwardLines(forwards []daemon.Forward) []string {
	var lines []string
	for i := 0; i < len(forwards); {
		end := i
		for end+1 < len(forwards) &&
			forwards[end+1].HostPort == forwards[end].HostPort+1 &&
			forwards[end+1].GuestPort == forwards[end].GuestPort+1 {
			end++
		}
		if end > i {
			lines = append(lines, fmt.Sprintf("127.0.0.1:%d-%d -> guest:%d-%d",
				forwards[i].HostPort, forwards[end].HostPort, forwards[i].GuestPort, forwards[end].GuestPort))
		} else {
			lines = append(lines, fmt.Sprintf("127.0.0.1:%d -> guest:%d", forwards[i].HostPort, forwards[i].GuestPort))
		}
		i = end + 1
	}
	return lines
}

// printLogs prints the paths of the daemon and console logs of the current or last boot
// and of the boot before (kastl start keeps those as *.prev), the ones that exist.
func printLogs(out io.Writer, paths state.Paths) {
	line := func(label string, files ...string) {
		var existing []string
		for _, file := range files {
			_, err := os.Stat(file)
			if err == nil {
				existing = append(existing, file)
			}
		}
		if len(existing) > 0 {
			_, _ = fmt.Fprintf(out, "%-10s %s\n", label, strings.Join(existing, ", ")) // Terminal output.
		}
	}
	line("Logs:", paths.DaemonLog(), paths.ConsoleLog())
	line("Prev logs:", paths.PreviousDaemonLog(), paths.PreviousConsoleLog())
}
