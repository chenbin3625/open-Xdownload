package filestore

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/config"
)

func TestPutAssetFromTempZeroCopyWithinSameRoot(t *testing.T) {
	root := t.TempDir()
	target := config.StorageTarget{ID: "local", Type: "local", Root: root}
	tmpDir := filepath.Join(root, ".xdl-tmp", "asset-1")
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(tmpDir, "source.mp4")
	if err := os.WriteFile(src, []byte("video-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	srcInfo, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}

	key, err := PutAssetFromTemp(context.Background(), target, "video/alice/t1.mp4", src, "video/mp4", "asset1")
	if err != nil {
		t.Fatalf("PutAssetFromTemp: %v", err)
	}
	if key != "video/alice/t1.mp4" {
		t.Fatalf("key = %q, want video/alice/t1.mp4", key)
	}
	dest := filepath.Join(root, filepath.FromSlash(key))
	destInfo, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(srcInfo, destInfo) {
		t.Fatal("expected PutAssetFromTemp within same root to zero-copy hardlink the inode")
	}

	// Regular PutAsset must still copy (not share inode with legacy source).
	legacy := filepath.Join(root, "legacy.jpg")
	if err := os.WriteFile(legacy, []byte("photo"), 0o600); err != nil {
		t.Fatal(err)
	}
	legacyInfo, _ := os.Stat(legacy)
	copiedKey, err := PutAsset(context.Background(), target, "image/alice/p1.jpg", legacy, "image/jpeg", "asset2")
	if err != nil {
		t.Fatalf("PutAsset: %v", err)
	}
	copiedInfo, _ := os.Stat(filepath.Join(root, filepath.FromSlash(copiedKey)))
	if os.SameFile(legacyInfo, copiedInfo) {
		t.Fatal("PutAsset for legacy source must copy instead of sharing inode")
	}
}

func TestPutAssetFromTempFallsBackToCopyWhenTmpTraversesSymlinkOutsideRoot(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	target := config.StorageTarget{ID: "local", Type: "local", Root: root}

	// Case 1: root/.xdl-tmp is a symlink pointing outside target.Root.
	outsideAssetDir := filepath.Join(outside, "asset-sym")
	if err := os.MkdirAll(outsideAssetDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, ".xdl-tmp")); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(root, ".xdl-tmp", "asset-sym", "source.mp4")
	if err := os.WriteFile(src, []byte("symlink-dir-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	srcInfo, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}

	key, err := PutAssetFromTemp(context.Background(), target, "video/alice/symdir.mp4", src, "video/mp4", "asset-sym")
	if err != nil {
		t.Fatalf("PutAssetFromTemp via symlinked .xdl-tmp failed: %v", err)
	}
	dest := filepath.Join(root, filepath.FromSlash(key))
	got, err := os.ReadFile(dest)
	if err != nil || string(got) != "symlink-dir-bytes" {
		t.Fatalf("dest content = %q, err=%v", got, err)
	}
	destInfo, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(srcInfo, destInfo) {
		t.Fatal("expected symlinked outside .xdl-tmp to fall back to copy instead of sharing inode")
	}

	// Case 2: source file itself inside root is a symlink pointing outside target.Root.
	realTmpDir := filepath.Join(root, "real-tmp")
	if err := os.MkdirAll(realTmpDir, 0o700); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outside, "ext.jpg")
	if err := os.WriteFile(outsideFile, []byte("ext-photo-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkSrc := filepath.Join(realTmpDir, "source.jpg")
	if err := os.Symlink(outsideFile, linkSrc); err != nil {
		t.Fatal(err)
	}
	key2, err := PutAssetFromTemp(context.Background(), target, "image/alice/symfile.jpg", linkSrc, "image/jpeg", "asset-symfile")
	if err != nil {
		t.Fatalf("PutAssetFromTemp via symlinked source file failed: %v", err)
	}
	got2, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(key2)))
	if err != nil || string(got2) != "ext-photo-bytes" {
		t.Fatalf("dest2 content = %q, err=%v", got2, err)
	}
	if _, err := os.Stat(outsideFile); err != nil {
		t.Fatalf("outside symlink target should remain intact: %v", err)
	}
}
