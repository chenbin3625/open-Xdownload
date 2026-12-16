package storage

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/parser"
)

func authorValues(authors []TweetAuthor) []string {
	values := make([]string, len(authors))
	for i, a := range authors {
		values[i] = a.Value
	}
	return values
}

func assertAuthorValues(t *testing.T, store *Store, want ...string) {
	t.Helper()
	authors, err := store.ListTweetAuthors(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := authorValues(authors)
	if len(got) != len(want) {
		t.Fatalf("authors = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("authors = %v, want %v", got, want)
		}
	}
}

// 转推原文、引用、回复父推文的作者只作为关联推文出现时，不进入推文页的用户列表。
func TestListTweetAuthorsExcludesRelatedOnlyAuthors(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "root-authors.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	job, err := store.CreateArchiveJob(ctx, JobDraft{Kind: JobKindUser, Input: "alice", ArchiveMode: ArchiveTweets})
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	alice := parser.Author{ID: "1", ScreenName: "alice", Name: "Alice"}
	rtSource := parser.TweetData{ID: "10", Text: "original", CreatedAt: base, Author: parser.Author{ID: "2", ScreenName: "bob", Name: "Bob"}}
	quoted := parser.TweetData{ID: "11", Text: "quoted", CreatedAt: base, Author: parser.Author{ID: "3", ScreenName: "carol", Name: "Carol"}}
	parent := parser.TweetData{ID: "12", Text: "parent", CreatedAt: base, Author: parser.Author{ID: "4", ScreenName: "dave", Name: "Dave"}}
	tweets := []parser.TweetData{
		{ID: "20", Text: "RT", CreatedAt: base.Add(time.Hour), Author: alice, RetweetedTweetID: rtSource.ID, Related: []parser.TweetData{rtSource}},
		{ID: "21", Text: "quote", CreatedAt: base.Add(2 * time.Hour), Author: alice, QuotedTweetID: quoted.ID, Related: []parser.TweetData{quoted}},
		{ID: "22", Text: "reply", CreatedAt: base.Add(3 * time.Hour), Author: alice, ReplyToID: parent.ID, Related: []parser.TweetData{parent}},
	}
	if err := store.ArchiveTweet(ctx, job.ID, tweets[0], "not_requested"); err != nil {
		t.Fatal(err)
	}
	items := []ArchiveTweetBatchItem{
		{Tweet: tweets[1], BodyStatus: "archived", MediaStatus: "not_requested"},
		{Tweet: tweets[2], BodyStatus: "archived", MediaStatus: "not_requested"},
	}
	if err := store.PrepareArchiveTweetsBatch(ctx, job.ID, items); err != nil {
		t.Fatal(err)
	}
	assertAuthorValues(t, store, "alice")

	// 关联作者的推文仍然归档，按作者筛选可以查到。
	page, err := store.ListTweets(ctx, TweetFilter{Author: "bob"})
	if err != nil || page.Pagination.Total != 1 {
		t.Fatalf("bob tweets = %+v err=%v", page, err)
	}

	// 缓存已建立后，再写入仅关联的新作者不改变列表；该作者被直接归档后才出现。
	erin := parser.TweetData{ID: "13", Text: "erin", CreatedAt: base, Author: parser.Author{ID: "5", ScreenName: "erin", Name: "Erin"}}
	if err := store.ArchiveTweet(ctx, job.ID, parser.TweetData{ID: "23", Text: "RT", CreatedAt: base.Add(4 * time.Hour), Author: alice, RetweetedTweetID: erin.ID, Related: []parser.TweetData{erin}}, "not_requested"); err != nil {
		t.Fatal(err)
	}
	assertAuthorValues(t, store, "alice")
	link, err := store.CreateArchiveJob(ctx, JobDraft{Kind: JobKindTweetLink, Input: "https://x.com/bob/status/10", ArchiveMode: ArchiveTweets})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ArchiveTweet(ctx, link.ID, rtSource, "not_requested"); err != nil {
		t.Fatal(err)
	}
	assertAuthorValues(t, store, "alice", "bob")

	// 已是根推文的作者再作为关联推文出现时，不会被降级。
	if err := store.ArchiveTweet(ctx, job.ID, parser.TweetData{ID: "24", Text: "RT again", CreatedAt: base.Add(5 * time.Hour), Author: alice, RetweetedTweetID: rtSource.ID, Related: []parser.TweetData{rtSource}}, "not_requested"); err != nil {
		t.Fatal(err)
	}
	assertAuthorValues(t, store, "alice", "bob")
}

// 长串归档包含回复时，他人的回复照常归档但作者不是任务目标。
func TestListTweetAuthorsExcludesNotRootBatchItems(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "thread-authors.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	job, err := store.CreateArchiveJob(ctx, JobDraft{Kind: JobKindThread, Input: "replies:https://x.com/alice/status/1", ArchiveMode: ArchiveTweets})
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	items := []ArchiveTweetBatchItem{
		{Tweet: parser.TweetData{ID: "1", Text: "head", CreatedAt: base, Author: parser.Author{ID: "1", ScreenName: "alice"}}, BodyStatus: "archived", MediaStatus: "not_requested"},
		{Tweet: parser.TweetData{ID: "2", Text: "reply", CreatedAt: base.Add(time.Minute), Author: parser.Author{ID: "2", ScreenName: "bob"}}, BodyStatus: "archived", MediaStatus: "not_requested", NotRoot: true},
	}
	if err := store.PrepareArchiveTweetsBatch(ctx, job.ID, items); err != nil {
		t.Fatal(err)
	}
	assertAuthorValues(t, store, "alice")
	page, err := store.ListTweets(ctx, TweetFilter{JobID: job.ID})
	if err != nil || page.Pagination.Total != 2 {
		t.Fatalf("thread tweets = %+v err=%v", page, err)
	}
}

// 升级旧库时按 tweet_relations 推断关联推文作者。
func TestBackfillTweetsIsRoot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "backfill.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	userJob, err := store.CreateArchiveJob(ctx, JobDraft{Kind: JobKindUser, Input: "alice", ArchiveMode: ArchiveTweets})
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	alice := parser.Author{ID: "1", ScreenName: "alice"}
	bob := parser.TweetData{ID: "10", Text: "bob", CreatedAt: base, Author: parser.Author{ID: "2", ScreenName: "bob"}}
	carol := parser.TweetData{ID: "11", Text: "carol", CreatedAt: base, Author: parser.Author{ID: "3", ScreenName: "carol"}}
	dave := parser.TweetData{ID: "12", Text: "dave", CreatedAt: base, Author: parser.Author{ID: "4", ScreenName: "dave"}}
	for _, tweet := range []parser.TweetData{
		{ID: "20", Text: "RT", CreatedAt: base, Author: alice, RetweetedTweetID: bob.ID, Related: []parser.TweetData{bob}},
		{ID: "21", Text: "RT", CreatedAt: base, Author: alice, RetweetedTweetID: carol.ID, Related: []parser.TweetData{carol}},
		{ID: "22", Text: "RT", CreatedAt: base, Author: alice, RetweetedTweetID: dave.ID, Related: []parser.TweetData{dave}},
	} {
		if err := store.ArchiveTweet(ctx, userJob.ID, tweet, "not_requested"); err != nil {
			t.Fatal(err)
		}
	}
	// carol 另有一条直接归档的推文；dave 被转推的那条正是单条链接任务的目标。
	if err := store.ArchiveTweet(ctx, userJob.ID, parser.TweetData{ID: "30", Text: "carol own", CreatedAt: base, Author: carol.Author}, "not_requested"); err != nil {
		t.Fatal(err)
	}
	linkJob, err := store.CreateArchiveJob(ctx, JobDraft{Kind: JobKindTweetLink, Input: "https://x.com/dave/status/12", ArchiveMode: ArchiveTweets})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ArchiveTweet(ctx, linkJob.ID, dave, "not_requested"); err != nil {
		t.Fatal(err)
	}
	// 模拟 v18 旧库：所有推文 is_root 都是默认值 1，迁移尚未执行。
	if _, err := store.db.Exec(`UPDATE tweets SET is_root = 1; DELETE FROM schema_migrations WHERE name = 'backfill_tweets_is_root'; PRAGMA user_version = 18;`); err != nil {
		t.Fatal(err)
	}
	store.Close()

	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	assertAuthorValues(t, store, "alice", "carol", "dave")
	var bobRoot bool
	if err := store.db.Get(&bobRoot, `SELECT is_root FROM tweets WHERE id = '10'`); err != nil || bobRoot {
		t.Fatalf("bob is_root = %v err=%v", bobRoot, err)
	}
}
