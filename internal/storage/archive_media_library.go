package storage

import (
	"context"
	"database/sql/driver"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/chenbin3625/open-Xdownload/internal/downloader"
	"github.com/chenbin3625/open-Xdownload/internal/filestore"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"modernc.org/sqlite"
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
	Total      int `json:"total" db:"total"`
	Downloaded int `json:"downloaded" db:"downloaded"`
	Missing    int `json:"missing" db:"missing"`
}

type ArchivedMediaPage struct {
	Items              []ArchivedMediaEntry `json:"items"`
	Counts             ArchivedMediaCounts  `json:"counts"`
	Pagination         Pagination           `json:"pagination"`
	HasActiveDownloads bool                 `json:"hasActiveDownloads"`
}

type ArchivedMediaFilter struct {
	TweetID string `json:"tweetId"`
	JobID   int64  `json:"jobId"`
	Author  string `json:"author"`
	Search  string `json:"search"`
}

type ArchivedMediaBatchResult struct {
	Jobs      []Job `json:"jobs"`
	Total     int   `json:"total"`
	Remaining int   `json:"remaining"`
}

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("archive_media_key", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		raw, ok := args[0].(string)
		if !ok {
			return "", nil
		}
		return downloader.MediaIdentity(raw), nil
	})
	sqlite.MustRegisterScalarFunction("archive_file_available", 4, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		kind, okKind := args[0].(string)
		root, okRoot := args[1].(string)
		path, okPath := args[2].(string)
		size, okSize := args[3].(int64)
		if !okKind || !okRoot || !okPath || !okSize {
			return false, nil
		}
		switch kind {
		case "file":
			_, available, _ := filestore.RegularFileSize(path, size)
			return available, nil
		case "local", "nas":
			actualSize, err := filestore.LocalAssetSize(root, path)
			return err == nil && actualSize == size, nil
		case "s3":
			// 列表以已登记的对象为准，避免每次刷新逐个访问远端。
			return true, nil
		default:
			return false, nil
		}
	})
}

// Both list and enqueue use the same file checks. Check each distinct location
// once, even when multiple tweets share the same file or asset.
const archivedMediaAvailabilitySQL = `,
storage_targets AS MATERIALIZED (
	SELECT v.version AS policy_version,
	       json_extract(target.value, '$.id') AS target_id,
	       json_extract(target.value, '$.version') AS target_version,
	       json_extract(target.value, '$.type') AS storage_type,
	       COALESCE(json_extract(target.value, '$.root'), '') AS root
	FROM storage_versions v
	JOIN json_each(v.document, '$.targets') target
),
matching_downloads AS MATERIALIZED (
	SELECT id, tweet_id, media_key, trim(file_path) AS file_path, bytes
	FROM downloads
	WHERE media_key IN (SELECT DISTINCT media_key FROM matched_media WHERE media_key <> '')
),
asset_refs AS (
	SELECT d.id, da.asset_id
	FROM matching_downloads d JOIN download_assets da ON da.download_id=d.id
	WHERE da.kind IN ('image', 'video')
	UNION
	SELECT id, substr(file_path, 7, instr(substr(file_path, 7) || '/', '/') - 1)
	FROM matching_downloads WHERE substr(file_path, 1, 6)='asset:'
),
download_locations AS MATERIALIZED (
	SELECT id, 'file' AS storage_type, '' AS root, file_path, bytes AS size
	FROM matching_downloads WHERE file_path <> '' AND substr(file_path, 1, 6) <> 'asset:'
	UNION ALL
	SELECT ref.id, st.storage_type, st.root, a.object_key, a.size
	FROM asset_refs ref JOIN assets a ON a.id=ref.asset_id
	JOIN storage_targets st
	  ON st.policy_version=a.policy_version AND st.target_id=a.target_id AND st.target_version=a.target_version
),
locations AS MATERIALIZED (
	SELECT DISTINCT storage_type, root, file_path, size FROM download_locations
),
available_locations AS MATERIALIZED (
	SELECT * FROM locations
	WHERE storage_type IS NOT NULL AND archive_file_available(storage_type, root, file_path, size)
),
available_downloads AS MATERIALIZED (
	SELECT d.media_key, d.tweet_id, MIN(d.id) AS download_id
	FROM download_locations loc JOIN available_locations USING (storage_type, root, file_path, size)
	JOIN matching_downloads d ON d.id=loc.id
	GROUP BY d.media_key, d.tweet_id
),
available_media AS (
	SELECT media_key, MIN(download_id) AS download_id FROM available_downloads GROUP BY media_key
),
media_status AS MATERIALIZED (
	SELECT m.*, COALESCE(own.download_id, shared.download_id, 0) AS download_id
	FROM matched_media m
	LEFT JOIN available_downloads own ON own.media_key=m.media_key AND own.tweet_id=m.tweet_id
	LEFT JOIN available_media shared ON shared.media_key=m.media_key
)`

