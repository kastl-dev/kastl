package agent

import (
	"encoding/binary"
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	// ext4IocResizeFS is EXT4_IOC_RESIZE_FS, _IOW('f', 16, __u64): online resize of a mounted
	// ext4 filesystem to the given number of blocks.
	ext4IocResizeFS = 1<<30 | 8<<16 | 'f'<<8 | 16

	// ext4SuperblockOffset is the byte offset of the ext4 superblock on the device.
	ext4SuperblockOffset = 1024
	// ext4SuperblockSize is the part of the superblock parseExt4Superblock reads.
	ext4SuperblockSize = 1024
	// ext4Magic is s_magic of ext2/3/4.
	ext4Magic = 0xEF53
	// ext4Incompat64Bit is the INCOMPAT_64BIT feature: s_blocks_count_hi is valid.
	ext4Incompat64Bit = 0x80
)

// ext4Superblock holds the superblock fields needed to grow a filesystem.
type ext4Superblock struct {
	Blocks    uint64
	BlockSize uint64
}

// parseExt4Superblock decodes the block count and size of an ext4 superblock
// (fs/ext4/ext4.h, struct ext4_super_block).
func parseExt4Superblock(data []byte) (ext4Superblock, error) {
	if len(data) < ext4SuperblockSize {
		return ext4Superblock{}, fmt.Errorf("superblock too short: %d bytes", len(data))
	}
	le := binary.LittleEndian
	if le.Uint16(data[0x38:]) != ext4Magic {
		return ext4Superblock{}, errors.New("no ext4 superblock")
	}
	logBlockSize := le.Uint32(data[0x18:])
	if logBlockSize > 6 { // 1 KiB << 6 = 64 KiB, the largest ext4 block size.
		return ext4Superblock{}, fmt.Errorf("invalid block size exponent %d", logBlockSize)
	}
	blocks := uint64(le.Uint32(data[0x04:]))
	if le.Uint32(data[0x60:])&ext4Incompat64Bit != 0 {
		blocks |= uint64(le.Uint32(data[0x150:])) << 32
	}
	return ext4Superblock{Blocks: blocks, BlockSize: 1024 << logBlockSize}, nil
}

// growFilesystem extends the ext4 filesystem on device, mounted at mountPoint, to the size
// of the device, as resize2fs does online. The host grows the data disk image when
// vm.dataDisk of the local override gets larger; the filesystem follows on the next boot.
// It returns the filesystem size in bytes before and after (equal if there was nothing to
// grow).
func growFilesystem(mountPoint, device string) (before, after uint64, err error) {
	deviceBytes, sb, err := readDevice(device)
	if err != nil {
		return 0, 0, err
	}
	before = sb.Blocks * sb.BlockSize
	blocks := deviceBytes / sb.BlockSize
	if blocks <= sb.Blocks {
		return before, before, nil // Same size, or smaller: the kernel never shrinks.
	}

	fd, err := unix.Open(mountPoint, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return before, before, fmt.Errorf("open %s: %w", mountPoint, err)
	}
	defer func() {
		_ = unix.Close(fd) // Read-only directory.
	}()

	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), ext4IocResizeFS, uintptr(unsafe.Pointer(&blocks)))
	if errno != 0 {
		return before, before, fmt.Errorf("resize %s from %d to %d blocks: %w", mountPoint, sb.Blocks, blocks, errno)
	}
	return before, blocks * sb.BlockSize, nil
}

// readDevice returns the size of the block device and its ext4 superblock.
func readDevice(device string) (uint64, ext4Superblock, error) {
	fd, err := unix.Open(device, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, ext4Superblock{}, fmt.Errorf("open %s: %w", device, err)
	}
	defer func() {
		_ = unix.Close(fd) // Read-only device.
	}()

	size, err := unix.IoctlGetUint64(fd, unix.BLKGETSIZE64)
	if err != nil {
		return 0, ext4Superblock{}, fmt.Errorf("size of %s: %w", device, err)
	}

	data := make([]byte, ext4SuperblockSize)
	n, err := unix.Pread(fd, data, ext4SuperblockOffset)
	if err != nil {
		return 0, ext4Superblock{}, fmt.Errorf("read superblock of %s: %w", device, err)
	}
	sb, err := parseExt4Superblock(data[:n])
	if err != nil {
		return 0, ext4Superblock{}, fmt.Errorf("%s: %w", device, err)
	}
	return size, sb, nil
}
