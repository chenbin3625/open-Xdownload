package fsutil

import (
	"errors"
	"os"
	"strings"
	"syscall"
	"unicode/utf8"
)

// ErrNoReplaceUnsupported reports that the platform or filesystem does not support
// atomic no-replace renames (renameat2 with RENAME_NOREPLACE).
var ErrNoReplaceUnsupported = errors.New("RENAME_NOREPLACE unsupported")

// IsHardLinkUnsupported reports whether err indicates that the filesystem does not
// support creating hard links (e.g. exFAT/FAT32, some FUSE/network mounts, or EXDEV).
func IsHardLinkUnsupported(err error) bool {
	return errors.Is(err, syscall.EPERM) ||
		errors.Is(err, syscall.EOPNOTSUPP) ||
		errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.ENOSYS) ||
		errors.Is(err, syscall.EXDEV)
}

// PublishNoReplace attempts to move tempPath to candidate without overwriting an
// existing file. It tries RenameNoReplace first and falls back to reserving
// candidate with O_CREAT|O_EXCL before renaming tempPath over the reservation.
//
// Returns (false, nil) when candidate already exists.
func PublishNoReplace(tempPath string, candidate string) (bool, error) {
	if err := RenameNoReplace(tempPath, candidate); err == nil {
		return true, nil
	} else if os.IsExist(err) {
		return false, nil
	} else if !errors.Is(err, ErrNoReplaceUnsupported) {
		return false, err
	}
	reservation, err := os.OpenFile(candidate, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return false, nil
		}
		return false, err
	}
	if err := reservation.Close(); err != nil {
		_ = os.Remove(candidate)
		return false, err
	}
	if err := os.Rename(tempPath, candidate); err != nil {
		_ = os.Remove(candidate)
		return false, err
	}
	return true, nil
}

// IsWindowsReservedName reports whether name (case-insensitive, without extension)
// is a Windows reserved device name: CON, PRN, AUX, NUL, CONIN$, CONOUT$,
// COM1-COM9, or LPT1-LPT9.
func IsWindowsReservedName(name string) bool {
	if len(name) == 0 {
		return false
	}
	switch len(name) {
	case 3:
		switch strings.ToUpper(name) {
		case "CON", "PRN", "AUX", "NUL":
			return true
		}
	case 4:
		upper := strings.ToUpper(name)
		if strings.HasPrefix(upper, "COM") || strings.HasPrefix(upper, "LPT") {
			return upper[3] >= '1' && upper[3] <= '9'
		}
	case 6:
		return strings.ToUpper(name) == "CONIN$"
	case 7:
		return strings.ToUpper(name) == "CONOUT$"
	}
	return false
}

// TruncateUTF8Bytes truncates value to at most maxBytes bytes without splitting
// a UTF-8 rune boundary. Runs in O(1) time.
func TruncateUTF8Bytes(value string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(value) <= maxBytes {
		return value
	}
	for maxBytes > 0 && !utf8.RuneStart(value[maxBytes]) {
		maxBytes--
	}
	return value[:maxBytes]
}