func archivedMediaScope(tweetID string, jobID int64, author, search string) (string, []any) {
	where := []string{"1=1"}
	args := []any{}
	if tweetID = strings.TrimSpace(tweetID); tweetID != "" {
		where = append(where, "tm.tweet_id=?")
		args = append(args, tweetID)
	}
	if jobID > 0 {
		where = append(where, "EXISTS (SELECT 1 FROM tweet_jobs tj WHERE tj.tweet_id=tm.tweet_id AND tj.job_id=?)")
		args = append(args, jobID)
	}
	if author = strings.TrimPrefix(strings.TrimSpace(author), "@"); author != "" {
		where = append(where, "lower(t.screen_name)=lower(?)")
		args = append(args, author)
	}
	if search = strings.TrimSpace(search); search != "" {
		var bodyClause string
		if utf8.RuneCountInString(search) >= 3 {
			escaped := strings.ReplaceAll(search, `"`, `""`)
			bodyClause = "t.rowid IN (SELECT rowid FROM tweets_fts WHERE tweets_fts MATCH ?)"
			args = append(args, `body:"`+escaped+`"`)
		} else {
			bodyClause = "instr(lower(t.body),lower(?))>0"
			args = append(args, search)
		}
		where = append(where, "("+bodyClause+" OR instr(lower(tm.tweet_id),lower(?))>0 OR instr(lower(m.source_url),lower(?))>0)")
		args = append(args, search, search)
	}
	return strings.Join(where, " AND "), args
}

// ListArchivedMedia paginates and counts against the same availability result.
func (s *Store) ListArchivedMedia(ctx context.Context, tweetID string, jobID int64, author, search, status string, page, pageSize int) (ArchivedMediaPage, error) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 200 {
		pageSize = 60
	}
	scope, args := archivedMediaScope(tweetID, jobID, author, search)
	filter := "1=1"
	switch status {
	case "missing":
		filter = "download_id=0"
	case "downloaded":
		filter = "download_id<>0"
	}
	args = append(args, JobSourceMediaLibrary, JobKindMediaURL, pageSize, (page-1)*pageSize)
	var rows []struct {
		ArchivedMediaEntry
		ArchivedMediaCounts
		HasActiveDownloads bool `db:"has_active_downloads"`
	}
	query := `WITH matched_media AS MATERIALIZED (
	SELECT tm.tweet_id, tm.media_id, tm.position, t.screen_name, t.published_at,
	       m.media_type, trim(m.source_url) AS source_url, archive_media_key(m.source_url) AS media_key
	FROM tweet_media tm JOIN archive_media m ON m.id=tm.media_id JOIN tweets t ON t.id=tm.tweet_id
	WHERE ` + scope + `
)` + archivedMediaAvailabilitySQL + `,
counts AS (
	SELECT COUNT(*) AS total, COUNT(NULLIF(download_id, 0)) AS downloaded,
	       COUNT(*) - COUNT(NULLIF(download_id, 0)) AS missing,
	       EXISTS (SELECT 1 FROM jobs WHERE source=? AND kind=? AND status IN (` + activeJobStatusesSQL + `)) AS has_active_downloads
	FROM media_status
),
page AS (
	SELECT * FROM media_status WHERE ` + filter + `
	ORDER BY published_at DESC, tweet_id DESC, position, media_id LIMIT ? OFFSET ?
)
SELECT counts.*, COALESCE(p.tweet_id, '') AS tweet_id, COALESCE(p.media_id, '') AS media_id,
       COALESCE(p.screen_name, '') AS screen_name, COALESCE(p.position, 0) AS position,
       COALESCE(p.media_type, '') AS media_type, COALESCE(p.source_url, '') AS source_url,
       COALESCE(CASE WHEN json_valid(m.payload) THEN json_extract(m.payload, '$.previewUrl') END, '') AS preview_url,
       COALESCE(p.download_id, 0) AS download_id,
       CASE WHEN p.download_id <> 0 THEN 'downloaded' ELSE 'missing' END AS status
FROM counts LEFT JOIN page p ON 1=1 LEFT JOIN archive_media m ON m.id=p.media_id
ORDER BY p.published_at DESC, p.tweet_id DESC, p.position, p.media_id`
	if err := s.reader().SelectContext(ctx, &rows, query, args...); err != nil {
		return ArchivedMediaPage{}, err
	}
	result := ArchivedMediaPage{
		Items: make([]ArchivedMediaEntry, 0, len(rows)), Counts: rows[0].ArchivedMediaCounts,
		HasActiveDownloads: rows[0].HasActiveDownloads,
	}
	total := result.Counts.Total
	switch status {
	case "missing":
		total = result.Counts.Missing
	case "downloaded":
		total = result.Counts.Downloaded
	}
	result.Pagination = Pagination{Page: page, PageSize: pageSize, Total: total, TotalPages: max(1, (total+pageSize-1)/pageSize)}
	for _, row := range rows {
		if row.MediaID != "" {
			result.Items = append(result.Items, row.ArchivedMediaEntry)
		}
	}
	return result, nil
}

