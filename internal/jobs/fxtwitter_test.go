package jobs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

func TestTweetArchiveFallsBackToFxTwitterWhenAuthUnavailable(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "fx-fallback.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "api.fxtwitter.test" {
			http.Error(w, "unexpected target", http.StatusBadGateway)
			return
		}
		if r.URL.Path != "/2/status/777" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"code":200,"message":"OK","status":{
			"id":"777","text":"from fxtwitter","created_timestamp":1700000000,
			"author":{"id":"42","name":"Alice","screen_name":"alice"},
			"likes":5
		}}`)
	}))
	defer proxy.Close()
	t.Setenv("OPEN_XDOWNLOAD_FXTWITTER_BASE_URL", "http://api.fxtwitter.test")

	if _, err := store.UpdateConfig(ctx, config.AppConfig{DownloadDir: t.TempDir(), MaxConcurrency: 1, ProxyURL: proxy.URL}); err != nil {
		t.Fatal(err)
	}
	manager := NewManager(store, parser.NewService(), NewEventBus())
	manager.SetXSourceFactory(func(context.Context, config.AppConfig) (xapi.Source, error) {
		return nil, errors.New("no X account available")
	})
	job, err := store.CreateArchiveJob(ctx, storage.JobDraft{
		Kind:        storage.JobKindTweetLink,
		Input:       "https://x.com/alice/status/777",
		ArchiveMode: storage.ArchiveTweets,
	})
	if err != nil {
		t.Fatal(err)
	}

	manager.processTweetLink(ctx, ctx, job)
	result, err := store.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != storage.JobCompleted {
		t.Fatalf("job status = %s error = %q, want completed via FxTwitter", result.Status, result.Error)
	}
	archived, err := store.GetTweet(ctx, "777")
	if err != nil {
		t.Fatal(err)
	}
	if archived.Text != "from fxtwitter" || archived.Author.ScreenName != "alice" || !strings.Contains(archived.URL, "/status/777") {
		t.Fatalf("archived tweet = %+v", archived.TweetData)
	}
}

func TestWalkFxTwitterUserTweetsPaginatesAndFiltersAuthors(t *testing.T) {
	const pageOne = `{"code":200,"results":[
		{"type":"status","id":"300","text":"own newest","created_timestamp":1700000100,
		 "author":{"id":"42","name":"Alice","screen_name":"alice"}},
		{"type":"status","id":"299","text":"parent from other","created_timestamp":1700000050,
		 "author":{"id":"7","name":"Bob","screen_name":"bob"}},
		{"type":"status","id":"290","text":"own reply","created_timestamp":1700000000,
		 "author":{"id":"42","name":"Alice","screen_name":"alice"},
		 "replying_to":{"screen_name":"bob","status":"289"}}
	],"cursor":{"bottom":"C1"}}`
	const pageTwo = `{"code":200,"results":[
		{"type":"status","id":"280","text":"own older","created_timestamp":1699999000,
		 "author":{"id":"42","name":"Alice","screen_name":"alice"}}
	],"cursor":{"bottom":""}}`
	var cursors []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/2/profile/id:42/statuses" || r.URL.Query().Get("with_replies") != "true" {
			t.Errorf("unexpected request %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		cursors = append(cursors, r.URL.Query().Get("cursor"))
		if r.URL.Query().Get("cursor") == "" {
			_, _ = w.Write([]byte(pageOne))
			return
		}
		_, _ = w.Write([]byte(pageTwo))
	}))
	defer server.Close()
	t.Setenv("OPEN_XDOWNLOAD_FXTWITTER_BASE_URL", server.URL)

	manager := &Manager{parser: parser.NewService()}
	state := storage.TweetSync{UserID: "42"}
	var pages []xapi.TweetTimelinePage
	savePage := func(page xapi.TweetTimelinePage) error {
		pages = append(pages, page)
		state.Cursor = page.Cursor
		state.HeadID = page.HeadID
		if page.Complete {
			state.Cursor = ""
		}
		return nil
	}
	saved, err := manager.walkFxTwitterUserTweets(context.Background(), config.AppConfig{}, xapi.User{ID: "42", ScreenName: "alice"}, &state, "", parser.ParseOptions{}, savePage)
	if err != nil {
		t.Fatalf("walkFxTwitterUserTweets: %v", err)
	}
	if saved != 2 || len(pages) != 2 {
		t.Fatalf("saved=%d pages=%d", saved, len(pages))
	}
	if len(cursors) != 2 || cursors[0] != "" || cursors[1] != "C1" {
		t.Fatalf("cursors = %v", cursors)
	}
	if len(pages[0].Tweets) != 2 || pages[0].Tweets[0].ID != "300" || pages[0].Tweets[1].ID != "290" {
		t.Fatalf("page0 tweets = %+v", pages[0].Tweets)
	}
	if pages[0].Cursor != "fx:C1" || pages[0].Complete || pages[0].HeadID != "300" {
		t.Fatalf("page0 meta = cursor:%q complete:%v head:%q", pages[0].Cursor, pages[0].Complete, pages[0].HeadID)
	}
	if len(pages[1].Tweets) != 1 || pages[1].Tweets[0].ID != "280" || !pages[1].Complete || pages[1].Cursor != "" {
		t.Fatalf("page1 = %+v", pages[1])
	}
}

func TestArchiveFullTimelineUsesFxTwitterForPublicUser(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(filepath.Join(t.TempDir(), "fx-timeline.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := config.AppConfig{DownloadDir: t.TempDir(), StorageType: config.StorageLocal}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/2/profile/id:42/statuses" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"code":200,"results":[
			{"type":"status","id":"200","text":"hello from fxtwitter","created_timestamp":1700000000,
			 "author":{"id":"42","name":"Alice","screen_name":"alice"}},
			{"type":"status","id":"199","text":"reply from fxtwitter","created_timestamp":1699999900,
			 "author":{"id":"42","name":"Alice","screen_name":"alice"},
			 "replying_to":{"screen_name":"bob","status":"198"}}
		],"cursor":{"bottom":""}}`))
	}))
	defer server.Close()
	t.Setenv("OPEN_XDOWNLOAD_FXTWITTER_BASE_URL", server.URL)

	user := xapi.User{ID: "42", ScreenName: "alice", Name: "Alice"}
	if _, err := store.UpsertUser(ctx, storageUser(user)); err != nil {
		t.Fatal(err)
	}
	manager := NewManager(store, parser.NewService(), NewEventBus())
	entity, dir, err := manager.ensureUserEntity(ctx, cfg, user)
	if err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateArchiveJob(ctx, storage.JobDraft{
		Kind:        storage.JobKindUser,
		Input:       "alice",
		ArchiveMode: storage.ArchiveTweets,
		Backfill:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	stats, err := manager.archiveFullTimeline(ctx, ctx, job, cfg, nil, user, entity, dir, nil, nil)
	if err != nil {
		t.Fatalf("archiveFullTimeline: %v", err)
	}
	if stats.Tweets != 2 {
		t.Fatalf("stats.Tweets = %d, want 2", stats.Tweets)
	}
	archived, err := store.GetTweet(ctx, "200")
	if err != nil {
		t.Fatal(err)
	}
	if archived.Text != "hello from fxtwitter" || archived.Author.ScreenName != "alice" {
		t.Fatalf("archived = %+v", archived.TweetData)
	}
	reply, err := store.GetTweet(ctx, "199")
	if err != nil || reply.ReplyToID != "198" {
		t.Fatalf("reply = %+v %v", reply, err)
	}
	syncState, err := store.GetTweetSync(ctx, "42")
	if err != nil {
		t.Fatal(err)
	}
	if syncState.Status != "completed" || syncState.LastID != "200" || syncState.Cursor != "" {
		t.Fatalf("tweet sync = %+v", syncState)
	}
}

func TestWalkFxTwitterUserTweetsDoesNotStopOnMixedOrderPage(t *testing.T) {
	const pageOne = `{"code":200,"results":[
		{"type":"status","id":"240","text":"older own tweet","created_timestamp":1700000000,
		 "author":{"id":"42","name":"Alice","screen_name":"alice"}},
		{"type":"status","id":"300","text":"newer own tweet after inversion","created_timestamp":1700000100,
		 "author":{"id":"42","name":"Alice","screen_name":"alice"}}
	],"cursor":{"bottom":"C1"}}`
	const pageTwo = `{"code":200,"results":[
		{"type":"status","id":"230","text":"old own tweet page two","created_timestamp":1699999000,
		 "author":{"id":"42","name":"Alice","screen_name":"alice"}}
	],"cursor":{"bottom":""}}`
	var cursors []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cursors = append(cursors, r.URL.Query().Get("cursor"))
		if r.URL.Query().Get("cursor") == "" {
			_, _ = w.Write([]byte(pageOne))
			return
		}
		_, _ = w.Write([]byte(pageTwo))
	}))
	defer server.Close()
	t.Setenv("OPEN_XDOWNLOAD_FXTWITTER_BASE_URL", server.URL)

	manager := &Manager{parser: parser.NewService()}
	state := storage.TweetSync{UserID: "42"}
	var pages []xapi.TweetTimelinePage
	savePage := func(page xapi.TweetTimelinePage) error {
		pages = append(pages, page)
		return nil
	}
	saved, err := manager.walkFxTwitterUserTweets(context.Background(), config.AppConfig{}, xapi.User{ID: "42", ScreenName: "alice"}, &state, "250", parser.ParseOptions{}, savePage)
	if err != nil {
		t.Fatalf("walkFxTwitterUserTweets: %v", err)
	}
	if saved != 2 || len(pages) != 2 {
		t.Fatalf("saved=%d pages=%d cursors=%v, want continue to page 2 because page 1 contains newer tweet", saved, len(pages), cursors)
	}
	if len(cursors) != 2 || cursors[1] != "C1" {
		t.Fatalf("cursors = %v", cursors)
	}
	if pages[0].Complete {
		t.Fatalf("page0 must not complete early: %+v", pages[0])
	}
	if len(pages[0].Tweets) != 1 || pages[0].Tweets[0].ID != "300" {
		t.Fatalf("page0 tweets = %+v, want only newer tweet 300", pages[0].Tweets)
	}
	if !pages[1].Complete || len(pages[1].Tweets) != 0 {
		t.Fatalf("page1 = complete:%v tweets:%+v, want all older -> complete with no new tweets", pages[1].Complete, pages[1].Tweets)
	}
}

