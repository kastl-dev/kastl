package agent

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	// zramDevice is the zram block device the kernel creates at boot (one by default,
	// zram.num_devices).
	zramDevice = "zram0"
	// zramSwapPriority is the swap priority of the zram device (only swap there is).
	zramSwapPriority = 100
	// zramMemoryDivisor sets the zram size to this fraction of the guest memory: at the typical
	// compression of 2–3× it adds roughly half the memory again, while the guest can still
	// run out of memory (and the OOM killer act) instead of thrashing indefinitely.
	zramMemoryDivisor = 2
	// zramMinPages is the smallest device worth setting up; the kernel needs at least
	// 10 pages for a swap area.
	zramMinPages = 64

	// swapSignature marks a version 1 swap area in the last 10 bytes of its first page.
	swapSignature = "SWAPSPACE2"
	// swapHeaderInfoOffset is the offset of the swap header fields after the boot block
	// (union swap_header in include/linux/swap.h).
	swapHeaderInfoOffset = 1024
	// swapFlagPrefer tells swapon to use the priority in the low bits (SWAP_FLAG_PREFER).
	swapFlagPrefer = 0x8000
	// swapFlagPrioMask masks the priority bits (SWAP_FLAG_PRIO_MASK).
	swapFlagPrioMask = 0x7fff
)

// errZramUnavailable is returned when the kernel has no zram device (custom vm.kernel).
var errZramUnavailable = errors.New("no zram device")

// zramSwap configures the zram device as swap. The paths and the swapon call are fields
// so tests can run without a kernel.
type zramSwap struct {
	// sysBlock is the directory holding the block devices in sysfs (/sys/block).
	sysBlock string
	// devDir is the directory holding the device nodes (/dev).
	devDir string
	// pageSize is the size of a memory page and the swap header.
	pageSize int
	// swapon enables a swap area (the swapon system call).
	swapon func(path string, flags int) error
}

// setupZramSwap sets up compressed swap in RAM, sized to half the guest memory. The kernel
// compresses cold anonymous pages there instead of only being able to drop page cache, so
// memory peaks (linkers, builds, nested VMs) do not end in the OOM killer as quickly.
// Nothing is written to a disk. A kernel without zram is not an error: the function returns
// errZramUnavailable.
func setupZramSwap() error {
	var info unix.Sysinfo_t
	err := unix.Sysinfo(&info)
	if err != nil {
		return fmt.Errorf("read memory size: %w", err)
	}
	z := zramSwap{
		sysBlock: "/sys/block",
		devDir:   "/dev",
		pageSize: os.Getpagesize(),
		swapon:   swapon,
	}
	return z.setup(uint64(info.Totalram) * uint64(info.Unit))
}

// setup sizes the zram device for memoryBytes of guest memory, writes a swap header and
// enables it with the kernel's default compression (zstd in kastl's kernel).
func (z zramSwap) setup(memoryBytes uint64) error {
	dir := filepath.Join(z.sysBlock, zramDevice)
	_, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return errZramUnavailable
	}
	if err != nil {
		return fmt.Errorf("stat %s: %w", dir, err)
	}

	pageSize := uint64(z.pageSize)
	pages := memoryBytes / zramMemoryDivisor / pageSize
	if pages < zramMinPages {
		return fmt.Errorf("guest memory of %d bytes too small for zram", memoryBytes)
	}
	size := pages * pageSize

	err = writeExisting(filepath.Join(dir, "disksize"), strconv.FormatUint(size, 10))
	if err != nil {
		return fmt.Errorf("set %s size: %w", zramDevice, err)
	}

	dev := filepath.Join(z.devDir, zramDevice)
	err = writeExisting(dev, string(swapHeader(z.pageSize, pages)))
	if err != nil {
		return fmt.Errorf("write swap header: %w", err)
	}

	err = z.swapon(dev, swapFlagPrefer|(zramSwapPriority&swapFlagPrioMask))
	if err != nil {
		return fmt.Errorf("swapon %s: %w", dev, err)
	}
	return nil
}

// swapHeader returns the first page of a version 1 swap area with the given number of
// pages, as mkswap writes it (without UUID and label, which nothing here uses).
func swapHeader(pageSize int, pages uint64) []byte {
	header := make([]byte, pageSize)
	info := header[swapHeaderInfoOffset:]
	// The kernel reads the fields in native byte order; kastl only runs on x86_64.
	binary.LittleEndian.PutUint32(info[0:], 1)               // version
	binary.LittleEndian.PutUint32(info[4:], uint32(pages-1)) // last_page
	binary.LittleEndian.PutUint32(info[8:], 0)               // nr_badpages
	copy(header[pageSize-len(swapSignature):], swapSignature)
	return header
}

// swapon enables the swap area at path (golang.org/x/sys has no wrapper).
func swapon(path string, flags int) error {
	p, err := unix.BytePtrFromString(path)
	if err != nil {
		return err
	}
	_, _, errno := unix.Syscall(unix.SYS_SWAPON, uintptr(unsafe.Pointer(p)), uintptr(flags), 0)
	if errno != 0 {
		return errno
	}
	return nil
}
