//go:build windows

package fsutil

import (
	"errors"
	"syscall"
)

const (
	errWindowsInvalidFunction = syscall.Errno(1)  // ERROR_INVALID_FUNCTION
	errWindowsNotSameDevice   = syscall.Errno(17) // ERROR_NOT_SAME_DEVICE
	errWindowsNotSupported    = syscall.Errno(50) // ERROR_NOT_SUPPORTED
)

// IsHardLinkUnsupported reports whether err indicates that the filesystem does not
// support creating hard links (e.g. FAT32/exFAT, some network mounts, or cross-volume).
func IsHardLinkUnsupported(err error) bool {
	return errors.Is(err, errWindowsInvalidFunction) ||
		errors.Is(err, errWindowsNotSupported) ||
		errors.Is(err, errWindowsNotSameDevice) ||
		errors.Is(err, errors.ErrUnsupported)
}

// IsCrossDevice reports whether err indicates a cross-volume link or rename failure
// (ERROR_NOT_SAME_DEVICE).
func IsCrossDevice(err error) bool {
	return errors.Is(err, errWindowsNotSameDevice)
}
