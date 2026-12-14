package storage

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
)

func writeLibraryTestFile(t *testing.T, path string, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// TestListLibraryDownloadsPagePaginationAndFilters 覆盖服务端分页的核心语义：
// SQL LIMIT/OFFSET 分页 + 按 file_path 去重 + kind/user/search 过滤 + COUNT 总数 +
// 全局 counts/users facet + 孤儿文件并入排序。
func TestListLibraryDownloadsPagePaginationAndFilters(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	root := t.TempDir()
	if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: root}); err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateJob(ctx, JobKindUser, "alice", "alice")
	if err != nil {
		t.Fatal(err)
	}
	for _, user := range []User{
		{ID: "u1", ScreenName: "alice", Name: "Alice"},
		{ID: "u2", ScreenName: "bob", Name: "Bob"},
	} {
		if _, err := store.UpsertUser(ctx, user); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.EnsureUserEntity(ctx, "u1", filepath.Join(root, "users"), "Alice(alice)"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnsureUserEntity(ctx, "u2", filepath.Join(root, "users"), "Bob(bob)"); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	type fixture struct {
		rel     string
		tweet   string
		media   string
		created time.Time
	}
	fixtures := []fixture{
		{"users/Alice(alice)/a.jpg", "t1", "https://pbs.twimg.com/media/a.jpg", now.Add(-time.Minute)},
		{"users/Alice(alice)/b.mp4", "t2", "https://video.twimg.com/ext_tw_video/1/pu/vid/1280x720/b.mp4", now.Add(-2 * time.Minute)},
		{"users/Alice(alice)/c.gif", "t3", "https://pbs.twimg.com/tweet_video/c.gif", now.Add(-3 * time.Minute)},
		{"users/Bob(bob)/d.webp", "t4", "https://pbs.twimg.com/media/d.webp", now.Add(-4 * time.Minute)},
	}
	for _, item := range fixtures {
		path := filepath.Join(root, filepath.FromSlash(item.rel))
		writeLibraryTestFile(t, path, "data")
		record, err := store.CreateDownload(ctx, DownloadRecord{JobID: job.ID, TweetID: item.tweet, MediaURL: item.media, FilePath: path, Bytes: 4})
		if err != nil {
			t.Fatalf("create download %s: %v", item.rel, err)
		}
		if _, err := store.db.Exec(`UPDATE downloads SET created_at = ? WHERE id = ?`, item.created, record.ID); err != nil {
			t.Fatal(err)
		}
	}
	// 同一 file_path 的第二条记录（转推/引用）：分页结果必须只出现一次。
	duplicatePath := filepath.Join(root, "users", "Alice(alice)", "a.jpg")
	duplicate, err := store.CreateDownload(ctx, DownloadRecord{
		JobID: job.ID, TweetID: "t1-retweet", MediaURL: "https://pbs.twimg.com/media/a-retweet.jpg",
		FilePath: duplicatePath, Bytes: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE downloads SET created_at = ? WHERE id = ?`, now.Add(-30*time.Second), duplicate.ID); err != nil {
		t.Fatal(err)
	}
	// 孤儿文件（磁盘有、DB 无记录）参与同一排序；大小写不同的 .preview- 临时文件与非媒体文件必须被忽略。
	orphanPath := filepath.Join(root, "orphan.mp4")
	writeLibraryTestFile(t, orphanPath, "orphan")
	if err := os.Chtimes(orphanPath, now.Add(-5*time.Minute), now.Add(-5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	writeLibraryTestFile(t, filepath.Join(root, ".preview-123.jpg"), "temp")
	writeLibraryTestFile(t, filepath.Join(root, "notes.txt"), "text")

	all, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Page: 1, PageSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	if all.Pagination.Total != 5 || all.Pagination.TotalPages != 3 || all.Pagination.Page != 1 || all.Pagination.PageSize != 2 {
		t.Fatalf("pagination = %+v, want total=5 totalPages=3 page=1", all.Pagination)
	}
	if all.Truncated {
		t.Fatal("truncated = true for small library")
	}
	pagePaths := func(page LibraryPage) []string {
		paths := make([]string, 0, len(page.Items))
		for _, item := range page.Items {
			paths = append(paths, filepath.ToSlash(item.FilePath))
		}
		return paths
	}
	wantFirstPage := []string{filepath.ToSlash(duplicatePath), filepath.ToSlash(filepath.Join(root, "users/Alice(alice)/b.mp4"))}
	if got := pagePaths(all); strings.Join(got, "|") != strings.Join(wantFirstPage, "|") {
		t.Fatalf("page 1 = %v, want %v", got, wantFirstPage)
	}
	if all.Counts["all"] != 5 || all.Counts["images"] != 2 || all.Counts["videos"] != 2 || all.Counts["gifs"] != 1 {
		t.Fatalf("counts = %v, want all=5 images=2 videos=2 gifs=1", all.Counts)
	}
	if len(all.Users) != 3 {
		t.Fatalf("users facet = %+v, want alice/bob/unknown", all.Users)
	}
	userLabels := map[string]string{}
	for _, user := range all.Users {
		userLabels[user.Value] = user.Label
	}
	if userLabels["alice"] != "Alice (@alice)" || userLabels["bob"] != "Bob (@bob)" {
		t.Fatalf("user labels = %v", userLabels)
	}
	if userLabels["unknown"] == "" {
		t.Fatalf("unknown user option missing: %v", userLabels)
	}
	// 归属用户已被填充。
	if all.Items[0].UserScreenName != "alice" {
		t.Fatalf("first item attribution = %q, want alice", all.Items[0].UserScreenName)
	}

	second, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Page: 2, PageSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	wantSecondPage := []string{
		filepath.ToSlash(filepath.Join(root, "users/Alice(alice)/c.gif")),
		filepath.ToSlash(filepath.Join(root, "users/Bob(bob)/d.webp")),
	}
	if got := pagePaths(second); strings.Join(got, "|") != strings.Join(wantSecondPage, "|") {
		t.Fatalf("page 2 = %v, want %v", got, wantSecondPage)
	}
	third, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Page: 3, PageSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	if got := pagePaths(third); len(got) != 1 || got[0] != filepath.ToSlash(orphanPath) {
		t.Fatalf("page 3 = %v, want orphan %s", got, orphanPath)
	}

	// 过滤：kind。
	videos, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Page: 1, PageSize: 10, Filter: LibraryFilter{Kind: "videos"}})
	if err != nil {
		t.Fatal(err)
	}
	if videos.Pagination.Total != 2 || len(videos.Items) != 2 {
		t.Fatalf("videos = %+v", videos.Pagination)
	}
	if !strings.HasSuffix(filepath.ToSlash(videos.Items[0].FilePath), "b.mp4") {
		t.Fatalf("videos order = %v", pagePaths(videos))
	}
	// counts 是不受过滤影响的全局 facet。
	if videos.Counts["all"] != 5 || videos.Counts["images"] != 2 {
		t.Fatalf("filtered counts changed: %v", videos.Counts)
	}
	// 过滤：user（具体用户 / unknown）。
	alice, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Page: 1, PageSize: 10, Filter: LibraryFilter{User: "alice"}})
	if err != nil {
		t.Fatal(err)
	}
	if alice.Pagination.Total != 3 {
		t.Fatalf("alice total = %d, want 3", alice.Pagination.Total)
	}
	unknown, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Page: 1, PageSize: 10, Filter: LibraryFilter{User: "unknown"}})
	if err != nil {
		t.Fatal(err)
	}
	if unknown.Pagination.Total != 1 || len(unknown.Items) != 1 || unknown.Items[0].FilePath != orphanPath {
		t.Fatalf("unknown filter = %+v, want only orphan", unknown.Items)
	}
	// 过滤：search（路径/媒体 URL/推文 ID，大小写不敏感）。
	search, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Page: 1, PageSize: 10, Filter: LibraryFilter{Search: "users/bob"}})
	if err != nil {
		t.Fatal(err)
	}
	if search.Pagination.Total != 1 || !strings.HasSuffix(filepath.ToSlash(search.Items[0].FilePath), "d.webp") {
		t.Fatalf("search = %+v", pagePaths(search))
	}
	// 未知 kind：与旧 HTTP 语义一致——什么都不匹配，但 facet 仍正常。
	bogus, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Page: 1, PageSize: 10, Filter: LibraryFilter{Kind: "documents"}})
	if err != nil {
		t.Fatal(err)
	}
	if bogus.Pagination.Total != 0 || len(bogus.Items) != 0 || bogus.Pagination.Page != 1 {
		t.Fatalf("unknown kind = %+v", bogus.Pagination)
	}
	// 页码越界被 clamp 到最后一页。
	clamped, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Page: 99, PageSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	if clamped.Pagination.Page != 3 || len(clamped.Items) != 1 {
		t.Fatalf("clamped page = %+v items=%d, want page 3 with 1 item", clamped.Pagination, len(clamped.Items))
	}
}

func TestLibraryPublishedOrderMatchesTweetTimeline(t *testing.T) {
	ctx := context.Background()
	store, jobID := newCursorTestStore(t)
	base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	for id, ms := range map[string]int{"101": 0, "102": 1000, "103": 1000, "104": 500} {
		archiveCursorTweet(t, store, jobID, id, base.Add(time.Duration(ms)*time.Millisecond), 0, 0, 0)
	}
	for i, id := range []string{"103", "104", "102", "101"} {
		at := base.Add(time.Duration(i+1) * time.Minute)
		if _, err := store.db.Exec(`INSERT INTO downloads(job_id, tweet_id, media_url, file_path, bytes, created_at)
			VALUES (?, ?, ?, ?, ?, ?)`, jobID, id, "https://pbs.twimg.com/"+id+".jpg", "body-"+id+".jpg", i+1, formatSortableTime(at)); err != nil {
			t.Fatal(err)
		}
	}
	for _, mode := range []string{"snapshot", "sql", "legacy"} {
		if mode == "sql" {
			old := librarySnapshotMaxEntries
			librarySnapshotMaxEntries = 2
			t.Cleanup(func() { librarySnapshotMaxEntries = old })
		}
		if mode == "legacy" {
			if _, err := store.db.Exec(`UPDATE tweets SET published_at = ? WHERE id = '101'`, base.Format(time.RFC3339)); err != nil {
				t.Fatal(err)
			}
		}
		store.invalidateLibraryDownloadsCache()
		for _, tc := range []struct {
			sort string
			want []string
		}{
			{"", []string{"body-103.jpg", "body-102.jpg", "body-104.jpg", "body-101.jpg"}},
			{"published_desc", []string{"body-103.jpg", "body-102.jpg", "body-104.jpg", "body-101.jpg"}},
			{"published_asc", []string{"body-101.jpg", "body-104.jpg", "body-102.jpg", "body-103.jpg"}},
			{"date_desc", []string{"body-101.jpg", "body-102.jpg", "body-104.jpg", "body-103.jpg"}},
		} {
			var got []string
			for page := 1; ; page++ {
				result, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Page: page, PageSize: 2, Sort: tc.sort})
				if err != nil {
					t.Fatal(err)
				}
				for _, item := range result.Items {
					got = append(got, filepath.Base(item.FilePath))
				}
				if page >= result.Pagination.TotalPages {
					break
				}
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("%s sort=%q got %v, want %v", mode, tc.sort, got, tc.want)
			}
		}
	}
}

// TestListLibraryDownloadsPageEmpty 验证空库返回非 nil 的空数组/空 facet（前端契约）。
func TestListLibraryDownloadsPageEmpty(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	page, err := store.ListLibraryDownloadsPage(context.Background(), LibraryPageOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if page.Items == nil || page.Users == nil {
		t.Fatalf("empty page must return non-nil arrays: %+v", page)
	}
	if page.Pagination.Total != 0 || page.Pagination.TotalPages != 1 || page.Pagination.Page != 1 || page.Pagination.PageSize != DefaultLibraryPageSize {
		t.Fatalf("empty pagination = %+v", page.Pagination)
	}
	if page.Counts["all"] != 0 {
		t.Fatalf("empty counts = %v", page.Counts)
	}
	// pageSize 上限被 clamp。
	clamped, err := store.ListLibraryDownloadsPage(context.Background(), LibraryPageOptions{Page: 1, PageSize: 100000})
	if err != nil {
		t.Fatal(err)
	}
	if clamped.Pagination.PageSize != MaxLibraryPageSize {
		t.Fatalf("pageSize = %d, want %d", clamped.Pagination.PageSize, MaxLibraryPageSize)
	}
}

func TestLibraryReservedUserNamesRemainSelectable(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	root := t.TempDir()
	if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: root}); err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateJob(ctx, JobKindUser, "all", "all")
	if err != nil {
		t.Fatal(err)
	}
	for _, screen := range []string{"all", "unknown"} {
		if _, err := store.UpsertUser(ctx, User{ID: screen, ScreenName: screen}); err != nil {
			t.Fatal(err)
		}
		entity, err := store.EnsureUserEntity(ctx, screen, filepath.Join(root, "users"), screen)
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(entity.ParentDir, entity.Name, "record.jpg")
		writeLibraryTestFile(t, file, "record")
		if _, err := store.CreateDownload(ctx, DownloadRecord{JobID: job.ID, TweetID: screen, MediaURL: "https://pbs.twimg.com/media/" + screen + ".jpg", FilePath: file}); err != nil {
			t.Fatal(err)
		}
		writeLibraryTestFile(t, filepath.Join(entity.ParentDir, entity.Name, "orphan.jpg"), "orphan")
	}
	unknownPath := filepath.Join(root, "unattributed.jpg")
	writeLibraryTestFile(t, unknownPath, "unknown")
	page, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{})
	if err != nil {
		t.Fatal(err)
	}
	options := map[string]bool{}
	for _, option := range page.Users {
		options[option.Value] = true
	}
	for _, value := range []string{"@all", "@unknown", "unknown"} {
		if !options[value] {
			t.Errorf("missing user option %q: %+v", value, page.Users)
		}
	}
	for _, screen := range []string{"all", "unknown"} {
		filtered, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Filter: LibraryFilter{User: "@" + screen}})
		if err != nil {
			t.Fatal(err)
		}
		if filtered.Pagination.Total != 2 || len(filtered.Items) != 2 {
			t.Fatalf("@%s filter = %+v, want record and orphan", screen, filtered)
		}
		for _, item := range filtered.Items {
			if item.UserScreenName != screen {
				t.Errorf("@%s filter included user %q", screen, item.UserScreenName)
			}
		}
	}
	unknown, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Filter: LibraryFilter{User: "unknown"}})
	if err != nil || len(unknown.Items) != 1 || unknown.Items[0].FilePath != unknownPath {
		t.Fatalf("unattributed filter = %+v, %v", unknown.Items, err)
	}
}

// TestListLibraryDownloadsPageDerivesPreviewURL 分页结果对缺失 preview_url 的视频记录
// 回退推导（与非分页接口一致）。
func TestListLibraryDownloadsPageDerivesPreviewURL(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	root := t.TempDir()
	if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: root}); err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateJob(ctx, JobKindUser, "alice", "alice")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "clip.mp4")
	writeLibraryTestFile(t, path, "video")
	if _, err := store.CreateDownload(ctx, DownloadRecord{
		JobID: job.ID, TweetID: "t1",
		MediaURL: "https://video.twimg.com/ext_tw_video/123/pu/vid/1280x720/clip.mp4",
		FilePath: path, Bytes: 5,
	}); err != nil {
		t.Fatal(err)
	}
	page, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Page: 1, PageSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("items = %+v", page.Items)
	}
	if page.Items[0].PreviewURL == "" || !strings.Contains(page.Items[0].PreviewURL, "ext_tw_video_thumb") {
		t.Fatalf("derived preview url = %q", page.Items[0].PreviewURL)
	}
}

func TestLibraryDownloadsUseArchivedAuthors(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	root := t.TempDir()
	if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: root}); err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateJob(ctx, JobKindUser, "bob", "bob")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertUser(ctx, User{ID: "bob", ScreenName: "bob", Name: "Bob"}); err != nil {
		t.Fatal(err)
	}
	entity, err := store.EnsureUserEntity(ctx, "bob", root, "Bob(bob)")
	if err != nil {
		t.Fatal(err)
	}
	legacyDir := filepath.Join(entity.ParentDir, entity.Name)
	fixtures := []struct {
		id, path, screen, name string
		archive                bool
	}{
		{"flat", filepath.Join(root, "images", "flat.jpg"), "alice", "Alice", true},
		{"remote", "asset:remote/video.mp4", "alice", "Alice", true},
		{"conflict", filepath.Join(legacyDir, "shared.jpg"), "alice", "Alice", true},
		{"legacy", filepath.Join(legacyDir, "legacy.jpg"), "bob", "Bob", false},
		{"all", filepath.Join(root, "all.jpg"), "all", "All", true},
		{"unknown", filepath.Join(root, "known-unknown.jpg"), "unknown", "Unknown", true},
		{"unattributed", filepath.Join(root, "unattributed.jpg"), "", "", false},
	}
	for _, fixture := range fixtures {
		if fixture.archive {
			if err := store.ArchiveTweetMediaOnly(ctx, job.ID, parser.TweetData{ID: fixture.id, Author: parser.Author{ID: fixture.screen, ScreenName: fixture.screen, Name: fixture.name}}, "available"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := store.CreateDownload(ctx, DownloadRecord{JobID: job.ID, TweetID: fixture.id, MediaURL: "https://pbs.twimg.com/media/" + fixture.id + ".jpg", FilePath: fixture.path}); err != nil {
			t.Fatal(err)
		}
	}
	page, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{})
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := store.ListLibraryDownloads(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, result := range []struct {
		name  string
		items []DownloadRecord
	}{{"page", page.Items}, {"legacy", legacy}} {
		byID := map[string]DownloadRecord{}
		for _, item := range result.items {
			byID[item.TweetID] = item
		}
		for _, fixture := range fixtures {
			if got, ok := byID[fixture.id]; !ok || got.UserScreenName != fixture.screen || got.UserName != fixture.name {
				t.Errorf("%s author for %s = %+v, want %s/%s", result.name, fixture.id, got, fixture.screen, fixture.name)
			}
		}
	}
	labels := map[string]string{}
	for _, user := range page.Users {
		labels[user.Value] = user.Label
	}
	for value, want := range map[string]string{"alice": "Alice (@alice)", "bob": "Bob (@bob)", "@all": "All (@all)", "@unknown": "Unknown (@unknown)", "unknown": "未识别用户"} {
		if labels[value] != want {
			t.Errorf("user option %s = %q, want %q", value, labels[value], want)
		}
	}
	for user, want := range map[string]int{"alice": 3, "bob": 1, "@all": 1, "@unknown": 1, "unknown": 1} {
		filtered, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Filter: LibraryFilter{User: user}})
		if err != nil {
			t.Fatal(err)
		}
		if filtered.Pagination.Total != want || len(filtered.Items) != want {
			t.Errorf("%s filter: total=%d items=%d, want %d", user, filtered.Pagination.Total, len(filtered.Items), want)
		}
		for _, item := range filtered.Items {
			screen := strings.TrimPrefix(user, "@")
			if user == "unknown" {
				screen = ""
			}
			if item.UserScreenName != screen {
				t.Errorf("%s filter included author %q", user, item.UserScreenName)
			}
		}
	}
}

func TestLibraryAuthorChangesRefreshCachedUsers(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	job, err := store.CreateJob(ctx, JobKindUser, "alice", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateDownload(ctx, DownloadRecord{JobID: job.ID, TweetID: "tweet", MediaURL: "https://pbs.twimg.com/media/a.jpg", FilePath: "asset:a/a.jpg"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"", "Alice", "Alice Updated"} {
		if name != "" {
			if err := store.ArchiveTweet(ctx, job.ID, parser.TweetData{ID: "tweet", Author: parser.Author{ID: "alice", ScreenName: "alice", Name: name}}, "available"); err != nil {
				t.Fatal(err)
			}
		}
		page, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{})
		if err != nil {
			t.Fatal(err)
		}
		legacy, err := store.ListLibraryDownloads(ctx, 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) != 1 || len(legacy) != 1 || page.Items[0].UserName != name || legacy[0].UserName != name {
			t.Fatalf("author %q: page=%+v legacy=%+v", name, page.Items, legacy)
		}
		wantUser, wantLabel := "unknown", "未识别用户"
		if name != "" {
			wantUser, wantLabel = "alice", name+" (@alice)"
		}
		if len(page.Users) != 1 || page.Users[0].Value != wantUser || page.Users[0].Label != wantLabel {
			t.Fatalf("author %q: stale user options %+v", name, page.Users)
		}
	}
}

func TestLibraryAuthorFiltersUseLatestRecordForSharedFiles(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	job, err := store.CreateJob(ctx, JobKindUser, "bob", "bob")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"alice", "bob"} {
		if err := store.ArchiveTweet(ctx, job.ID, parser.TweetData{ID: id, Author: parser.Author{ID: id, ScreenName: id, Name: id}}, "available"); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"alice", "bob"} {
		if _, err := store.CreateDownload(ctx, DownloadRecord{JobID: job.ID, TweetID: id, MediaURL: "https://pbs.twimg.com/media/shared.jpg", FilePath: "asset:shared/shared.jpg"}); err != nil {
			t.Fatal(err)
		}
	}
	for user, want := range map[string]int{"all": 1, "alice": 0, "bob": 1, "unknown": 0} {
		page, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Filter: LibraryFilter{User: user}})
		if err != nil {
			t.Fatal(err)
		}
		if page.Pagination.Total != want || len(page.Items) != want {
			t.Errorf("%s filter: total=%d items=%d, want %d", user, page.Pagination.Total, len(page.Items), want)
		}
		if len(page.Users) != 1 || page.Users[0].Value != "bob" {
			t.Errorf("users for shared file = %+v, want only bob", page.Users)
		}
	}
	for search, want := range map[string]int{"alice": 0, "bob": 1, "shared.jpg": 1} {
		page, err := store.ListLibraryDownloadsPage(ctx, LibraryPageOptions{Filter: LibraryFilter{Search: search}})
		if err != nil {
			t.Fatal(err)
		}
		if page.Pagination.Total != want || len(page.Items) != want {
			t.Errorf("%s search: total=%d items=%d, want %d", search, page.Pagination.Total, len(page.Items), want)
		}
	}
}
