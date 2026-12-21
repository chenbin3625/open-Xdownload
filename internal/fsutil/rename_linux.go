//go:build linux

package fsutil

import (
	"errors"
	"syscall"

	"golang.org/x/sys/unix"
)

// RenameNoReplace atomically renames oldPath to newPath without replacing an existing target.
// Returns ErrNoReplaceUnsupported when the kernel or filesystem does not support RENAME_NOREPLACE.
func RenameNoReplace(oldPath string, newPath string) error {
	err := unix.Renameat2(unix.AT_FDCWD, oldPath, unix.AT_FDCWD, newPath, unix.RENAME_NOREPLACE)
	if err == nil {
		return nil
	}
	if errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ENOTSUP) {
		return ErrNoReplaceUnsupported
	}
	return err
}
