package storage

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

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
		filePath, okPath := args[2].(string)
		size, okSize := args[3].(int64)
		if !okKind || !okRoot || !okPath || !okSize {
			return false, nil
		}
		switch kind {
		case "file":
			_, available, _ := filestore.RegularFileSize(filePath, size)
			return available, nil
		case "local", "nas":
			actualSize, err := filestore.LocalAssetSize(root, filePath)
			return err == nil && actualSize == size, nil
		case "s3":
			// 列表以已登记的对象为准，避免每次刷新逐个访问远端。
			return true, nil
		default:
			return false, nil
		}
	})
}

type archiveStatKey struct {
	storageType string
	root        string
	key         string
}

type archiveStatResult struct {
	ok   bool
	size int64
}

type archiveAvailabilityChecker struct {
	roots map[string]*os.Root
	stats map[archiveStatKey]archiveStatResult
}

func newArchiveAvailabilityChecker() *archiveAvailabilityChecker {
	return &archiveAvailabilityChecker{
		roots: make(map[string]*os.Root),
		stats: make(map[archiveStatKey]archiveStatResult),
	}
}

func (c *archiveAvailabilityChecker) Close() {
	for _, root := range c.roots {
		if root != nil {
			_ = root.Close()
		}
	}
}

func validArchiveAssetKey(key string) bool {
	return key != "" &&
		key != "." &&
		key != ".." &&
		!strings.ContainsRune(key, '\x00') &&
		!strings.HasPrefix(key, "/") &&
		!strings.Contains(key, "\\") &&
		path.Clean(key) == key &&
		!strings.HasPrefix(key, "../")
}

func (c *archiveAvailabilityChecker) openRoot(rootPath string) *os.Root {
	clean := filepath.Clean(rootPath)
	if root, seen := c.roots[clean]; seen {
		return root
	}
	if !filepath.IsAbs(clean) || validateTrustedDownloadRoot(clean) != nil {
		c.roots[clean] = nil
		return nil
	}
	root, err := os.OpenRoot(clean)
	if err != nil {
		c.roots[clean] = nil
		return nil
	}
	c.roots[clean] = root
	return root
}

func (c *archiveAvailabilityChecker) available(ctx context.Context, storageType, rootPath, filePath string, expectedSize int64) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	switch storageType {
	case "s3":
		return true, nil
	case "file":
		statKey := archiveStatKey{storageType: "file", key: filePath}
		res, cached := c.stats[statKey]
		if !cached {
			info, err := os.Stat(filePath)
			if err == nil && info.Mode().IsRegular() {
				res = archiveStatResult{ok: true, size: info.Size()}
			}
			c.stats[statKey] = res
		}
		return res.ok && (expectedSize <= 0 || res.size == expectedSize), nil
	case "local", "nas":
		if !validArchiveAssetKey(filePath) {
			return false, nil
		}
		cleanRoot := filepath.Clean(rootPath)
		statKey := archiveStatKey{storageType: storageType, root: cleanRoot, key: filePath}
		res, cached := c.stats[statKey]
		if !cached {
			root := c.openRoot(cleanRoot)
			if root != nil {
				if info, err := root.Stat(filepath.FromSlash(filePath)); err == nil && info.Mode().IsRegular() {
					res = archiveStatResult{ok: true, size: info.Size()}
				}
			}
			c.stats[statKey] = res
		}
		return res.ok && res.size == expectedSize, nil
	default:
		return false, nil
	}
}

type archiveDownloadLocationRow struct {
	DownloadID  int64  `db:"download_id"`
	TweetID     string `db:"tweet_id"`
	MediaKey    string `db:"media_key"`
	StorageType string `db:"storage_type"`
	Root        string `db:"root"`
	FilePath    string `db:"file_path"`
	Size        int64  `db:"size"`
}

type archiveOwnMediaKey struct {
	mediaKey string
	tweetID  string
}

