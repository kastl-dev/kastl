package inventory

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/kastl-dev/kastl/internal/daemon"
	"github.com/kastl-dev/kastl/internal/state"
)

// gpuClaim is the content of the GPU claim file of a VM (see ClaimGPUs).
type gpuClaim struct {
	// PID is the kastl process that started the VM and holds its CLI lock.
	PID int `json:"pid"`
	// StartTime is the start time of process PID (field 22 of /proc/<pid>/stat, clock ticks
	// since boot): a reused PID has another one.
	StartTime uint64 `json:"startTime"`
	// GPUs are the PCI addresses assigned to the VM.
	GPUs []string `json:"gpus"`
}

// GPUClaimFile returns the file in which a starting VM records the GPUs it was assigned.
func GPUClaimFile(paths state.Paths) string { return filepath.Join(paths.Runtime, "gpu-claim.json") }

// gpuLockPath returns the host-wide lock serializing GPU assignment.
func gpuLockPath(roots state.Roots) string { return filepath.Join(roots.Data, ".gpu.lock") }

// LockGPUs acquires the host-wide lock that GPU assignment holds from reading GPUsInUse
// until ClaimGPUs recorded the choice, so two concurrent starts cannot pick the same GPU.
func LockGPUs(roots state.Roots) (*state.Lock, error) {
	return state.AcquireLock(gpuLockPath(roots))
}

// ClaimGPUs records addresses as assigned to the VM at paths by this process, which must
// hold the VM's CLI lock (state.Paths.LockVM) and LockGPUs. The claim counts in GPUsInUse
// as long as this process lives; the start removes it (ClaimGPUs without addresses) when it
// ends, by then the daemon spec of a booted VM names the GPUs. A claim left behind by a
// killed start counts no more once its process is gone (PID and start time, so a reused
// PID does not revive it).
func ClaimGPUs(paths state.Paths, addresses []string) error {
	path := GPUClaimFile(paths)
	if len(addresses) == 0 {
		err := os.Remove(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove GPU claim: %w", err)
		}
		return nil
	}
	pid := os.Getpid()
	startTime, err := processStartTime(pid)
	if err != nil {
		return fmt.Errorf("record GPU claim: %w", err)
	}
	err = os.MkdirAll(paths.Runtime, 0o700)
	if err != nil {
		return fmt.Errorf("create runtime directory %s: %w", paths.Runtime, err)
	}
	err = state.WriteJSON(path, gpuClaim{PID: pid, StartTime: startTime, GPUs: addresses})
	if err != nil {
		return fmt.Errorf("record GPU claim: %w", err)
	}
	return nil
}

// GPUsInUse returns the GPUs (PCI addresses) of VMs that hold or are about to hold them,
// mapped to the VM name: those in the daemon spec of a running VM or of a VM whose
// cloud-hypervisor still runs without its daemon (StrayVMM), and those claimed by a start
// in progress (ClaimGPUs). VMs whose PID file or spec cannot be read or parsed (e.g. a spec
// of another kastl version) are skipped: VFIO refuses a second user of a GPU anyway, this
// only names the VM holding it.
func GPUsInUse(roots state.Roots) (map[string]string, error) {
	names, err := roots.Names()
	if err != nil {
		return nil, err
	}
	inUse := map[string]string{}
	for _, name := range names {
		paths := roots.Paths(name)
		for _, address := range append(specGPUs(paths), claimedGPUs(paths)...) {
			inUse[address] = name
		}
	}
	return inUse, nil
}

// specGPUs returns the GPUs in the daemon spec of the VM at paths if its daemon or a
// cloud-hypervisor left behind by a crashed daemon runs. Nothing otherwise, and nothing if
// the PID file or the spec cannot be read (see GPUsInUse).
func specGPUs(paths state.Paths) []string {
	pid, err := daemon.RunningPID(paths.PIDFile())
	if err != nil {
		return nil // Unclear: VFIO refuses a second user anyway.
	}
	if pid == 0 && StrayVMM(paths) == 0 {
		return nil
	}
	var spec daemon.Spec
	err = state.ReadJSON(paths.DaemonSpec(), &spec)
	if err != nil {
		return nil // Missing, or of another kastl version: VFIO refuses a second user anyway.
	}
	return spec.VM.GPUs
}

// claimedGPUs returns the GPUs of the VM's claim file if the claim is live: the claiming
// process still runs (same PID and start time). A stale claim (the start was killed) counts
// as nothing; an unreadable one as well, it is written atomically by kastl itself.
//
// The VM's CLI lock is not probed: taking it even briefly would make a concurrent kastl
// command on that VM fail (LockVM does not wait). The claimer holds it for its whole start
// and removes the claim when the start ends.
func claimedGPUs(paths state.Paths) []string {
	var claim gpuClaim
	err := state.ReadJSON(GPUClaimFile(paths), &claim)
	if err != nil || claim.PID <= 0 || claim.StartTime == 0 || len(claim.GPUs) == 0 {
		return nil
	}
	startTime, err := processStartTime(claim.PID)
	if err != nil || startTime != claim.StartTime {
		return nil // Gone, or the PID belongs to another process now.
	}
	return slices.Clone(claim.GPUs)
}

// processStartTime returns the start time of process pid in clock ticks since boot.
func processStartTime(pid int) (uint64, error) {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, fmt.Errorf("read status of process %d: %w", pid, err)
	}
	return parseStartTime(stat)
}

// parseStartTime returns field 22 (starttime) of the content of /proc/<pid>/stat.
func parseStartTime(stat []byte) (uint64, error) {
	// The fields follow the command name in parentheses, which may itself contain ")" and
	// spaces; field 3 (state) is the first after it.
	end := bytes.LastIndexByte(stat, ')')
	if end < 0 {
		return 0, errors.New("parse process status: no command name")
	}
	fields := strings.Fields(string(stat[end+1:]))
	const startTimeIndex = 22 - 3
	if len(fields) <= startTimeIndex {
		return 0, fmt.Errorf("parse process status: %d fields after the command name", len(fields))
	}
	startTime, err := strconv.ParseUint(fields[startTimeIndex], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse process start time: %w", err)
	}
	return startTime, nil
}