type ArchivedMediaSelection struct {
	TweetID string `json:"tweetId"`
	MediaID string `json:"mediaId"`
}

// EnqueueArchivedMediaDownloads resolves every selection and checks availability
// on the reader connection before opening a short write transaction to dedupe
// active jobs and insert the hidden jobs.
func (s *Store) EnqueueArchivedMediaDownloads(ctx context.Context, items []ArchivedMediaSelection) ([]Job, error) {
	if len(items) == 0 || len(items) > 100 {
		return nil, ErrValidation("请选择 1 到 100 个媒体")
	}
	args := make([]any, 0, len(items)*3)
	values := make([]string, 0, len(items))
	seen := make(map[ArchivedMediaSelection]struct{}, len(items))
	for _, item := range items {
		item.TweetID, item.MediaID = strings.TrimSpace(item.TweetID), strings.TrimSpace(item.MediaID)
		if item.TweetID == "" || item.MediaID == "" {
			return nil, ErrValidation("媒体标识不能为空")
		}
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		args = append(args, len(values), item.TweetID, item.MediaID)
		values = append(values, "(?, ?, ?)")
	}

	var rows []struct {
		TweetID    string `db:"tweet_id"`
		MediaID    string `db:"media_id"`
		SourceURL  string `db:"source_url"`
		DownloadID int64  `db:"download_id"`
	}
	query := `WITH requested(seq, tweet_id, media_id) AS (VALUES ` + strings.Join(values, ",") + `),
matched_media AS MATERIALIZED (
	SELECT r.seq, tm.tweet_id, tm.media_id, trim(m.source_url) AS source_url, archive_media_key(m.source_url) AS media_key
	FROM requested r JOIN tweet_media tm ON tm.tweet_id=r.tweet_id AND tm.media_id=r.media_id
	JOIN archive_media m ON m.id=tm.media_id
)` + archivedMediaAvailabilitySQL + `
SELECT r.tweet_id, COALESCE(m.media_id, '') AS media_id, COALESCE(m.source_url, '') AS source_url,
       COALESCE(m.download_id, 0) AS download_id
FROM requested r LEFT JOIN media_status m ON m.seq=r.seq ORDER BY r.seq`
	if err := s.reader().SelectContext(ctx, &rows, query, args...); err != nil {
		return nil, err
	}
	candidates := make([]JobDraft, 0, len(rows))
	selectedKeys := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		if row.MediaID == "" {
			return nil, ErrNotFound("媒体不存在", nil)
		}
		mediaURL := strings.TrimSpace(row.SourceURL)
		if mediaURL == "" {
			return nil, &UserFacingError{Status: http.StatusUnprocessableEntity, Message: "媒体没有可下载地址"}
		}
		if row.DownloadID != 0 {
			continue
		}
		input := downloader.NormalizeMediaURL(mediaURL)
		key := downloader.MediaIdentity(input)
		if key == "" {
			key = input
		}
		if _, dup := selectedKeys[key]; dup {
			continue
		}
		selectedKeys[key] = struct{}{}
		candidates = append(candidates, JobDraft{
			Kind: JobKindMediaURL, Input: input, Title: "媒体库补下载",
			Source: JobSourceMediaLibrary, TargetStatus: row.TweetID, HistoryCleared: true,
		})
	}
	if len(candidates) == 0 {
		return []Job{}, nil
	}

	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var activeInputs []string
	if err := tx.SelectContext(ctx, &activeInputs, `SELECT input FROM jobs WHERE kind=? AND status IN (`+activeJobStatusesSQL+`)`, JobKindMediaURL); err != nil {
		return nil, err
	}
	active := make(map[string]struct{}, len(activeInputs))
	for _, input := range activeInputs {
		key := downloader.MediaIdentity(input)
		if key == "" {
			key = input
		}
		active[key] = struct{}{}
	}
	drafts := make([]JobDraft, 0, len(candidates))
	for _, draft := range candidates {
		key := downloader.MediaIdentity(draft.Input)
		if key == "" {
			key = draft.Input
		}
		if _, exists := active[key]; exists {
			continue
		}
		drafts = append(drafts, draft)
	}
	if len(drafts) == 0 {
		return []Job{}, nil
	}
	jobs, err := s.insertJobs(ctx, tx, drafts, "排队中", time.Now().UTC(), false)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return jobs, nil
}

