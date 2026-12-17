package jobs

import (
	"testing"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/storage"
)

func TestPendingMediaFileNameMatchesDownloadNaming(t *testing.T) {
	item := storage.PendingMedia{
		TweetID:    "123",
		Position:   1,
		ScreenName: "alice",
		AuthorID:   "u-1",
		Body:       "hello https://t.co/abc",
		MediaURL:   "https://pbs.twimg.com/media/photo.jpg",
		MediaCount: 2,
	}
	if got := PendingMediaFileName(config.AppConfig{FileNamingMode: config.FileNamingTweetText}, item); got != "hello-02.jpg" {
		t.Fatalf("tweet text file name = %q, want hello-02.jpg", got)
	}
	if got := PendingMediaFileName(config.AppConfig{FileNamingMode: config.FileNamingUserTweet}, item); got != "alice-u-1-hello-02.jpg" {
		t.Fatalf("user tweet file name = %q, want alice-u-1-hello-02.jpg", got)
	}
	item.MediaCount = 1
	item.Position = 0
	item.MediaURL = "https://pbs.twimg.com/media/photo?format=jpg"
	if got := PendingMediaFileName(config.AppConfig{FileNamingMode: config.FileNamingTweetText}, item); got != "hello.jpg" {
		t.Fatalf("single media file name = %q, want hello.jpg", got)
	}
}
