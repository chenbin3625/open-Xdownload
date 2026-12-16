package jobs

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

// parseFailSearchRequester 第 1 轮：第 1 页推文 300 正常，第 2 页推文 299 结构异常；
// 第 2 轮起 299 恢复正常。
type parseFailSearchRequester struct{ calls int }

func (r *parseFailSearchRequester) GraphQL(_ context.Context, _ string, values url.Values) ([]byte, error) {
	r.calls++
	tweet := func(id, text string) string {
		return `{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{"rest_id":"` + id + `","core":{"user_results":{"result":{"rest_id":"112","core":{"name":"Bob","screen_name":"bob"}}}},"legacy":{"full_text":"` + text + `","created_at":"Tue Nov 10 13:00:00 +0000 2026"}}}}}}`
	}
	entries := tweet("300", "first") + `,{"content":{"__typename":"TimelineTimelineCursor","cursorType":"Bottom","value":"secondPage"}}`
	if strings.Contains(values.Get("variables"), `"cursor":"secondPage"`) {
		entries = `{"content":{"__typename":"TimelineTimelineItem","itemContent":{"tweet_results":{"result":{"__typename":"Tweet","rest_id":"299"}}}}}`
		if r.calls > 2 {
			entries = tweet("299", "recovered")
		}
	}
	return []byte(`{"data":{"search_by_raw_query":{"search_timeline":{"timeline":{"instructions":[{"__typename":"TimelineAddEntries","entries":[` + entries + `]}]}}}}}`), nil
}

func TestSearchArchiveParseFailureRetriedNextRun(t *testing.T) {
	ctx := t.Context()
	m, s, cfg := newDedupTestManager(t, t.TempDir())
	cfg.IncrementalArchive = true
	requester := &parseFailSearchRequester{}
	const key = "search:latest:topic"
	stopIDs := []string{}
	for run := 0; run < 2; run++ {
		job, err := s.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindSearch, Input: "topic", ArchiveMode: storage.ArchiveTweets})
		if err != nil {
			t.Fatal(err)
		}
		m.runTimelineStreamJob(ctx, ctx, job, cfg, &stubXSource{}, xapi.User{}, key, "search", func(opts xapi.TweetTimelineOptions, save func(xapi.TweetTimelinePage) error) error {
			stopIDs = append(stopIDs, opts.StopID)
			return xapi.WalkSearchTimeline(ctx, requester, "topic", "Latest", opts, save)
		})
		state, err := s.GetTweetSync(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		if run == 0 && xapi.TweetIDNewerThan(state.LastID, "298") {
			t.Fatalf("run 1 advanced LastID past failed tweet 299: %+v", state)
		}
	}
	if _, err := s.GetTweet(ctx, "299"); err != nil {
		t.Fatalf("tweet 299 missing after retry run (stopIDs=%v): %v", stopIDs, err)
	}
	state, err := s.GetTweetSync(ctx, key)
	if err != nil || state.LastID != "300" || state.Status != "completed" {
		t.Fatalf("final sync = %+v, %v; want LastID=300 completed", state, err)
	}
}

// fullTimelineRequester 模拟全文时间线：第 1 轮第 2 页的 299 缺少 legacy，之后恢复。
type fullTimelineRequester struct{ calls int }

func (r *fullTimelineRequester) GraphQL(_ context.Context, _ string, values url.Values) ([]byte, error) {
	r.calls++
	tweet := func(id string) string {
		return `{"content":{"__typename":"TimelineTimelineItem","content":{"__typename":"TimelineTweet","tweet_results":{"result":{"__typename":"Tweet","rest_id":"` + id + `","legacy":{"full_text":"text ` + id + `","created_at":"Tue Nov 10 12:00:00 +0000 2026"},"core":{"user_results":{"result":{"rest_id":"42","core":{"screen_name":"alice","name":"Alice"}}}}}}}}}`
	}
	entries := tweet("300") + `,{"content":{"__typename":"TimelineTimelineCursor","cursor_type":"Bottom","value":"secondPage"}}`
	if strings.Contains(values.Get("variables"), `"cursor":"secondPage"`) {
		entries = `{"content":{"__typename":"TimelineTimelineItem","content":{"__typename":"TimelineTweet","tweet_results":{"result":{"__typename":"Tweet","rest_id":"299"}}}}}`
		if r.calls > 2 {
			entries = tweet("299")
		}
	}
	return []byte(`{"data":{"user_result_by_screen_name":{"result":{"profile_with_replies_timeline_v2":{"timeline":{"instructions":[{"__typename":"TimelineAddEntries","entries":[` + entries + `]}]}}}}}}`), nil
}

func TestFullTimelineParseFailureRetriedNextRun(t *testing.T) {
	ctx := t.Context()
	m, s, cfg := newDedupTestManager(t, t.TempDir())
	cfg.IncrementalArchive = true
	user := xapi.User{ID: "42", ScreenName: "alice", Name: "Alice"}
	if _, err := s.UpsertUser(ctx, storageUser(user)); err != nil {
		t.Fatal(err)
	}
	entity, dir, err := m.ensureUserEntity(ctx, cfg, user)
	if err != nil {
		t.Fatal(err)
	}
	requester := &fullTimelineRequester{}
	pool := &stubXSource{walkTweets: func(ctx context.Context, user xapi.User, opts xapi.TweetTimelineOptions, save func(xapi.TweetTimelinePage) error) error {
		return xapi.WalkUserTweets(ctx, requester, user, opts, save)
	}}
	for run := 0; run < 2; run++ {
		job, err := s.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindUser, Input: "alice", ArchiveMode: storage.ArchiveTweets})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := m.archiveFullTimeline(ctx, ctx, job, cfg, pool, user, entity, dir, nil, nil); err != nil {
			t.Fatalf("run %d: %v", run+1, err)
		}
		state, err := s.GetTweetSync(ctx, user.ID)
		if err != nil {
			t.Fatal(err)
		}
		if run == 0 && xapi.TweetIDNewerThan(state.LastID, "298") {
			t.Fatalf("run 1 advanced LastID past failed tweet 299: %+v", state)
		}
	}
	if _, err := s.GetTweet(ctx, "299"); err != nil {
		t.Fatalf("tweet 299 missing after retry run: %v", err)
	}
	if state, err := s.GetTweetSync(ctx, user.ID); err != nil || state.LastID != "300" {
		t.Fatalf("final sync = %+v, %v; want LastID=300", state, err)
	}
}
