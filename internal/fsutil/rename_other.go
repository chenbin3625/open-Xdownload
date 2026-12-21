//go:build !linux

package fsutil

// RenameNoReplace is unavailable on non-Linux platforms and always returns ErrNoReplaceUnsupported.
func RenameNoReplace(string, string) error {
	return ErrNoReplaceUnsupported
}
