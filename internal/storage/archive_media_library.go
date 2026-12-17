package storage

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/chenbin3625/open-Xdownload/internal/downloader"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
)

// ArchivedMediaEntry is one media item recorded in a tweet, including media
// items that do not yet have a download row.
type ArchivedMediaEntry struct {
	TweetID    string           `json:"tweetId" db:"tweet_id"`
	ScreenName string           `json:"screenName" db:"screen_name"`
	MediaID    string           `json:"mediaId" db:"media_id"`
	Position   int              `json:"position" db:"position"`
	Type       parser.MediaType `json:"type" db:"media_type"`
	SourceURL  string           `json:"sourceUrl" db:"source_url"`
	PreviewURL string           `json:"previewUrl,omitempty" db:"preview_url"`
	Status     string           `json:"status" db:"status"`
	DownloadID int64            `json:"downloadId,omitempty" db:"download_id"`
}

type ArchivedMediaCounts struct {
	Total      int `json:"total"`
	Downloaded int `json:"downloaded"`
	Missing    int `json:"missing"`
}

type ArchivedMediaPage struct {
	Items      []ArchivedMediaEntry `json:"items"`
	Counts     ArchivedMediaCounts  `json:"counts"`
	Pagination Pagination           `json:"pagination"`
}

type archivedMediaRow struct {
	TweetID    string `db:"tweet_id"`
	ScreenName string `db:"screen_name"`
	MediaID    string `db:"media_id"`
	Position   int    `db:"position"`
	Payload    string `db:"payload"`
}

// ListArchivedMedia derives media-level status from archive_media/tweet_media
// and downloads. This keeps tweet-only archives visible in the media library.
func (s *Store) ListArchivedMedia(ctx context.Context, tweetID string, jobID int64, author, search, status string, page, pageSize int) (ArchivedMediaPage, error) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 200 {
		pageSize = 60
	}
	where := []string{"1=1"}
	args := []any{}
	if tweetID = strings.TrimSpace(tweetID); tweetID != "" {
		where = append(where, "tm.tweet_id=?")
		args = append(args, tweetID)
	}
	if jobID > 0 {
		where = append(where, "EXISTS (SELECT 1 FROM tweet_jobs tj_filter WHERE tj_filter.tweet_id=tm.tweet_id AND tj_filter.job_id=?)")
		args = append(args, jobID)
	}
	if author = strings.TrimPrefix(strings.TrimSpace(author), "@"); author != "" {
		where = append(where, "lower(t.screen_name)=lower(?)")
		args = append(args, author)
	}
	if search = strings.TrimSpace(search); search != "" {
		where = append(where, "(instr(lower(t.body),lower(?))>0 OR instr(lower(tm.tweet_id),lower(?))>0 OR instr(lower(m.source_url),lower(?))>0)")
		args = append(args, search, search, search)
	}
	var rows []archivedMediaRow
	query := `SELECT tm.tweet_id,t.screen_name,tm.media_id,tm.position,m.payload
FROM tweet_media tm JOIN archive_media m ON m.id=tm.media_id JOIN tweets t ON t.id=tm.tweet_id
WHERE ` + strings.Join(where, " AND ") + ` ORDER BY t.published_at DESC,t.id DESC,tm.position,tm.media_id`
	if err := s.reader().SelectContext(ctx, &rows, query, args...); err != nil {
		return ArchivedMediaPage{}, err
	}
	items := make([]ArchivedMediaEntry, 0, len(rows))
	allItems := make([]ArchivedMediaEntry, 0, len(rows))
	for _, row := range rows {
		var media parser.Media
		if err := json.Unmarshal([]byte(row.Payload), &media); err != nil {
			continue
		}
		url := parser.MediaDownloadURL(media)
		key := downloader.MediaIdentity(url)
		var download *DownloadRecord
		if key != "" {
			copies, err := s.FindDownloadsByMediaKey(ctx, key, 100)
			if err != nil {
				return ArchivedMediaPage{}, err
			}
			for i := range copies {
				download = &copies[i]
				if copies[i].TweetID == row.TweetID {
					break
				}
			}
		}
		item := ArchivedMediaEntry{TweetID: row.TweetID, ScreenName: row.ScreenName, MediaID: row.MediaID, Position: row.Position, Type: media.Type, SourceURL: url, PreviewURL: media.PreviewURL, Status: "missing"}
		if download != nil {
			item.Status, item.DownloadID = "downloaded", download.ID
		}
		allItems = append(allItems, item)
		if status == "" || item.Status == status {
			items = append(items, item)
		}
	}
	counts := ArchivedMediaCounts{Total: len(allItems)}
	for _, item := range allItems {
		if item.Status == "downloaded" {
			counts.Downloaded++
		}
	}
	counts.Missing = counts.Total - counts.Downloaded
	result := ArchivedMediaPage{Counts: counts}
	result.Pagination = Pagination{Page: page, PageSize: pageSize, Total: len(items), TotalPages: (len(items) + pageSize - 1) / pageSize}
	if result.Pagination.TotalPages == 0 {
		result.Pagination.TotalPages = 1
	}
	start := (page - 1) * pageSize
	if start < len(items) {
		end := start + pageSize
		if end > len(items) {
			end = len(items)
		}
		result.Items = items[start:end]
	} else {
		result.Items = []ArchivedMediaEntry{}
	}
	return result, nil
}

func (s *Store) ArchivedMediaForDownload(ctx context.Context, tweetID, mediaID string) (parser.TweetData, parser.Media, int, error) {
	var row struct {
		Tweet    string `db:"tweet"`
		Media    string `db:"media"`
		Position int    `db:"position"`
	}
	if err := s.reader().GetContext(ctx, &row, `SELECT t.payload AS tweet,m.payload AS media,tm.position FROM tweet_media tm JOIN archive_media m ON m.id=tm.media_id JOIN tweets t ON t.id=tm.tweet_id WHERE tm.tweet_id=? AND tm.media_id=?`, tweetID, mediaID); err != nil {
		return parser.TweetData{}, parser.Media{}, 0, err
	}
	var tweet parser.TweetData
	var media parser.Media
	if err := json.Unmarshal([]byte(row.Tweet), &tweet); err != nil {
		return tweet, media, 0, err
	}
	if err := json.Unmarshal([]byte(row.Media), &media); err != nil {
		return tweet, media, 0, err
	}
	return tweet, media, row.Position, nil
}

func (s *Store) HasActiveMediaURLJob(ctx context.Context, mediaURL string) (bool, error) {
	var exists bool
	err := s.reader().GetContext(ctx, &exists, `SELECT EXISTS(SELECT 1 FROM jobs WHERE kind=? AND input=? AND status IN (`+activeJobStatusesSQL+`))`, JobKindMediaURL, mediaURL)
	return exists, err
}

// CreateHiddenMediaURLJob creates a media-library download handled by the
// normal worker while omitting it from task history. The row remains as the
// foreign-key owner of the resulting download and asset records.
func (s *Store) CreateHiddenMediaURLJob(ctx context.Context, mediaURL, tweetID string) (Job, error) {
	drafts := []JobDraft{{
		Kind:           JobKindMediaURL,
		Input:          mediaURL,
		Title:          "媒体库补下载",
		Source:         JobSourceMediaLibrary,
		TargetStatus:   strings.TrimSpace(tweetID),
		HistoryCleared: true,
	}}
	jobs, err := s.createJobs(ctx, drafts, true)
	if err != nil {
		return Job{}, err
	}
	if len(jobs) == 0 {
		return Job{}, ErrJobAlreadyActive
	}
	return jobs[0], nil
}
