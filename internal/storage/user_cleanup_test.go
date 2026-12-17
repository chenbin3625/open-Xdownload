package storage

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
)

func setupUserCleanupStore(t *testing.T) (*Store, context.Context, string, int64) {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "cleanup.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	root := t.TempDir()
	if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: root}); err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateJob(ctx, JobKindMediaURL, "fixture", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	return store, ctx, root, job.ID
}

func TestUserCleanupMixedFullCleanup(t *testing.T) {
	store, ctx, root, jobID := setupUserCleanupStore(t)
	if _, err := store.UpsertUser(ctx, User{ID: "u1", ScreenName: "alice", Name: "Alice"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertUser(ctx, User{ID: "u2", ScreenName: "bob", Name: "Bob"}); err != nil {
		t.Fatal(err)
	}
	entity, err := store.EnsureUserEntity(ctx, "u1", filepath.Join(root, "users"), "Alice(alice)")
	if err != nil {
		t.Fatal(err)
	}
	entityDir := filepath.Join(root, "users", entity.Name)
	aPath := filepath.Join(entityDir, "a.jpg")
	bPath := filepath.Join(entityDir, "b.mp4")
	orphanPath := filepath.Join(entityDir, "orphan.jpg")
	for _, p := range []string{aPath, bPath, orphanPath} {
		writeLibraryTestFile(t, p, strings.Repeat("x", 10))
	}
	writeLibraryTestFile(t, aPath+".json", `{"id":"1"}`)
	writeLibraryTestFile(t, bPath+".preview.jpg", "poster")

	if err := store.ArchiveTweet(ctx, jobID, parser.TweetData{
		ID: "t1", Text: "alice tweet", Author: parser.Author{ID: "u1", ScreenName: "alice", Name: "Alice"},
		CreatedAt: time.Now().UTC(),
		Media:     []parser.Media{{ID: "m1", Type: parser.MediaPhoto, URL: "https://pbs.twimg.com/media/m1.jpg"}},
	}, "archived"); err != nil {
		t.Fatal(err)
	}
	if err := store.ArchiveTweet(ctx, jobID, parser.TweetData{
		ID: "t2", Text: "bob retweet", Author: parser.Author{ID: "u2", ScreenName: "bob", Name: "Bob"},
		CreatedAt: time.Now().UTC(), RetweetedTweetID: "t1",
	}, "archived"); err != nil {
		t.Fatal(err)
	}
	dlA, err := store.CreateDownload(ctx, DownloadRecord{JobID: jobID, TweetID: "t1", MediaURL: "https://pbs.twimg.com/media/a.jpg", FilePath: aPath, Bytes: 10, MediaKey: "mk-a"})
	if err != nil {
		t.Fatal(err)
	}
	dlB, err := store.CreateDownload(ctx, DownloadRecord{JobID: jobID, TweetID: "t1", MediaURL: "https://video.twimg.com/ext_tw_video/1/pu/vid/1280x720/b.mp4", FilePath: bPath, Bytes: 10, MediaKey: "mk-b"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(store.ThumbnailDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{dlA.ID, dlB.ID} {
		writeLibraryTestFile(t, filepath.Join(store.ThumbnailDir(), fmt.Sprintf("%d.jpg", id)), "thumb")
	}
	if err := store.SaveTweetSync(ctx, TweetSync{UserID: "u1", LastID: "t1", Status: "done"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveMediaSync(ctx, MediaSync{UserID: "u1", Cursor: "c1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`INSERT INTO archive_user_firsts(user_id,pipeline,job_id,tweets,media,existing,completed_at) VALUES('u1','both',?,1,2,0,?)`, jobID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateFailedTweet(ctx, FailedTweet{JobID: jobID, EntityID: entity.ID, TweetID: "t-failed", Payload: "{}", Error: "boom"}); err != nil {
		t.Fatal(err)
	}

	preview, err := store.PreviewUserCleanup(ctx, "alice", "")
	if err != nil {
		t.Fatal(err)
	}
	if preview.TweetCount != 1 || preview.DownloadRecords != 2 || preview.OrphanFileCount != 1 {
		t.Fatalf("preview counts = %+v", preview)
	}
	if preview.LocalFileCount != 2 || preview.SharedFileCount != 0 {
		t.Fatalf("preview local/shared = %+v", preview)
	}
	if preview.FailedTweetCount != 1 || !preview.HasSyncState || len(preview.ActiveJobs) != 0 {
		t.Fatalf("preview sync/conflict = %+v", preview)
	}
	if preview.EstimatedBytes <= 0 {
		t.Fatalf("preview estimated bytes = %d", preview.EstimatedBytes)
	}

	result, err := store.CleanupUserData(ctx, UserCleanupOptions{User: "alice", UserID: "u1", DeleteFiles: true, ResetSync: true})
	if err != nil {
		t.Fatal(err)
	}
	if result.DeletedTweets != 1 || result.DeletedDownloads != 2 || result.DeletedLocalFiles != 2 || result.DeletedOrphanFiles != 1 || result.DeletedFailedTweets != 1 {
		t.Fatalf("cleanup result = %+v", result)
	}
	if result.RemovedEmptyDirs != 1 || result.ReclaimedBytes <= 0 {
		t.Fatalf("cleanup dirs/bytes = %+v", result)
	}
	for _, p := range []string{aPath, aPath + ".json", bPath, bPath + ".preview.jpg", orphanPath} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("file %s still exists (err=%v)", p, err)
		}
	}
	if _, err := os.Stat(entityDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("entity dir not removed: %v", err)
	}
	for _, id := range []int64{dlA.ID, dlB.ID} {
		if _, err := os.Stat(filepath.Join(store.ThumbnailDir(), fmt.Sprintf("%d.jpg", id))); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("thumbnail %d still exists", id)
		}
	}
	var tweetCount, relationCount, archiveMediaCount, syncCount int
	_ = store.reader().GetContext(ctx, &tweetCount, `SELECT COUNT(*) FROM tweets WHERE id = 't1'`)
	_ = store.reader().GetContext(ctx, &relationCount, `SELECT COUNT(*) FROM tweet_relations WHERE tweet_id = 't2' AND related_id = 't1'`)
	_ = store.reader().GetContext(ctx, &archiveMediaCount, `SELECT COUNT(*) FROM archive_media`)
	_ = store.reader().GetContext(ctx, &syncCount, `SELECT (SELECT COUNT(*) FROM tweet_sync) + (SELECT COUNT(*) FROM media_sync) + (SELECT COUNT(*) FROM archive_user_firsts) + (SELECT COUNT(*) FROM user_entities WHERE user_id='u1') + (SELECT COUNT(*) FROM failed_tweets)`)
	if tweetCount != 0 || relationCount != 1 || archiveMediaCount != 0 || syncCount != 0 {
		t.Fatalf("post cleanup counts tweet=%d relation=%d media=%d sync=%d", tweetCount, relationCount, archiveMediaCount, syncCount)
	}
}

func TestUserCleanupPureMediaAndHideWithoutFiles(t *testing.T) {
	store, ctx, root, jobID := setupUserCleanupStore(t)
	if _, err := store.UpsertUser(ctx, User{ID: "u1", ScreenName: "mediaonly", Name: "Media Only"}); err != nil {
		t.Fatal(err)
	}
	entity, err := store.EnsureUserEntity(ctx, "u1", filepath.Join(root, "users"), "Media Only(mediaonly)")
	if err != nil {
		t.Fatal(err)
	}
	entityDir := filepath.Join(root, "users", entity.Name)
	imgPath := filepath.Join(entityDir, "photo.jpg")
	orphanPath := filepath.Join(entityDir, "orphan.png")
	writeLibraryTestFile(t, imgPath, "photo-bytes")
	writeLibraryTestFile(t, orphanPath, "orphan-bytes")
	if _, err := store.CreateDownload(ctx, DownloadRecord{JobID: jobID, MediaURL: "https://pbs.twimg.com/media/photo.jpg", FilePath: imgPath, Bytes: 11}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveMediaSync(ctx, MediaSync{UserID: "u1", Cursor: "cursor"}); err != nil {
		t.Fatal(err)
	}
	preview, err := store.PreviewUserCleanup(ctx, "mediaonly", "")
	if err != nil {
		t.Fatal(err)
	}
	if preview.TweetCount != 0 || preview.DownloadRecords != 1 || preview.OrphanFileCount != 1 || preview.LocalFileCount != 1 || !preview.HasSyncState {
		t.Fatalf("pure media preview = %+v", preview)
	}
	result, err := store.CleanupUserData(ctx, UserCleanupOptions{User: "mediaonly", UserID: "u1", DeleteFiles: false, ResetSync: false})
	if err != nil {
		t.Fatal(err)
	}
	if result.DeletedDownloads != 1 || result.DeletedLocalFiles != 0 || result.DeletedOrphanFiles != 0 {
		t.Fatalf("no-files cleanup result = %+v", result)
	}
	for _, p := range []string{imgPath, orphanPath} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("file %s should remain: %v", p, err)
		}
	}
	var hidden int
	if err := store.reader().GetContext(ctx, &hidden, `SELECT COUNT(*) FROM library_hidden_files`); err != nil || hidden != 2 {
		t.Fatalf("hidden files = %d err=%v", hidden, err)
	}
	var mediaSync, entities int
	_ = store.reader().GetContext(ctx, &mediaSync, `SELECT COUNT(*) FROM media_sync WHERE user_id='u1'`)
	_ = store.reader().GetContext(ctx, &entities, `SELECT COUNT(*) FROM user_entities WHERE user_id='u1'`)
	if mediaSync != 1 || entities != 1 {
		t.Fatalf("resetSync=false changed sync state: media=%d entities=%d", mediaSync, entities)
	}
	page, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Page: 1, PageSize: 50})
	if err != nil {
		t.Fatal(err)
	}
	if page.Pagination.Total != 0 || len(page.Items) != 0 {
		t.Fatalf("orphan files resurrected in library: %+v", page)
	}
	users, err := store.ListLibraryUsers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(users) != 0 {
		t.Fatalf("library users resurrected: %+v", users)
	}
}

func TestUserCleanupSharedFileProtection(t *testing.T) {
	store, ctx, root, jobID := setupUserCleanupStore(t)
	if _, err := store.UpsertUser(ctx, User{ID: "u1", ScreenName: "alice"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertUser(ctx, User{ID: "u2", ScreenName: "bob"}); err != nil {
		t.Fatal(err)
	}
	entity, err := store.EnsureUserEntity(ctx, "u1", filepath.Join(root, "users"), "Alice(alice)")
	if err != nil {
		t.Fatal(err)
	}
	sharedPath := filepath.Join(root, "users", entity.Name, "shared.jpg")
	writeLibraryTestFile(t, sharedPath, "shared-content")
	if err := store.ArchiveTweet(ctx, jobID, parser.TweetData{ID: "ta", Text: "a", Author: parser.Author{ID: "u1", ScreenName: "alice"}, CreatedAt: time.Now().UTC()}, "archived"); err != nil {
		t.Fatal(err)
	}
	if err := store.ArchiveTweet(ctx, jobID, parser.TweetData{ID: "tb", Text: "b", Author: parser.Author{ID: "u2", ScreenName: "bob"}, CreatedAt: time.Now().UTC()}, "archived"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateDownload(ctx, DownloadRecord{JobID: jobID, TweetID: "ta", MediaURL: "https://pbs.twimg.com/media/s.jpg", FilePath: sharedPath, Bytes: 14}); err != nil {
		t.Fatal(err)
	}
	bobDownload, err := store.CreateDownload(ctx, DownloadRecord{JobID: jobID, TweetID: "tb", MediaURL: "https://pbs.twimg.com/media/s.jpg", FilePath: sharedPath, Bytes: 14})
	if err != nil {
		t.Fatal(err)
	}
	preview, err := store.PreviewUserCleanup(ctx, "alice", "u1")
	if err != nil {
		t.Fatal(err)
	}
	if preview.LocalFileCount != 0 || preview.SharedFileCount != 1 {
		t.Fatalf("shared preview = %+v", preview)
	}
	result, err := store.CleanupUserData(ctx, UserCleanupOptions{User: "alice", UserID: "u1", DeleteFiles: true, ResetSync: true})
	if err != nil {
		t.Fatal(err)
	}
	if result.DeletedDownloads != 1 || result.DeletedLocalFiles != 0 || result.SkippedFiles != 1 {
		t.Fatalf("shared cleanup result = %+v", result)
	}
	if _, err := os.Stat(sharedPath); err != nil {
		t.Fatalf("shared file removed: %v", err)
	}
	var remaining int
	if err := store.reader().GetContext(ctx, &remaining, `SELECT COUNT(*) FROM downloads WHERE id = ?`, bobDownload.ID); err != nil || remaining != 1 {
		t.Fatalf("other user's download removed: %d %v", remaining, err)
	}
}

func TestUserCleanupHistoricalRenameAndSyncReset(t *testing.T) {
	store, ctx, root, jobID := setupUserCleanupStore(t)
	if _, err := store.UpsertUser(ctx, User{ID: "u1", ScreenName: "newname", Name: "Renamed"}); err != nil {
		t.Fatal(err)
	}
	for _, tweet := range []parser.TweetData{
		{ID: "old1", Text: "old", Author: parser.Author{ID: "u1", ScreenName: "oldname"}, CreatedAt: time.Now().UTC()},
		{ID: "new1", Text: "new", Author: parser.Author{ID: "u1", ScreenName: "newname"}, CreatedAt: time.Now().UTC()},
	} {
		if err := store.ArchiveTweet(ctx, jobID, tweet, "archived"); err != nil {
			t.Fatal(err)
		}
	}
	oldDir := filepath.Join(root, "users", "oldname")
	writeLibraryTestFile(t, filepath.Join(oldDir, "old.jpg"), "old-bytes")
	if _, err := store.CreateDownload(ctx, DownloadRecord{JobID: jobID, TweetID: "old1", MediaURL: "https://pbs.twimg.com/media/old.jpg", FilePath: filepath.Join(oldDir, "old.jpg"), Bytes: 9}); err != nil {
		t.Fatal(err)
	}
	preview, err := store.PreviewUserCleanup(ctx, "newname", "")
	if err != nil {
		t.Fatal(err)
	}
	if preview.UserID != "u1" || preview.TweetCount != 2 || preview.DownloadRecords != 1 {
		t.Fatalf("renamed preview = %+v", preview)
	}
	result, err := store.CleanupUserData(ctx, UserCleanupOptions{User: "newname", DeleteFiles: true, ResetSync: true})
	if err != nil {
		t.Fatal(err)
	}
	if result.DeletedTweets != 2 || result.DeletedDownloads != 1 {
		t.Fatalf("renamed cleanup = %+v", result)
	}
}

func TestUserCleanupActiveJobConflicts(t *testing.T) {
	store, ctx, root, jobID := setupUserCleanupStore(t)
	if _, err := store.UpsertUser(ctx, User{ID: "123", ScreenName: "alice"}); err != nil {
		t.Fatal(err)
	}
	entity, err := store.EnsureUserEntity(ctx, "123", filepath.Join(root, "users"), "Alice(alice)")
	if err != nil {
		t.Fatal(err)
	}
	writeLibraryTestFile(t, filepath.Join(root, "users", entity.Name, "keep.jpg"), "keep")
	if _, err := store.CreateDownload(ctx, DownloadRecord{JobID: jobID, TweetID: "t1", MediaURL: "https://pbs.twimg.com/media/k.jpg", FilePath: filepath.Join(root, "users", entity.Name, "keep.jpg"), Bytes: 4}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateFailedTweet(ctx, FailedTweet{JobID: jobID, EntityID: entity.ID, TweetID: "tf", Payload: "{}", Error: "err"}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		kind    JobKind
		input   string
		prepare func(job Job)
	}{
		{"user_url", JobKindUser, "https://x.com/alice/media", nil},
		{"user_numeric", JobKindUser, "123", nil},
		{"following_checkpoint", JobKindFollowing, "owner", func(job Job) {
			if err := store.SaveJobCheckpointTasks(ctx, job.ID, []byte(`[{"user":{"ID":"123","ScreenName":"alice"}}]`)); err != nil {
				t.Fatal(err)
			}
		}},
		{"list_checkpoint", JobKindList, "123", func(job Job) {
			if err := store.SaveJobCheckpoint(ctx, job.ID, []byte(`{"tasks":[{"user":{"ID":"123","ScreenName":"alice"}}]}`)); err != nil {
				t.Fatal(err)
			}
		}},
		{"tweet_link", JobKindTweetLink, "https://x.com/alice/status/999", nil},
		{"thread", JobKindThread, "https://x.com/alice/status/999", nil},
		{"failed_retry", JobKindFailedRetry, "automatic-failed-tweets", nil},
		{"asset_migration", JobKindAssetMigration, "", nil},
		{"media_dedup", JobKindMediaDedup, "", nil},
	}
	for _, tc := range cases {
		job, err := store.CreateJob(ctx, tc.kind, tc.input, tc.name)
		if err != nil {
			t.Fatalf("%s create job: %v", tc.name, err)
		}
		if tc.prepare != nil {
			tc.prepare(job)
		}
		preview, err := store.PreviewUserCleanup(ctx, "alice", "123")
		if err != nil {
			t.Fatalf("%s preview: %v", tc.name, err)
		}
		found := false
		for _, ref := range preview.ActiveJobs {
			if ref.ID == job.ID {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s conflicts = %+v, missing job %d", tc.name, preview.ActiveJobs, job.ID)
		}
		_, err = store.CleanupUserData(ctx, UserCleanupOptions{User: "alice", UserID: "123", DeleteFiles: true, ResetSync: true})
		var conflict *UserCleanupConflictError
		if !errors.As(err, &conflict) || conflict.Status != http.StatusConflict || len(conflict.ActiveJobs) == 0 {
			t.Fatalf("%s cleanup conflict err = %v", tc.name, err)
		}
		if _, err := store.db.Exec(`UPDATE jobs SET status = 'completed' WHERE id = ?`, job.ID); err != nil {
			t.Fatal(err)
		}
	}
	result, err := store.CleanupUserData(ctx, UserCleanupOptions{User: "alice", UserID: "123", DeleteFiles: true, ResetSync: true})
	if err != nil {
		t.Fatal(err)
	}
	if result.DeletedDownloads != 1 {
		t.Fatalf("cleanup after resolving conflicts = %+v", result)
	}
}

func TestUserCleanupRemoteS3AssetAndSchedules(t *testing.T) {
	store, ctx, root, jobID := setupUserCleanupStore(t)
	var mu sync.Mutex
	deletedKeys := []string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			mu.Lock()
			deletedKeys = append(deletedKeys, r.URL.Path)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`<Error><Code>NoSuchKey</Code></Error>`))
	}))
	defer server.Close()

	document := config.DefaultStorage(root)
	document.Enabled = true
	document.Targets = append(document.Targets, config.StorageTarget{ID: "s3", Type: "s3", Endpoint: server.URL, Region: "us-east-1", Bucket: "bkt", AccessKey: "ak", SecretKey: "sk"})
	document, err := store.SaveStorageDocument(ctx, document)
	if err != nil {
		t.Fatal(err)
	}
	s3Target := document.Targets[len(document.Targets)-1]
	if _, err := store.UpsertUser(ctx, User{ID: "u1", ScreenName: "alice", Name: "Alice"}); err != nil {
		t.Fatal(err)
	}
	if err := store.ArchiveTweet(ctx, jobID, parser.TweetData{
		ID: "ta", Text: "tweet", Author: parser.Author{ID: "u1", ScreenName: "alice"}, CreatedAt: time.Now().UTC(),
	}, "archived"); err != nil {
		t.Fatal(err)
	}
	asset, err := store.CreateAsset(ctx, Asset{
		ID: "asset-1", Kind: config.AssetVideo, PolicyVersion: document.Version,
		TargetID: s3Target.ID, TargetVersion: s3Target.Version, Key: "video/alice/clip.mp4",
		ContentHash: "hash", Size: 1234, ContentType: "video/mp4",
	})
	if err != nil {
		t.Fatal(err)
	}
	record, err := store.CreateDownload(ctx, DownloadRecord{JobID: jobID, TweetID: "ta", MediaURL: "https://video.twimg.com/clip.mp4", FilePath: "asset:" + asset.ID + "/clip.mp4", Bytes: 1234, MediaKey: "mk-asset"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.LinkDownloadAsset(ctx, record.ID, config.AssetVideo, asset.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.SetMediaAsset(ctx, MediaAsset{MediaKey: record.MediaKey, Kind: config.AssetVideo, AssetID: asset.ID, Status: "ready", JobID: jobID}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`INSERT INTO archive_schedules(name,enabled,interval_minutes,items_json,next_run_at,created_at,updated_at) VALUES(?,?,?,?,?,?,?)`,
		"alice daily", true, 60, `[{"kind":"user","input":"@alice"}]`, time.Now().UTC(), time.Now().UTC(), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	preview, err := store.PreviewUserCleanup(ctx, "alice", "")
	if err != nil {
		t.Fatal(err)
	}
	if preview.RemoteAssetCount != 1 || preview.EstimatedBytes != 1234 {
		t.Fatalf("remote preview = %+v", preview)
	}
	if len(preview.MatchedSchedules) != 1 || preview.MatchedSchedules[0].Name != "alice daily" {
		t.Fatalf("matched schedules = %+v", preview.MatchedSchedules)
	}
	result, err := store.CleanupUserData(ctx, UserCleanupOptions{User: "alice", UserID: "u1", DeleteFiles: true, ResetSync: true})
	if err != nil {
		t.Fatal(err)
	}
	if result.DeletedRemoteAssets != 1 || result.FailedRemoteAssets != 0 || result.ReclaimedBytes < 1234 {
		t.Fatalf("remote cleanup = %+v", result)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(deletedKeys) != 1 || !strings.Contains(deletedKeys[0], "video/alice/clip.mp4") {
		t.Fatalf("s3 deleted keys = %v", deletedKeys)
	}
	var assetCount, mediaAssetCount, scheduleCount int
	_ = store.reader().GetContext(ctx, &assetCount, `SELECT COUNT(*) FROM assets WHERE id = 'asset-1'`)
	_ = store.reader().GetContext(ctx, &mediaAssetCount, `SELECT COUNT(*) FROM media_assets WHERE media_key = ?`, record.MediaKey)
	_ = store.reader().GetContext(ctx, &scheduleCount, `SELECT COUNT(*) FROM archive_schedules`)
	if assetCount != 0 || mediaAssetCount != 0 || scheduleCount != 1 {
		t.Fatalf("post remote counts asset=%d media=%d schedules=%d", assetCount, mediaAssetCount, scheduleCount)
	}
}

func TestListArchivedUsersMergesAndSearches(t *testing.T) {
	store, ctx, root, jobID := setupUserCleanupStore(t)
	if _, err := store.UpsertUser(ctx, User{ID: "u1", ScreenName: "alice", Name: "Alice"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertUser(ctx, User{ID: "u2", ScreenName: "bob", Name: "Bob"}); err != nil {
		t.Fatal(err)
	}
	if err := store.ArchiveTweet(ctx, jobID, parser.TweetData{ID: "ta", Text: "a", Author: parser.Author{ID: "u1", ScreenName: "alice", Name: "Alice"}, CreatedAt: time.Now().UTC()}, "archived"); err != nil {
		t.Fatal(err)
	}
	entity, err := store.EnsureUserEntity(ctx, "u2", filepath.Join(root, "users"), "Bob(bob)")
	if err != nil {
		t.Fatal(err)
	}
	writeLibraryTestFile(t, filepath.Join(root, "users", entity.Name, "b.jpg"), "bb")
	if _, err := store.CreateDownload(ctx, DownloadRecord{JobID: jobID, MediaURL: "https://pbs.twimg.com/media/b.jpg", FilePath: filepath.Join(root, "users", entity.Name, "b.jpg"), Bytes: 2}); err != nil {
		t.Fatal(err)
	}
	items, total, err := store.ListArchivedUsers(ctx, "", "latest_desc", 1, 50)
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 || len(items) != 2 {
		t.Fatalf("archived users = %+v total=%d", items, total)
	}
	foundAlice, foundBob := false, false
	for _, item := range items {
		if item.ScreenName == "alice" && item.TweetCount == 1 && item.UserID == "u1" {
			foundAlice = true
		}
		if item.ScreenName == "bob" && item.MediaCount == 1 && item.UserID == "u2" && item.TotalBytes == 2 {
			foundBob = true
		}
	}
	if !foundAlice || !foundBob {
		t.Fatalf("merged users = %+v", items)
	}
	filtered, total, err := store.ListArchivedUsers(ctx, "alice", "latest_desc", 1, 50)
	if err != nil || total != 1 || len(filtered) != 1 || filtered[0].ScreenName != "alice" {
		t.Fatalf("search users = %+v total=%d err=%v", filtered, total, err)
	}
	page2, total, err := store.ListArchivedUsers(ctx, "", "bytes_desc", 2, 1)
	if err != nil || total != 2 || len(page2) != 1 || page2[0].ScreenName != "alice" {
		t.Fatalf("sorted page 2 = %+v total=%d err=%v", page2, total, err)
	}
}
