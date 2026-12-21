//go:build !windows

package fsutil

import (
	"errors"
	"syscall"
)

// IsHardLinkUnsupported reports whether err indicates that the filesystem does not
// support creating hard links (e.g. exFAT/FAT32, some FUSE/network mounts, or EXDEV).
func IsHardLinkUnsupported(err error) bool {
	return errors.Is(err, syscall.EPERM) ||
		errors.Is(err, syscall.EOPNOTSUPP) ||
		errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.ENOSYS) ||
		errors.Is(err, syscall.EXDEV) ||
		errors.Is(err, errors.ErrUnsupported)
}

// IsCrossDevice reports whether err indicates a cross-device link or rename failure (EXDEV).
func IsCrossDevice(err error) bool {
	return errors.Is(err, syscall.EXDEV)
}
