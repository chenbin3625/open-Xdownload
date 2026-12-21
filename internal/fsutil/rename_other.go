//go:build !linux && !darwin

package fsutil

// RenameNoReplace is unavailable on this platform and always returns ErrNoReplaceUnsupported.
func RenameNoReplace(string, string) error {
	return ErrNoReplaceUnsupported
}
