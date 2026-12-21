package filestore

import (
	"strings"
	"testing"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
)

func TestTemplatePathDisplayNameAndDateNamingStrategies(t *testing.T) {
	created := time.Date(2026, 11, 11, 8, 30, 0, 0, time.UTC)
	tweet := parser.TweetData{
		ID:        "2001",
		Text:      "秋日街景摄影",
		CreatedAt: created,
		Author: parser.Author{
			ID:         "42",
			Name:       "张三 / 摄影",
			ScreenName: "zhangsan",
		},
	}
	media := parser.Media{ID: "m1", Type: "photo"}

	rule := config.AssetRule{
		TargetID:          "local",
		DirectoryTemplate: "{display_name} (@{username})",
		FilenameTemplate:  "[{date}]{text}-{index}.{ext}",
	}
	got, err := TemplatePath(rule, config.AssetImage, tweet, media, 0, "jpg")
	if err != nil {
		t.Fatalf("TemplatePath() error = %v", err)
	}
	want := "张三 _ 摄影 (@zhangsan)/[2026-11-11]秋日街景摄影-1.jpg"
	if got != want {
		t.Fatalf("TemplatePath() = %q, want %q", got, want)
	}

	gotSecond, err := TemplatePath(rule, config.AssetImage, tweet, media, 1, "jpg")
	if err != nil {
		t.Fatalf("TemplatePath(index=1) error = %v", err)
	}
	wantSecond := "张三 _ 摄影 (@zhangsan)/[2026-11-11]秋日街景摄影-2.jpg"
	if gotSecond != wantSecond {
		t.Fatalf("TemplatePath(index=1) = %q, want %q", gotSecond, wantSecond)
	}

	// Empty display name falls back to screenName.
	noNameTweet := tweet
	noNameTweet.Author.Name = "   "
	gotFallback, err := TemplatePath(config.AssetRule{
		TargetID:          "local",
		DirectoryTemplate: "{kind}/{display_name} (@{username})",
		FilenameTemplate:  "{date}_{text}_{index}.{ext}",
	}, config.AssetVideo, noNameTweet, media, 0, "mp4")
	if err != nil {
		t.Fatalf("TemplatePath(fallback display_name) error = %v", err)
	}
	wantFallback := "video/zhangsan (@zhangsan)/2026-11-11_秋日街景摄影_1.mp4"
	if gotFallback != wantFallback {
		t.Fatalf("TemplatePath(fallback) = %q, want %q", gotFallback, wantFallback)
	}

	// Long tweet text still preserves [YYYY-MM-DD] prefix, index, and extension.
	longTweet := tweet
	longTweet.Text = strings.Repeat("很长的正文", 80)
	gotLong, err := TemplatePath(rule, config.AssetImage, longTweet, media, 2, "png")
	if err != nil {
		t.Fatalf("TemplatePath(long text) error = %v", err)
	}
	if !strings.Contains(gotLong, "/[2026-11-11]") || !strings.HasSuffix(gotLong, "-3.png") {
		t.Fatalf("TemplatePath(long text) = %q, want [2026-11-11] prefix and -3.png suffix", gotLong)
	}
}

func TestSafeAssetSegmentReappliesTrimAndReservedCheckAfterTruncation(t *testing.T) {
	created := time.Date(2026, 11, 11, 8, 30, 0, 0, time.UTC)
	// 73 CJK runes = 219 UTF-8 bytes; appending " (@alice)" makes 229 bytes,
	// so truncating to 220 bytes lands right on the space before "(@alice)".
	cjk219 := strings.Repeat("摄", 73)
	if len(cjk219) != 219 {
		t.Fatalf("len(cjk219) = %d, want 219", len(cjk219))
	}
	tweet := parser.TweetData{
		ID:        "2002",
		Text:      "ok",
		CreatedAt: created,
		Author: parser.Author{
			ID:         "42",
			Name:       cjk219,
			ScreenName: "alice",
		},
	}
	media := parser.Media{ID: "m1", Type: "photo"}
	rule := config.AssetRule{
		TargetID:          "local",
		DirectoryTemplate: "{display_name} (@{username})",
		FilenameTemplate:  "{tweet_id}.{ext}",
	}
	got, err := TemplatePath(rule, config.AssetImage, tweet, media, 0, "jpg")
	if err != nil {
		t.Fatalf("TemplatePath() error = %v", err)
	}
	dirSeg := strings.SplitN(got, "/", 2)[0]
	if strings.HasSuffix(dirSeg, " ") || strings.HasSuffix(dirSeg, ".") {
		t.Fatalf("directory segment %q ends with trailing space/dot after 220-byte truncation", dirSeg)
	}
	if dirSeg != cjk219 {
		t.Fatalf("directory segment = %q, want %q", dirSeg, cjk219)
	}

	// Trailing dots, Cf runes, and Windows reserved names revealed after 220-byte truncation.
	if seg := safeAssetSegment(strings.Repeat("a", 218) + "..suffix"); seg != strings.Repeat("a", 218) {
		t.Fatalf("trailing dots after truncation: got %q", seg)
	}
	if seg := safeAssetSegment("a" + strings.Repeat("\u200d", 80) + "z"); seg != "a" {
		t.Fatalf("trailing Cf after truncation: got %q", seg)
	}
	if seg := safeAssetSegment("CON" + strings.Repeat(" ", 218) + "tail"); seg != "_CON" {
		t.Fatalf("Windows reserved name after truncation: got %q, want _CON", seg)
	}
	if seg := safeAssetSegment(strings.Repeat(" ", 220) + "tail"); seg != "tail" {
		t.Fatalf("leading spaces before tail: got %q, want tail", seg)
	}
	// If truncation leaves only dots/spaces (e.g. via a segment starting with valid char? Not possible if cleanAssetSegment runs first),
	// verify finalizeAssetSegment still guards empty/dot results.
	if seg := finalizeAssetSegment("..."); seg != "_" {
		t.Fatalf("finalizeAssetSegment(...) = %q, want _", seg)
	}
}
