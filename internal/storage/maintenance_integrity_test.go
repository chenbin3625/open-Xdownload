package storage

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/config"
)

func TestMaintenancePreservesModifiedCopiesAndRemoteRecords(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	t.Setenv(config.EnvDownloadDir, root)
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	j, err := s.CreateJob(ctx, JobKindBookmarks, "all", "all")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a.jpg", "b.jpg"} {
		p := filepath.Join(root, name)
		if err := os.WriteFile(p, []byte("same"), 0600); err != nil {
			t.Fatal(err)
		}
		h, err := fileSHA256(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.CreateDownload(ctx, DownloadRecord{JobID: j.ID, MediaURL: "https://pbs.twimg.com/media/" + name, FilePath: p, Bytes: 4, ContentHash: h}); err != nil {
			t.Fatal(err)
		}
	}
	p := filepath.Join(root, "b.jpg")
	if err := os.WriteFile(p, []byte("EDIT"), 0600); err != nil {
		t.Fatal(err)
	}
	r, err := s.RunMaintenanceCleanup(ctx, "dedup_hardlink")
	if err != nil || r.Affected != 0 || r.Skipped != 1 {
		t.Fatalf("hardlink: %+v %v", r, err)
	}
	if b, err := os.ReadFile(p); err != nil || string(b) != "EDIT" {
		t.Fatalf("modified copy overwritten: %s %v", b, err)
	}
	doc, err := s.FreezeJobStorage(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, rec, err := s.RecordDownloadedAsset(ctx, RecordDownloadedAssetInput{Asset: Asset{ID: "remote", Key: "test.jpg", PolicyVersion: doc.Version, TargetID: "s3", TargetVersion: 1, Kind: config.AssetImage, Size: 4}, CreateAsset: true, JobID: j.ID, Kind: config.AssetImage, MediaKey: "key", MediaURL: "https://pbs.twimg.com/media/abc.jpg"})
	if err != nil {
		t.Fatal(err)
	}
	r, err = s.RunMaintenanceCleanup(ctx, "prune_broken")
	if err != nil || r.Affected > 0 {
		t.Fatalf("prune %s: %+v %v", rec.FilePath, r, err)
	}
}