// archivedMediaLocationsSQL resolves candidate download locations in SQLite without
// invoking filesystem I/O inside a SQLite UDF; Go then checks availability with
// request-scoped *os.Root reuse, deduplicated stat caching, and ctx cancellation.
const archivedMediaLocationsSQL = `,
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
)
SELECT id AS download_id, tweet_id, media_key, 'file' AS storage_type, '' AS root, file_path, bytes AS size
FROM matching_downloads WHERE file_path <> '' AND substr(file_path, 1, 6) <> 'asset:'
UNION ALL
SELECT ref.id AS download_id, d.tweet_id, d.media_key, COALESCE(st.storage_type, '') AS storage_type, st.root, a.object_key AS file_path, a.size
FROM asset_refs ref
JOIN matching_downloads d ON d.id=ref.id
JOIN assets a ON a.id=ref.asset_id
JOIN storage_targets st
  ON st.policy_version=a.policy_version AND st.target_id=a.target_id AND st.target_version=a.target_version`

func evaluateArchiveLocations(ctx context.Context, q sqlxContextSelector, query string, args ...any) (map[archiveOwnMediaKey]int64, map[string]int64, error) {
	var rows []archiveDownloadLocationRow
	if err := q.SelectContext(ctx, &rows, query, args...); err != nil {
		return nil, nil, err
	}
	checker := newArchiveAvailabilityChecker()
	defer checker.Close()
	own := make(map[archiveOwnMediaKey]int64)
	shared := make(map[string]int64)
	for _, row := range rows {
		if row.StorageType == "" {
			continue
		}
		ok, err := checker.available(ctx, row.StorageType, row.Root, row.FilePath, row.Size)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			continue
		}
		ownKey := archiveOwnMediaKey{mediaKey: row.MediaKey, tweetID: row.TweetID}
		if prev, exists := own[ownKey]; !exists || row.DownloadID < prev {
			own[ownKey] = row.DownloadID
		}
		if prev, exists := shared[row.MediaKey]; !exists || row.DownloadID < prev {
			shared[row.MediaKey] = row.DownloadID
		}
	}
	return own, shared, nil
}

