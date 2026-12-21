//go:build windows

package fsutil

import (
	"fmt"
	"os"
	"syscall"
	"testing"
)

func TestIsHardLinkUnsupportedWindows(t *testing.T) {
	for _, err := range []error{syscall.Errno(1), syscall.Errno(17), syscall.Errno(50)} {
		if !IsHardLinkUnsupported(err) {
			t.Fatalf("expected %v to be unsupported", err)
		}
		wrapped := &os.LinkError{Op: "link", Old: "a", New: "b", Err: err}
		if !IsHardLinkUnsupported(wrapped) {
			t.Fatalf("expected wrapped %v to be unsupported", err)
		}
	}
}

func TestIsCrossDeviceWindows(t *testing.T) {
	if !IsCrossDevice(syscall.Errno(17)) {
		t.Fatal("expected ERROR_NOT_SAME_DEVICE (17) to be cross-device")
	}
	if !IsCrossDevice(fmt.Errorf("link failed: %w", syscall.Errno(17))) {
		t.Fatal("expected wrapped ERROR_NOT_SAME_DEVICE (17) to be cross-device")
	}
	if IsCrossDevice(syscall.Errno(1)) || IsCrossDevice(syscall.Errno(50)) {
		t.Fatal("unexpected true for non-cross-device Windows errno")
	}
}
