//go:build !windows

package fsutil

import (
	"fmt"
	"os"
	"syscall"
	"testing"
)

func TestIsHardLinkUnsupportedUnix(t *testing.T) {
	for _, err := range []error{syscall.EPERM, syscall.EOPNOTSUPP, syscall.ENOTSUP, syscall.ENOSYS, syscall.EXDEV} {
		if !IsHardLinkUnsupported(err) {
			t.Fatalf("expected %v to be unsupported", err)
		}
		wrapped := &os.LinkError{Op: "link", Old: "a", New: "b", Err: err}
		if !IsHardLinkUnsupported(wrapped) {
			t.Fatalf("expected wrapped %v to be unsupported", err)
		}
	}
}

func TestIsCrossDeviceUnix(t *testing.T) {
	if !IsCrossDevice(syscall.EXDEV) {
		t.Fatal("expected syscall.EXDEV to be cross-device")
	}
	if !IsCrossDevice(fmt.Errorf("link failed: %w", syscall.EXDEV)) {
		t.Fatal("expected wrapped syscall.EXDEV to be cross-device")
	}
	if IsCrossDevice(syscall.EPERM) || IsCrossDevice(syscall.EEXIST) {
		t.Fatal("unexpected true for non-EXDEV errno")
	}
}
