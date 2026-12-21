package storage

import (
	"context"

	"github.com/chenbin3625/open-Xdownload/internal/parser"
)

// PendingMedia 描述一个任务在推文采集完成、媒体尚未下载完成前已经确定的媒体文件。
// 下载完成后该媒体会出现在 downloads 中，不再属于 pending。
type PendingMedia struct {
	TweetID    string           `json:"tweetId" db:"tweet_id"`
	MediaID    string           `json:"mediaId" db:"media_id"`
	Position   int              `json:"position" db:"position"`
	ScreenName string           `json:"screenName,omitempty" db:"screen_name"`
	MediaURL   string           `json:"mediaUrl" db:"media_url"`
	PreviewURL string           `json:"previewUrl,omitempty" db:"preview_url"`
	Type       parser.MediaType `json:"type" db:"media_type"`
	// FileName 由调用方按当前文件命名配置推导，用于在下载完成前展示目标文件名。
	FileName string `json:"fileName,omitempty" db:"-"`
	// 以下字段仅用于推导 FileName，不对外暴露。
	Body       string `json:"-" db:"body"`
	AuthorID   string `json:"-" db:"author_id"`
	MediaCount int    `json:"-" db:"media_count"`
}

// JobPendingMedia 返回任务已采集但尚未落库的待下载媒体清单。推文采集会先通过
// PrepareArchiveTweetsBatch / ArchiveTweet 写入 tweet_jobs（media_status=pending）
// 与 tweet_media，因此下载开始前即可知道本次任务将下载哪些文件。
//
// 已存在对应 downloads 记录的媒体会被排除，避免与已下载列表重复。结果按任务上限
// 截断，truncated 表示还有更多记录。
func (s *Store) JobPendingMedia(ctx context.Context, jobID int64, limit int) ([]PendingMedia, bool, error) {
	if limit <= 0 || limit > MaxJobFilesPerKind {
		limit = MaxJobFilesPerKind
	}
	rows := []PendingMedia{}
	err := s.reader().SelectContext(ctx, &rows, `
SELECT
	tm.tweet_id,
	tm.media_id,
	tm.position,
	t.screen_name,
	t.author_id,
	t.body,
	m.media_type,
	trim(m.source_url) AS media_url,
	COALESCE(CASE WHEN json_valid(m.payload) THEN json_extract(m.payload, '$.previewUrl') END, '') AS preview_url,
	(SELECT COUNT(*) FROM tweet_media all_media WHERE all_media.tweet_id = tm.tweet_id) AS media_count
FROM tweet_jobs tj
JOIN jobs j ON j.id = tj.job_id AND j.history_cleared = 0
JOIN tweet_media tm ON tm.tweet_id = tj.tweet_id
JOIN archive_media m ON m.id = tm.media_id
JOIN tweets t ON t.id = tj.tweet_id
WHERE tj.job_id = ?
	AND tj.media_status = 'pending'
	AND trim(m.source_url) <> ''
	AND NOT EXISTS (
		SELECT 1 FROM downloads d
		WHERE d.tweet_id = tm.tweet_id
			AND d.tweet_id <> ''
			AND d.media_key = archive_media_key(m.source_url)
	)
ORDER BY t.published_at DESC, tm.tweet_id DESC, tm.position, tm.media_id
LIMIT ?`, jobID, limit+1)
	if err != nil {
		return nil, false, err
	}
	truncated := len(rows) > limit
	if truncated {
		rows = rows[:limit]
	}
	if rows == nil {
		rows = []PendingMedia{}
	}
	return rows, truncated, nil
}
