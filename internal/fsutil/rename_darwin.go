//go:build darwin

package fsutil

import (
	"errors"
	"syscall"

	"golang.org/x/sys/unix"
)

// RenameNoReplace atomically renames oldPath to newPath without replacing an existing target
// using macOS renameatx_np(RENAME_EXCL).
// Returns ErrNoReplaceUnsupported when the filesystem does not support RENAME_EXCL.
func RenameNoReplace(oldPath string, newPath string) error {
	err := unix.RenameatxNp(unix.AT_FDCWD, oldPath, unix.AT_FDCWD, newPath, unix.RENAME_EXCL)
	if err == nil {
		return nil
	}
	if errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ENOTSUP) {
		return ErrNoReplaceUnsupported
	}
	return err
}
