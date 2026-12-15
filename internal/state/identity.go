package state

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/kastl-dev/kastl/internal/config"
)

// maxIDSuffix bounds the search for a free VM ID (name, name-2, …).
const maxIDSuffix = 1000

// ResolveID returns the VM ID of the workspace. A VM already bound to the workspace keeps
// its ID (even if the config name changed). Otherwise the first free ID of name, name-2,
// name-3, … is returned; IDs bound to other workspaces are never reused.
//
// This lets several clones of the same repository (same config name) have their own VMs,
// and a renamed config can never take over another project's VM.
func (r Roots) ResolveID(name, workspaceDir string) (string, error) {
	bound, err := r.BoundIDs(workspaceDir)
	if err != nil {
		return "", err
	}
	switch len(bound) {
	case 0:
	case 1:
		return bound[0], nil
	default:
		// Possible if a bound folder was later replaced by a symlink to another bound
		// folder. Picking one would silently switch VMs.
		return "", fmt.Errorf("%w: %s is bound to the VMs %s; keep one with 'kastl destroy --vm <id>' on the others",
			ErrSeveralVMs, CanonicalWorkspace(workspaceDir), strings.Join(bound, ", "))
	}

	for i := 1; i <= maxIDSuffix; i++ {
		id := name
		if i > 1 {
			id = name + "-" + strconv.Itoa(i)
		}
		bound, err := r.Paths(id).Workspace()
		if err != nil {
			return "", err
		}
		if bound == "" {
			return id, nil
		}
	}
	return "", fmt.Errorf("no free VM ID for %q", name)
}

// ErrSeveralVMs reports a workspace bound to more than one VM (see ResolveID).
var ErrSeveralVMs = errors.New("project folder bound to several VMs")

