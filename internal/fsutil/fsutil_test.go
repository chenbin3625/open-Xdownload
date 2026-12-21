package fsutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestRenameNoReplace(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.part")
	dst := filepath.Join(dir, "dst.txt")
	if err := os.WriteFile(src, []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := RenameNoReplace(src, dst)
	if errors.Is(err, ErrNoReplaceUnsupported) {
		t.Skip("RenameNoReplace unsupported on this platform/filesystem")
	}
	if err != nil {
		t.Fatalf("RenameNoReplace = %v, want nil", err)
	}
	if got, err := os.ReadFile(dst); err != nil || string(got) != "first" {
		t.Fatalf("dst = %q, err=%v", got, err)
	}

	src2 := filepath.Join(dir, "src2.part")
	if err := os.WriteFile(src2, []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RenameNoReplace(src2, dst); !os.IsExist(err) {
		t.Fatalf("RenameNoReplace existing = %v, want os.IsExist", err)
	}
	if got, err := os.ReadFile(dst); err != nil || string(got) != "first" {
		t.Fatalf("existing dst overwritten: %q, err=%v", got, err)
	}
}

func TestPublishNoReplace(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.part")
	dst := filepath.Join(dir, "dst.txt")
	if err := os.WriteFile(src, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	handled, err := PublishNoReplace(src, dst)
	if err != nil || !handled {
		t.Fatalf("PublishNoReplace = (%v, %v), want (true, nil)", handled, err)
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != "hello" {
		t.Fatalf("dst = %q, err=%v", got, err)
	}

	// Second publish to existing destination must return (false, nil) without overwriting.
	src2 := filepath.Join(dir, "src2.part")
	if err := os.WriteFile(src2, []byte("world"), 0o600); err != nil {
		t.Fatal(err)
	}
	handled, err = PublishNoReplace(src2, dst)
	if err != nil || handled {
		t.Fatalf("PublishNoReplace existing = (%v, %v), want (false, nil)", handled, err)
	}
	got, _ = os.ReadFile(dst)
	if string(got) != "hello" {
		t.Fatalf("existing dst overwritten: %q", got)
	}
}

func TestIsHardLinkUnsupportedGeneric(t *testing.T) {
	if !IsHardLinkUnsupported(errors.ErrUnsupported) {
		t.Fatal("expected errors.ErrUnsupported to be unsupported")
	}
	if !IsHardLinkUnsupported(fmt.Errorf("wrapped: %w", errors.ErrUnsupported)) {
		t.Fatal("expected wrapped errors.ErrUnsupported to be unsupported")
	}
	if IsHardLinkUnsupported(nil) || IsHardLinkUnsupported(errors.New("other")) || IsHardLinkUnsupported(os.ErrExist) {
		t.Fatal("unexpected true for non-hardlink error")
	}
	if IsCrossDevice(nil) || IsCrossDevice(errors.New("other")) || IsCrossDevice(os.ErrExist) {
		t.Fatal("unexpected true for non-cross-device error")
	}
}

func TestIsWindowsReservedName(t *testing.T) {
	for _, name := range []string{"CON", "con", "PRN", "aux", "NUL", "conin$", "CONOUT$", "COM1", "com9", "LPT1", "lpt9"} {
		if !IsWindowsReservedName(name) {
			t.Fatalf("expected %q to be reserved", name)
		}
	}
	for _, name := range []string{"", "COM0", "LPT0", "COM10", "CONSOLE", "normal"} {
		if IsWindowsReservedName(name) {
			t.Fatalf("expected %q not to be reserved", name)
		}
	}
}

func TestTruncateUTF8Bytes(t *testing.T) {
	if got := TruncateUTF8Bytes("hello", 0); got != "" {
		t.Fatalf("maxBytes=0 got %q", got)
	}
	if got := TruncateUTF8Bytes("hello", -5); got != "" {
		t.Fatalf("maxBytes=-5 got %q", got)
	}
	if got := TruncateUTF8Bytes("hello", 10); got != "hello" {
		t.Fatalf("maxBytes=10 got %q", got)
	}
	// Each CJK rune is 3 bytes.
	if got := TruncateUTF8Bytes("你好世界", 5); got != "你" {
		t.Fatalf("maxBytes=5 got %q, want %q", got, "你")
	}
	if got := TruncateUTF8Bytes("你好世界", 6); got != "你好" {
		t.Fatalf("maxBytes=6 got %q, want %q", got, "你好")
	}
	// 4-byte emoji should not split mid-rune.
	if got := TruncateUTF8Bytes("a😀b", 3); got != "a" {
		t.Fatalf("emoji maxBytes=3 got %q, want %q", got, "a")
	}
}