func TestWalkFxTwitterUserTweetsCapsHeadIDOnFailedOwnTweet(t *testing.T) {
	const payload = `{"code":200,"results":[
		{"type":"status","id":"300","text":"newest good","created_timestamp":1700000100,
		 "author":{"id":"42","name":"Alice","screen_name":"alice"}},
		{"type":"status","id":"250","text":"broken date","created_at":"not-a-date",
		 "author":{"id":"42","name":"Alice","screen_name":"alice"}}
	],"cursor":{"bottom":""}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(payload))
	}))
	defer server.Close()
	t.Setenv("OPEN_XDOWNLOAD_FXTWITTER_BASE_URL", server.URL)

	manager := &Manager{parser: parser.NewService()}
	state := storage.TweetSync{UserID: "42"}
	var pages []xapi.TweetTimelinePage
	saved, err := manager.walkFxTwitterUserTweets(context.Background(), config.AppConfig{}, xapi.User{ID: "42", ScreenName: "alice"}, &state, "", parser.ParseOptions{}, func(page xapi.TweetTimelinePage) error {
		pages = append(pages, page)
		return nil
	})
	if err != nil || saved != 1 || len(pages) != 1 {
		t.Fatalf("saved=%d err=%v pages=%d", saved, err, len(pages))
	}
	if pages[0].HeadID != "249" {
		t.Fatalf("HeadID = %q, want 249 capped below failed tweet 250 (seen %d tweets)", pages[0].HeadID, len(pages[0].Tweets))
	}
	if len(pages[0].Tweets) != 1 || pages[0].Tweets[0].ID != "300" {
		t.Fatalf("tweets = %+v", pages[0].Tweets)
	}
}
