package jobs

import (
	"context"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

type threadStubSource struct {
	stubXSource
	tweets []parser.TweetData
}

func (s *threadStubSource) WalkBookmarks(context.Context, string, xapi.TweetTimelineOptions, func(xapi.TweetTimelinePage) error) error {
	return nil
}
func (s *threadStubSource) WalkLikes(context.Context, xapi.User, xapi.TweetTimelineOptions, func(xapi.TweetTimelinePage) error) error {
	return nil
}
func (s *threadStubSource) WalkSearchTimeline(context.Context, string, string, xapi.TweetTimelineOptions, func(xapi.TweetTimelinePage) error) error {
	return nil
}
func (s *threadStubSource) FetchTweetThread(context.Context, string, bool, parser.ParseOptions) ([]parser.TweetData, error) {
	return s.tweets, nil
}

// 包含回复的长串任务：目标是所指推文的作者，他人的回复和更早的父推文作者不进入用户列表。
func TestThreadJobOnlyListsFocalAuthor(t *testing.T) {
	ctx := t.Context()
	m, s, _ := newDedupTestManager(t, t.TempDir())
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	source := &threadStubSource{tweets: []parser.TweetData{
		{ID: "1", Text: "parent", CreatedAt: base, ConversationID: "1", Author: parser.Author{ID: "9", ScreenName: "carol"}},
		{ID: "2", Text: "focal", CreatedAt: base.Add(time.Minute), ConversationID: "1", Author: parser.Author{ID: "1", ScreenName: "alice"}},
		{ID: "3", Text: "reply", CreatedAt: base.Add(2 * time.Minute), ConversationID: "1", Author: parser.Author{ID: "2", ScreenName: "bob"}},
	}}
	m.SetXSourceFactory(func(context.Context, config.AppConfig) (xapi.Source, error) { return source, nil })
	job, err := s.CreateArchiveJob(ctx, storage.JobDraft{Kind: storage.JobKindThread, Input: "replies:https://x.com/alice/status/2", ArchiveMode: storage.ArchiveTweets})
	if err != nil {
		t.Fatal(err)
	}
	m.processThread(ctx, ctx, job)
	page, err := s.ListTweets(ctx, storage.TweetFilter{JobID: job.ID})
	if err != nil || page.Pagination.Total != 3 {
		t.Fatalf("thread tweets = %+v err=%v", page, err)
	}
	authors, err := s.ListTweetAuthors(ctx)
	if err != nil || len(authors) != 1 || authors[0].Value != "alice" {
		t.Fatalf("authors = %+v err=%v", authors, err)
	}
}