func resolveArchiveDownloadID(own map[archiveOwnMediaKey]int64, shared map[string]int64, mediaKey, tweetID string) int64 {
	if mediaKey == "" {
		return 0
	}
	if id, ok := own[archiveOwnMediaKey{mediaKey: mediaKey, tweetID: tweetID}]; ok {
		return id
	}
	return shared[mediaKey]
}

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
	if author = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(author), "@")); author != "" {
		where = append(where, "lower(t.screen_name)=lower(?)")
		args = append(args, author)
	}
	if search = strings.TrimSpace(search); search != "" {
		ftsQuery, shortTokens := splitTweetSearchTokens(search)
		textConds := make([]string, 0, 1+len(shortTokens))
		if ftsQuery != "" {
			textConds = append(textConds, "t.rowid IN (SELECT rowid FROM tweets_fts WHERE tweets_fts MATCH ?)")
			args = append(args, ftsQuery)
		}
		for _, tok := range shortTokens {
			textConds = append(textConds, "(instr(lower(t.body),lower(?))>0 OR instr(lower(t.alt_texts),lower(?))>0 OR instr(lower(t.screen_name),lower(?))>0 OR instr(lower(t.author_name),lower(?))>0)")
			args = append(args, tok, tok, tok, tok)
		}
		bodyClause := "1=0"
		if len(textConds) > 0 {
			bodyClause = "(" + strings.Join(textConds, " AND ") + ")"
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
	scope, scopeArgs := archivedMediaScope(tweetID, jobID, author, search)
	tx, err := s.reader().BeginTxx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return ArchivedMediaPage{}, err
	}
	defer tx.Rollback()

	type matchedMediaRow struct {
		TweetID    string           `db:"tweet_id"`
		MediaID    string           `db:"media_id"`
		Position   int              `db:"position"`
		ScreenName string           `db:"screen_name"`
		Type       parser.MediaType `db:"media_type"`
		SourceURL  string           `db:"source_url"`
		MediaKey   string           `db:"media_key"`
	}
	var matched []matchedMediaRow
	matchedQuery := `
SELECT tm.tweet_id, tm.media_id, tm.position, t.screen_name,
       m.media_type, trim(m.source_url) AS source_url, archive_media_key(m.source_url) AS media_key
FROM tweet_media tm JOIN archive_media m ON m.id=tm.media_id JOIN tweets t ON t.id=tm.tweet_id
WHERE ` + scope + `
ORDER BY t.published_at DESC, tm.tweet_id DESC, tm.position, tm.media_id`
	if err := tx.SelectContext(ctx, &matched, matchedQuery, scopeArgs...); err != nil {
		return ArchivedMediaPage{}, err
	}

	var own map[archiveOwnMediaKey]int64
	var shared map[string]int64
	if len(matched) > 0 {
		locQuery := `WITH matched_media AS MATERIALIZED (
	SELECT tm.tweet_id, archive_media_key(m.source_url) AS media_key
	FROM tweet_media tm JOIN archive_media m ON m.id=tm.media_id JOIN tweets t ON t.id=tm.tweet_id
	WHERE ` + scope + `
)` + archivedMediaLocationsSQL
		own, shared, err = evaluateArchiveLocations(ctx, tx, locQuery, scopeArgs...)
		if err != nil {
			return ArchivedMediaPage{}, err
		}
	}

	var hasActiveDownloads bool
	if err := tx.GetContext(ctx, &hasActiveDownloads, `SELECT EXISTS (SELECT 1 FROM jobs WHERE source=? AND kind=? AND status IN (`+activeJobStatusesSQL+`))`, JobSourceMediaLibrary, JobKindMediaURL); err != nil {
		return ArchivedMediaPage{}, err
	}

	counts := ArchivedMediaCounts{Total: len(matched)}
	type resolvedItem struct {
		row        matchedMediaRow
		downloadID int64
	}
	filtered := make([]resolvedItem, 0, len(matched))
	for _, row := range matched {
		dlID := resolveArchiveDownloadID(own, shared, row.MediaKey, row.TweetID)
		if dlID != 0 {
			counts.Downloaded++
		} else {
			counts.Missing++
		}
		switch status {
		case "missing":
			if dlID != 0 {
				continue
			}
		case "downloaded":
			if dlID == 0 {
				continue
			}
		}
		filtered = append(filtered, resolvedItem{row: row, downloadID: dlID})
	}

	total := len(filtered)
	offset := total
	if page-1 <= total/pageSize {
		offset = (page - 1) * pageSize
	}
	end := min(offset+pageSize, total)
	pageSlice := filtered[offset:end]

	previewByMediaID := make(map[string]string, len(pageSlice))
	if len(pageSlice) > 0 {
		seenIDs := make(map[string]struct{}, len(pageSlice))
		idArgs := make([]any, 0, len(pageSlice))
		for _, item := range pageSlice {
			if _, ok := seenIDs[item.row.MediaID]; ok {
				continue
			}
			seenIDs[item.row.MediaID] = struct{}{}
			idArgs = append(idArgs, item.row.MediaID)
		}
		type previewRow struct {
			ID         string `db:"id"`
			PreviewURL string `db:"preview_url"`
		}
		var previews []previewRow
		if err := tx.SelectContext(ctx, &previews, `SELECT id, COALESCE(CASE WHEN json_valid(payload) THEN json_extract(payload, '$.previewUrl') END, '') AS preview_url FROM archive_media WHERE id IN (`+sqlPlaceholders(len(idArgs))+`)`, idArgs...); err != nil {
			return ArchivedMediaPage{}, err
		}
		for _, p := range previews {
			previewByMediaID[p.ID] = p.PreviewURL
		}
	}

	items := make([]ArchivedMediaEntry, 0, len(pageSlice))
	for _, item := range pageSlice {
		entryStatus := "missing"
		if item.downloadID != 0 {
			entryStatus = "downloaded"
		}
		items = append(items, ArchivedMediaEntry{
			TweetID:    item.row.TweetID,
			ScreenName: item.row.ScreenName,
			MediaID:    item.row.MediaID,
			Position:   item.row.Position,
			Type:       item.row.Type,
			SourceURL:  item.row.SourceURL,
			PreviewURL: previewByMediaID[item.row.MediaID],
			Status:     entryStatus,
			DownloadID: item.downloadID,
		})
	}
	return ArchivedMediaPage{
		Items:              items,
		Counts:             counts,
		Pagination:         Pagination{Page: page, PageSize: pageSize, Total: total, TotalPages: max(1, (total+pageSize-1)/pageSize)},
		HasActiveDownloads: hasActiveDownloads,
	}, nil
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

	readTx, err := s.reader().BeginTxx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer readTx.Rollback()

	var rows []struct {
		TweetID   string `db:"tweet_id"`
		MediaID   string `db:"media_id"`
		SourceURL string `db:"source_url"`
		MediaKey  string `db:"media_key"`
	}
	valuesSQL := strings.Join(values, ",")
	query := `WITH requested(seq, tweet_id, media_id) AS (VALUES ` + valuesSQL + `)
SELECT r.tweet_id, COALESCE(tm.media_id, '') AS media_id,
       COALESCE(trim(m.source_url), '') AS source_url,
       COALESCE(archive_media_key(m.source_url), '') AS media_key
FROM requested r
LEFT JOIN tweet_media tm ON tm.tweet_id=r.tweet_id AND tm.media_id=r.media_id
LEFT JOIN archive_media m ON m.id=tm.media_id
ORDER BY r.seq`
	if err := readTx.SelectContext(ctx, &rows, query, args...); err != nil {
		return nil, err
	}
	locQuery := `WITH requested(seq, tweet_id, media_id) AS (VALUES ` + valuesSQL + `),
matched_media AS MATERIALIZED (
	SELECT tm.tweet_id, archive_media_key(m.source_url) AS media_key
	FROM requested r JOIN tweet_media tm ON tm.tweet_id=r.tweet_id AND tm.media_id=r.media_id
	JOIN archive_media m ON m.id=tm.media_id
)` + archivedMediaLocationsSQL
	own, shared, err := evaluateArchiveLocations(ctx, readTx, locQuery, args...)
	if err != nil {
		return nil, err
	}
	_ = readTx.Rollback()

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
		if resolveArchiveDownloadID(own, shared, row.MediaKey, row.TweetID) != 0 {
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
	scope, scopeArgs := archivedMediaScope(filter.TweetID, filter.JobID, filter.Author, filter.Search)
	readTx, err := s.reader().BeginTxx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return ArchivedMediaBatchResult{}, err
	}
	defer readTx.Rollback()

	type matchedRow struct {
		TweetID   string `db:"tweet_id"`
		SourceURL string `db:"source_url"`
		MediaKey  string `db:"media_key"`
	}
	var matched []matchedRow
	matchedQuery := `
SELECT tm.tweet_id, trim(m.source_url) AS source_url, archive_media_key(m.source_url) AS media_key
FROM tweet_media tm JOIN archive_media m ON m.id=tm.media_id JOIN tweets t ON t.id=tm.tweet_id
WHERE ` + scope + `
ORDER BY t.published_at DESC, tm.tweet_id DESC, tm.position, tm.media_id`
	if err := readTx.SelectContext(ctx, &matched, matchedQuery, scopeArgs...); err != nil {
		return ArchivedMediaBatchResult{}, err
	}
	if len(matched) == 0 {
		return ArchivedMediaBatchResult{Jobs: []Job{}}, nil
	}
	locQuery := `WITH matched_media AS MATERIALIZED (
	SELECT tm.tweet_id, archive_media_key(m.source_url) AS media_key
	FROM tweet_media tm JOIN archive_media m ON m.id=tm.media_id JOIN tweets t ON t.id=tm.tweet_id
	WHERE ` + scope + `
)` + archivedMediaLocationsSQL
	own, shared, err := evaluateArchiveLocations(ctx, readTx, locQuery, scopeArgs...)
	if err != nil {
		return ArchivedMediaBatchResult{}, err
	}
	_ = readTx.Rollback()

	type missingGroup struct {
		TweetID      string
		SourceURL    string
		MissingCount int
	}
	groups := make([]missingGroup, 0)
	groupIdxByKey := make(map[string]int)
	for _, row := range matched {
		if row.MediaKey == "" || strings.TrimSpace(row.SourceURL) == "" {
			continue
		}
		if resolveArchiveDownloadID(own, shared, row.MediaKey, row.TweetID) != 0 {
			continue
		}
		if idx, exists := groupIdxByKey[row.MediaKey]; exists {
			groups[idx].MissingCount++
			continue
		}
		groupIdxByKey[row.MediaKey] = len(groups)
		groups = append(groups, missingGroup{
			TweetID:      row.TweetID,
			SourceURL:    row.SourceURL,
			MissingCount: 1,
		})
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