// EnqueueArchivedMediaDownloadsByFilter queues every missing downloadable
// media item matching the current library scope. Items sharing the same media
// identity are queued once, and at most the remaining task-queue capacity is
// filled; Remaining reports missing entries that still need another batch.
func (s *Store) EnqueueArchivedMediaDownloadsByFilter(ctx context.Context, filter ArchivedMediaFilter) (ArchivedMediaBatchResult, error) {
	scope, args := archivedMediaScope(filter.TweetID, filter.JobID, filter.Author, filter.Search)
	var groups []struct {
		TweetID      string `db:"tweet_id"`
		SourceURL    string `db:"source_url"`
		MissingCount int    `db:"missing_count"`
	}
	query := `WITH matched_media AS MATERIALIZED (
	SELECT tm.tweet_id, tm.media_id, tm.position, t.screen_name, t.published_at,
	       m.media_type, trim(m.source_url) AS source_url, archive_media_key(m.source_url) AS media_key
	FROM tweet_media tm JOIN archive_media m ON m.id=tm.media_id JOIN tweets t ON t.id=tm.tweet_id
	WHERE ` + scope + `
)` + archivedMediaAvailabilitySQL + `,
missing_ranked AS (
	SELECT tweet_id, source_url, published_at,
	       ROW_NUMBER() OVER (PARTITION BY media_key ORDER BY published_at DESC, tweet_id DESC, position, media_id) AS rn,
	       COUNT(*) OVER (PARTITION BY media_key) AS missing_count
	FROM media_status
	WHERE download_id=0 AND media_key<>'' AND trim(source_url)<>''
)
SELECT tweet_id, source_url, missing_count
FROM missing_ranked WHERE rn=1
ORDER BY published_at DESC, tweet_id DESC`
	if err := s.reader().SelectContext(ctx, &groups, query, args...); err != nil {
		return ArchivedMediaBatchResult{}, err
	}
	if len(groups) == 0 {
		return ArchivedMediaBatchResult{Jobs: []Job{}}, nil
	}

	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return ArchivedMediaBatchResult{}, err
	}
	defer tx.Rollback()

	var activeRows []struct {
		Kind  JobKind `db:"kind"`
		Input string  `db:"input"`
	}
	if err := tx.SelectContext(ctx, &activeRows, `SELECT kind, input FROM jobs WHERE status IN (`+activeJobStatusesSQL+`)`); err != nil {
		return ArchivedMediaBatchResult{}, err
	}
	activeCount := len(activeRows)
	active := make(map[string]struct{}, activeCount)
	for _, row := range activeRows {
		if row.Kind != JobKindMediaURL {
			continue
		}
		key := downloader.MediaIdentity(row.Input)
		if key == "" {
			key = row.Input
		}
		active[key] = struct{}{}
	}

	slots := max(0, MaxQueuedJobs-activeCount)
	scheduled := make(map[string]struct{}, len(groups))
	drafts := make([]JobDraft, 0, min(len(groups), slots))
	total, covered := 0, 0
	for _, group := range groups {
		sourceURL := strings.TrimSpace(group.SourceURL)
		if sourceURL == "" || group.MissingCount <= 0 {
			continue
		}
		total += group.MissingCount
		input := downloader.NormalizeMediaURL(sourceURL)
		key := downloader.MediaIdentity(input)
		if key == "" {
			key = input
		}
		if _, ok := active[key]; ok {
			covered += group.MissingCount
			continue
		}
		if _, ok := scheduled[key]; ok {
			covered += group.MissingCount
			continue
		}
		if len(drafts) >= slots {
			continue
		}
		scheduled[key] = struct{}{}
		covered += group.MissingCount
		drafts = append(drafts, JobDraft{
			Kind: JobKindMediaURL, Input: input, Title: "媒体库补下载",
			Source: JobSourceMediaLibrary, TargetStatus: group.TweetID, HistoryCleared: true,
		})
	}

	jobs := []Job{}
	if len(drafts) > 0 {
		jobs, err = s.insertJobs(ctx, tx, drafts, "排队中", time.Now().UTC(), false)
		if err != nil {
			return ArchivedMediaBatchResult{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return ArchivedMediaBatchResult{}, err
	}
	return ArchivedMediaBatchResult{Jobs: jobs, Total: total, Remaining: total - covered}, nil
}