// BoundIDs returns the IDs of the VMs bound to the workspace (compared canonically), sorted.
// Normally there is at most one.
func (r Roots) BoundIDs(workspaceDir string) ([]string, error) {
	ws := CanonicalWorkspace(workspaceDir)
	names, err := r.Names()
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, id := range names {
		bound, err := r.Paths(id).Workspace()
		if err != nil {
			return nil, err
		}
		if bound != "" && CanonicalWorkspace(bound) == ws {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// AbandonedVM is a VM whose bound workspace directory no longer exists.
type AbandonedVM struct {
	// ID is the VM ID.
	ID string
	// Workspace is the directory the VM is still bound to.
	Workspace string
}

// AbandonedIDs returns the existing VMs with the IDs name, name-2, name-3, … (any suffix,
// also behind destroyed ones) whose bound workspace directory no longer exists, ordered by
// suffix. A new workspace with such a VM was most likely moved: the old VM keeps its
// binding and is not reused.
func (r Roots) AbandonedIDs(name string) ([]AbandonedVM, error) {
	names, err := r.Names()
	if err != nil {
		return nil, err
	}

	type candidate struct {
		id     string
		suffix int
	}
	var candidates []candidate
	for _, id := range names {
		suffix, ok := idSuffix(name, id)
		if ok {
			candidates = append(candidates, candidate{id: id, suffix: suffix})
		}
	}
	slices.SortFunc(candidates, func(a, b candidate) int { return a.suffix - b.suffix })

	var abandoned []AbandonedVM
	for _, c := range candidates {
		bound, err := r.Paths(c.id).Workspace()
		if err != nil {
			return nil, err
		}
		if bound == "" {
			continue
		}
		_, err = os.Stat(bound)
		if errors.Is(err, os.ErrNotExist) {
			abandoned = append(abandoned, AbandonedVM{ID: c.id, Workspace: bound})
		}
	}
	return abandoned, nil
}

// idSuffix reports whether id is one of the IDs ResolveID hands out for name (name,
// name-2, …, name-maxIDSuffix) and returns its suffix (1 for name itself).
func idSuffix(name, id string) (int, bool) {
	if id == name {
		return 1, true
	}
	rest, ok := strings.CutPrefix(id, name+"-")
	if !ok || rest == "" || rest[0] == '0' {
		return 0, false
	}
	suffix, err := strconv.Atoi(rest)
	if err != nil || suffix < 2 || suffix > maxIDSuffix || strconv.Itoa(suffix) != rest {
		return 0, false
	}
	return suffix, true
}

// ClaimID resolves the VM ID of the workspace and binds the VM to it. Resolving and
// binding happen under the roots-level lock, so two workspaces (e.g. clones started at the
// same time) can never claim the same ID.
func (r Roots) ClaimID(name, workspaceDir string) (id string, err error) {
	lock, err := r.lock()
	if err != nil {
		return "", err
	}
	defer func() {
		err = errors.Join(err, lock.Release())
	}()

	id, err = r.ResolveID(name, workspaceDir)
	if err != nil {
		return "", err
	}

	paths := r.Paths(id)
	err = paths.Ensure()
	if err != nil {
		return "", err
	}
	err = paths.BindWorkspace(workspaceDir)
	if err != nil {
		return "", err
	}
	return id, nil
}

// SSHPortFile returns the file storing the allocated SSH port.
func (p Paths) SSHPortFile() string { return filepath.Join(p.Data, "ssh_port") }

// StoredSSHPort returns the allocated SSH port of the VM, or 0 if none is stored.
func (p Paths) StoredSSHPort() (int, error) {
	data, err := os.ReadFile(p.SSHPortFile())
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", p.SSHPortFile(), err)
	}
	port, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || port < 1 || port > 65535 {
		return 0, nil // Corrupt file: allocate again.
	}
	return port, nil
}

// AllocatePort returns the stored SSH port of the VM or allocates a new one: starting at
// preferred within [first, end), the first port that is not in exclude (the VM's own
// forwarded ports), not reserved by another VM (see reservedPorts) and currently free on
// 127.0.0.1. The result is stored, so the VM keeps its port. A stored port that is in
// exclude (a forwarded port was added later) is replaced.
// Allocation runs under the roots-level lock, so concurrent kastl processes never pick the same port.
func (r Roots) AllocatePort(id string, preferred, first, end int, exclude []int) (port int, err error) {
	paths := r.Paths(id)
	port, err = paths.StoredSSHPort()
	if err != nil || port != 0 && !slices.Contains(exclude, port) {
		return port, err
	}

	lock, err := r.lock()
	if err != nil {
		return 0, err
	}
	defer func() {
		err = errors.Join(err, lock.Release())
	}()

	// Another process may have allocated the port while waiting for the lock.
	port, err = paths.StoredSSHPort()
	if err != nil || port != 0 && !slices.Contains(exclude, port) {
		return port, err
	}

	taken, err := r.reservedPorts(id)
	if err != nil {
		return 0, err
	}
	for _, p := range exclude {
		taken[p] = true
	}

	size := end - first
	for i := 0; i < size; i++ {
		candidate := first + (preferred-first+i)%size
		if taken[candidate] || !PortFree(candidate) {
			continue
		}
		err = os.MkdirAll(paths.Data, 0o700)
		if err != nil {
			return 0, fmt.Errorf("create %s: %w", paths.Data, err)
		}
		err = WriteFileAtomic(paths.SSHPortFile(), []byte(strconv.Itoa(candidate)+"\n"), 0o600)
		if err != nil {
			return 0, err
		}
		return candidate, nil
	}
	return 0, fmt.Errorf("no free SSH port in %d-%d", first, end-1)
}

// reservedPorts returns the host ports other VMs than id use or may use while stopped: their
// stored SSH ports and, from their local overrides, ssh.port and the extra forwarded ports.
// Repository configs of other workspaces are not read (they are untrusted and may be gone);
// their explicit ports are only caught by the PortFree check while the VM runs.
func (r Roots) reservedPorts(id string) (map[int]bool, error) {
	names, err := r.Names()
	if err != nil {
		return nil, err
	}
	taken := make(map[int]bool, len(names))
	for _, other := range names {
		if other == id {
			continue
		}
		port, err := r.Paths(other).StoredSSHPort()
		if err != nil {
			return nil, err
		}
		if port != 0 {
			taken[port] = true
		}

		override, _, err := config.LoadOverride(other)
		if err != nil || override == nil {
			continue // Best effort: an invalid override only blocks its own VM.
		}
		if override.SSH.Port != 0 {
			taken[override.SSH.Port] = true
		}
		for _, forwarded := range override.Network.ForwardPorts {
			taken[forwarded] = true
		}
	}
	return taken, nil
}

// PortFree reports whether a TCP port can currently be bound on 127.0.0.1.
func PortFree(port int) bool {
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return false
	}
	_ = ln.Close() // Only probing.
	return true
}

// OtherVMPorts returns the host ports kastl's VMs other than id use: their reserved ports
// (reservedPorts) and the forwards in the daemon specs of running ones, which include the
// forwarded ports of their repository configs. network.hostPorts must not lead into another
// VM. running reports whether the daemon of a VM runs (daemon.Running): the spec stays in
// the runtime directory when a VM stops, and its ports are the host's again then.
func (r Roots) OtherVMPorts(id string, running func(Paths) bool) (map[int]bool, error) {
	taken, err := r.reservedPorts(id)
	if err != nil {
		return nil, err
	}
	names, err := r.Names()
	if err != nil {
		return nil, err
	}
	for _, other := range names {
		if other == id {
			continue
		}
		paths := r.Paths(other)
		if !running(paths) {
			continue // Stopped: its reserved ports still count.
		}
		var spec struct {
			Forwards []struct {
				HostPort int `json:"hostPort"`
			} `json:"forwards"`
		}
		err := ReadJSON(paths.DaemonSpec(), &spec)
		if err != nil {
			continue // Unreadable: its reserved ports still count.
		}
		for _, forward := range spec.Forwards {
			taken[forward.HostPort] = true
		}
	}
	return taken, nil
}
