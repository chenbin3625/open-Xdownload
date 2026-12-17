package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/config"
	"github.com/chenbin3625/open-Xdownload/internal/filestore"
	"github.com/chenbin3625/open-Xdownload/internal/parser"
	"github.com/jmoiron/sqlx"
)

// UserCleanupOptions 是按用户清理的执行参数。
type UserCleanupOptions struct {
	User        string // screen_name（可带 @）或 user_id
	UserID      string // 可选：前端已知精确 user_id 时传入，防止改名/同名碰撞
	DeleteFiles bool   // 是否删除本地/NAS/S3 物理文件及孤儿文件
	ResetSync   bool   // 是否重置同步游标、失败队列与 user_entities
}

type UserCleanupJobRef struct {
	ID     int64     `json:"id"`
	Kind   JobKind   `json:"kind"`
	Status JobStatus `json:"status"`
	Title  string    `json:"title"`
}

type UserCleanupScheduleRef struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
}

type UserCleanupPreview struct {
	UserID           string                   `json:"userId"`
	ScreenName       string                   `json:"screenName"`
	DisplayName      string                   `json:"displayName"`
	AvatarURL        string                   `json:"avatarUrl,omitempty"`
	TweetCount       int                      `json:"tweetCount"`
	DownloadCount    int                      `json:"downloadCount"`
	DownloadRecords  int                      `json:"downloadRecords"`
	OrphanFileCount  int                      `json:"orphanFileCount"`
	LocalFileCount   int                      `json:"localFileCount"`
	SharedFileCount  int                      `json:"sharedFileCount"`
	RemoteAssetCount int                      `json:"remoteAssetCount"`
	EstimatedBytes   int64                    `json:"estimatedBytes"`
	FailedTweetCount int                      `json:"failedTweetCount"`
	HasSyncState     bool                     `json:"hasSyncState"`
	ActiveJobs       []UserCleanupJobRef      `json:"activeJobs"`
	MatchedSchedules []UserCleanupScheduleRef `json:"matchedSchedules"`
}

type UserCleanupResult struct {
	UserID              string `json:"userId"`
	ScreenName          string `json:"screenName"`
	DeletedTweets       int    `json:"deletedTweets"`
	DeletedDownloads    int    `json:"deletedDownloads"`
	DeletedLocalFiles   int    `json:"deletedLocalFiles"`
	DeletedOrphanFiles  int    `json:"deletedOrphanFiles"`
	DeletedRemoteAssets int    `json:"deletedRemoteAssets"`
	SkippedFiles        int    `json:"skippedFiles"`
	FailedRemoteAssets  int    `json:"failedRemoteAssets"`
	ReclaimedBytes      int64  `json:"reclaimedBytes"`
	DeletedFailedTweets int    `json:"deletedFailedTweets"`
	RemovedEmptyDirs    int    `json:"removedEmptyDirs"`
	ResetSync           bool   `json:"resetSync"`
}

// ArchivedUserSummary 合并推文归档作者与媒体归档库用户，用于“按用户清理”统一检索。
type ArchivedUserSummary struct {
	UserID      string    `json:"userId,omitempty"`
	ScreenName  string    `json:"screenName"`
	DisplayName string    `json:"displayName"`
	AvatarURL   string    `json:"avatarUrl,omitempty"`
	TweetCount  int       `json:"tweetCount"`
	MediaCount  int       `json:"mediaCount"`
	TotalBytes  int64     `json:"totalBytes"`
	LatestAt    time.Time `json:"latestAt"`
}

// UserCleanupConflictError 表示目标用户仍存在活跃任务冲突（HTTP 409）。
type UserCleanupConflictError struct {
	*UserFacingError
	ActiveJobs []UserCleanupJobRef `json:"activeJobs"`
}

func (e *UserCleanupConflictError) Error() string {
	if e == nil || e.UserFacingError == nil {
		return "用户清理任务冲突"
	}
	return e.UserFacingError.Message
}

// UserCleanupConflictError 返回冲突错误与活跃任务列表。
func NewUserCleanupConflictError(message string, jobs []UserCleanupJobRef) *UserCleanupConflictError {
	if message == "" {
		message = "该用户存在进行中的任务，请等待任务完成或取消后再清理"
	}
	if jobs == nil {
		jobs = []UserCleanupJobRef{}
	}
	return &UserCleanupConflictError{
		UserFacingError: &UserFacingError{Status: http.StatusConflict, Message: message},
		ActiveJobs:      jobs,
	}
}

type userCleanupQuery interface {
	SelectContext(ctx context.Context, dest any, query string, args ...any) error
	GetContext(ctx context.Context, dest any, query string, args ...any) error
}

type userCleanupEntity struct {
	ID        int64
	UserID    string
	Name      string
	ParentDir string
	Prefix    string // 小写、正斜杠、以 "/" 结尾
	AbsDir    string // 本地/NAS 绝对目录；远端或不可解析时为空
}

type userCleanupTarget struct {
	Input            string
	UserID           string
	ScreenName       string
	DisplayName      string
	AvatarURL        string
	ScreenNames      []string
	screenNamesLower map[string]bool
	Entities         []userCleanupEntity
	AbsDirs          []string
}

func newUserCleanupTarget() userCleanupTarget {
	return userCleanupTarget{screenNamesLower: map[string]bool{}}
}

func (t *userCleanupTarget) addScreenName(name string) {
	name = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(name), "@"))
	if name == "" {
		return
	}
	lower := strings.ToLower(name)
	if t.screenNamesLower[lower] {
		return
	}
	t.screenNamesLower[lower] = true
	t.ScreenNames = append(t.ScreenNames, name)
}

func (t userCleanupTarget) matchesScreen(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(name), "@")))
	if lower == "" {
		return false
	}
	return t.screenNamesLower[lower]
}

var (
	cleanupUserIDURLPattern  = regexp.MustCompile(`(?i)^(?:https?://)?(?:(?:www|mobile)\.)?(?:x|twitter)\.com/i/user/(\d{1,20})(?:[/?#]|$)`)
	cleanupProfileURLPattern = regexp.MustCompile(`(?i)^(?:https?://)?(?:(?:www|mobile)\.)?(?:x|twitter)\.com/@?([A-Za-z0-9_]{1,15})(?:[/?#]|$)`)
	cleanupPlainHandle       = regexp.MustCompile(`^@?([A-Za-z0-9_]{1,15})$`)
	cleanupReservedPaths     = map[string]bool{
		"i": true, "home": true, "explore": true, "search": true, "notifications": true,
		"messages": true, "settings": true, "lists": true, "hashtag": true, "compose": true,
		"login": true, "logout": true, "signup": true, "tos": true, "privacy": true,
	}
)

// parseCleanupUserInput 把用户任务输入（@handle、主页链接、/i/user/<id> 或数字 ID）
// 规范化为 userID 或 screenName。
func parseCleanupUserInput(raw string) (userID string, screenName string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", ""
	}
	if m := cleanupUserIDURLPattern.FindStringSubmatch(trimmed); len(m) == 2 {
		return m[1], ""
	}
	if m := cleanupProfileURLPattern.FindStringSubmatch(trimmed); len(m) == 2 {
		if cleanupReservedPaths[strings.ToLower(m[1])] {
			return "", ""
		}
		return "", m[1]
	}
	plain := strings.TrimPrefix(trimmed, "@")
	if plain == "" {
		return "", ""
	}
	if _, err := strconv.ParseUint(plain, 10, 64); err == nil && len(plain) <= 20 {
		return plain, ""
	}
	if m := cleanupPlainHandle.FindStringSubmatch(trimmed); len(m) == 2 {
		return "", m[1]
	}
	if !strings.ContainsAny(plain, "/?# \t\r\n") {
		return "", plain
	}
	return "", ""
}

func cleanupInputIsReserved(raw string) bool {
	value := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "@"))
	return value == "" || strings.EqualFold(value, "all") || strings.EqualFold(value, "unknown")
}

func resolveUserCleanupTarget(ctx context.Context, q userCleanupQuery, userInput, explicitUserID string) (userCleanupTarget, error) {
	raw := strings.TrimSpace(userInput)
	if raw == "" {
		return userCleanupTarget{}, ErrValidation("缺少用户标识")
	}
	if cleanupInputIsReserved(raw) {
		return userCleanupTarget{}, ErrValidation("无效的用户标识")
	}
	target := newUserCleanupTarget()
	target.Input = raw
	parsedID, parsedScreen := parseCleanupUserInput(raw)
	if parsedScreen != "" && cleanupInputIsReserved(parsedScreen) {
		return userCleanupTarget{}, ErrValidation("无效的用户标识")
	}
	lowerRaw := strings.ToLower(raw)
	if parsedID == "" && parsedScreen == "" && (strings.Contains(lowerRaw, "x.com/") || strings.Contains(lowerRaw, "twitter.com/")) {
		return userCleanupTarget{}, ErrValidation("无效的用户标识")
	}
	queryID := strings.TrimSpace(explicitUserID)
	if queryID == "" {
		queryID = parsedID
	}
	candidateScreen := parsedScreen
	if candidateScreen == "" && parsedID == "" && explicitUserID == "" {
		candidateScreen = strings.TrimPrefix(raw, "@")
	}
	if queryID == "" && candidateScreen == "" {
		return userCleanupTarget{}, ErrValidation("无效的用户标识")
	}

	var user User
	userFound := false
	if queryID != "" {
		err := q.GetContext(ctx, &user, `SELECT * FROM users WHERE id = ?`, queryID)
		if err == nil {
			userFound = true
		} else if !errors.Is(err, sql.ErrNoRows) {
			return target, err
		}
	}
	if !userFound && queryID == "" && candidateScreen != "" {
		err := q.GetContext(ctx, &user, `SELECT * FROM users WHERE lower(screen_name) = lower(?) ORDER BY updated_at DESC, id ASC LIMIT 1`, candidateScreen)
		if err == nil {
			userFound = true
			queryID = user.ID
		} else if !errors.Is(err, sql.ErrNoRows) {
			return target, err
		}
	}
	target.UserID = queryID
	if userFound {
		target.ScreenName = user.ScreenName
		target.DisplayName = user.Name
		target.AvatarURL = user.AvatarURL
		target.addScreenName(user.ScreenName)
	}

	// 没有 users 行（或按用户名解析）时，从推文/归档运行记录补全身份。
	if target.UserID == "" && candidateScreen != "" {
		var row struct {
			AuthorID   string `db:"author_id"`
			ScreenName string `db:"screen_name"`
			AuthorName string `db:"author_name"`
		}
		err := q.GetContext(ctx, &row, `SELECT author_id, screen_name, author_name FROM tweets WHERE lower(screen_name) = lower(?) ORDER BY published_at DESC, updated_at DESC, id DESC LIMIT 1`, candidateScreen)
		if err == nil {
			if row.AuthorID != "" {
				target.UserID = row.AuthorID
			}
			if target.ScreenName == "" {
				target.ScreenName = row.ScreenName
			}
			if target.DisplayName == "" {
				target.DisplayName = row.AuthorName
			}
			target.addScreenName(row.ScreenName)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return target, err
		}
	}
	if target.ScreenName == "" && candidateScreen != "" {
		target.ScreenName = candidateScreen
		target.addScreenName(candidateScreen)
	}
	if target.UserID != "" {
		var row struct {
			ScreenName string `db:"screen_name"`
			Name       string `db:"name"`
		}
		err := q.GetContext(ctx, &row, `SELECT screen_name, name FROM archive_user_runs WHERE user_id = ? ORDER BY started_at DESC, id DESC LIMIT 1`, target.UserID)
		if err == nil {
			if target.ScreenName == "" {
				target.ScreenName = row.ScreenName
			}
			if target.DisplayName == "" {
				target.DisplayName = row.Name
			}
			target.addScreenName(row.ScreenName)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return target, err
		}
	}
	if target.UserID == "" && candidateScreen != "" {
		var row struct {
			UserID     string `db:"user_id"`
			ScreenName string `db:"screen_name"`
			Name       string `db:"name"`
		}
		err := q.GetContext(ctx, &row, `SELECT user_id, screen_name, name FROM archive_user_runs WHERE lower(screen_name) = lower(?) ORDER BY started_at DESC, id DESC LIMIT 1`, candidateScreen)
		if err == nil {
			if row.UserID != "" {
				target.UserID = row.UserID
			}
			if target.ScreenName == "" {
				target.ScreenName = row.ScreenName
			}
			if target.DisplayName == "" {
				target.DisplayName = row.Name
			}
			target.addScreenName(row.ScreenName)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return target, err
		}
	}
	if target.UserID != "" {
		// 该 user_id 下历史所有 screen_name（防改名遗漏）。
		var names []string
		if err := q.SelectContext(ctx, &names, `SELECT DISTINCT screen_name FROM tweets WHERE author_id = ? AND screen_name <> ''`, target.UserID); err != nil {
			return target, err
		}
		for _, name := range names {
			target.addScreenName(name)
		}
		var runNames []string
		if err := q.SelectContext(ctx, &runNames, `SELECT DISTINCT screen_name FROM archive_user_runs WHERE user_id = ? AND screen_name <> ''`, target.UserID); err != nil {
			return target, err
		}
		for _, name := range runNames {
			target.addScreenName(name)
		}
		if target.ScreenName == "" {
			var latest struct {
				ScreenName string `db:"screen_name"`
				AuthorName string `db:"author_name"`
			}
			err := q.GetContext(ctx, &latest, `SELECT screen_name, author_name FROM tweets WHERE author_id = ? AND screen_name <> '' ORDER BY published_at DESC, updated_at DESC, id DESC LIMIT 1`, target.UserID)
			if err == nil {
				target.ScreenName = latest.ScreenName
				if target.DisplayName == "" {
					target.DisplayName = latest.AuthorName
				}
				target.addScreenName(latest.ScreenName)
			} else if !errors.Is(err, sql.ErrNoRows) {
				return target, err
			}
		}
	}
	if target.ScreenName == "" && target.UserID != "" {
		target.ScreenName = target.UserID
	}
	if target.ScreenName == "" && candidateScreen != "" {
		target.ScreenName = candidateScreen
		target.addScreenName(candidateScreen)
	}
	if candidateScreen != "" {
		target.addScreenName(candidateScreen)
	}
	if target.UserID != "" {
		entities := []UserEntity{}
		if err := q.SelectContext(ctx, &entities, `SELECT * FROM user_entities WHERE user_id = ? ORDER BY id`, target.UserID); err != nil {
			return target, err
		}
		seenDirs := map[string]bool{}
		for _, item := range entities {
			entity := userCleanupEntity{
				ID:        item.ID,
				UserID:    item.UserID,
				Name:      item.Name,
				ParentDir: item.ParentDir,
				Prefix:    libraryEntityPrefixPath(item.ParentDir, item.Name),
			}
			parent := strings.TrimSpace(item.ParentDir)
			name := strings.TrimSpace(item.Name)
			if parent != "" && !strings.Contains(parent, "://") && filepath.IsAbs(parent) {
				if name != "" && name != "." && name != ".." && !strings.ContainsAny(name, `/\`) {
					entity.AbsDir = filepath.Clean(filepath.Join(parent, name))
				} else {
					entity.AbsDir = filepath.Clean(parent)
				}
				if !seenDirs[entity.AbsDir] {
					seenDirs[entity.AbsDir] = true
					target.AbsDirs = append(target.AbsDirs, entity.AbsDir)
				}
			}
			target.Entities = append(target.Entities, entity)
		}
	}
	if target.DisplayName == "" {
		target.DisplayName = target.ScreenName
	}
	return target, nil
}

// ListArchivedUsers 合并推文归档作者与媒体归档库用户，支持搜索、排序与分页。
func (s *Store) ListArchivedUsers(ctx context.Context, q string, sortOrder string, page, pageSize int) ([]ArchivedUserSummary, int, error) {
	if page < 1 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = 50
	}
	if pageSize > 200 {
		pageSize = 200
	}
	type tweetAuthorAggregate struct {
		Key        string    `db:"author_key"`
		AuthorID   string    `db:"author_id"`
		ScreenName string    `db:"screen_name"`
		AuthorName string    `db:"author_name"`
		TweetCount int       `db:"tweet_count"`
		LatestAt   time.Time `db:"latest_at"`
	}
	aggregates := []tweetAuthorAggregate{}
	err := s.reader().SelectContext(ctx, &aggregates, `
WITH base AS (
	SELECT CASE WHEN author_id <> '' THEN author_id ELSE 'sn:' || lower(screen_name) END AS author_key,
		author_id, screen_name, author_name, published_at, updated_at, id
	FROM tweets
	WHERE author_id <> '' OR screen_name <> ''
)
SELECT b.author_key AS author_key,
	COALESCE(MAX(b.author_id), '') AS author_id,
	(SELECT b2.screen_name FROM base b2 WHERE b2.author_key = b.author_key AND b2.screen_name <> ''
		ORDER BY b2.published_at DESC, b2.updated_at DESC, b2.id DESC LIMIT 1) AS screen_name,
	(SELECT b2.author_name FROM base b2 WHERE b2.author_key = b.author_key
		ORDER BY b2.published_at DESC, b2.updated_at DESC, b2.id DESC LIMIT 1) AS author_name,
	COUNT(*) AS tweet_count,
	COALESCE(MAX(b.published_at), MAX(b.updated_at)) AS latest_at
FROM base b
GROUP BY b.author_key`)
	if err != nil {
		return nil, 0, err
	}
	libraryUsers, err := s.ListLibraryUsers(ctx)
	if err != nil {
		return nil, 0, err
	}
	users := []User{}
	if err := s.reader().SelectContext(ctx, &users, `SELECT * FROM users ORDER BY updated_at DESC, id ASC`); err != nil {
		return nil, 0, err
	}
	usersByID := make(map[string]User, len(users))
	usersByScreen := make(map[string]User, len(users))
	for _, user := range users {
		usersByID[user.ID] = user
		lower := strings.ToLower(user.ScreenName)
		if lower != "" {
			if _, exists := usersByScreen[lower]; !exists {
				usersByScreen[lower] = user
			}
		}
	}

	entries := map[string]*ArchivedUserSummary{}
	screenIndex := map[string]string{} // lower screen name -> entry key
	mergeEntry := func(item ArchivedUserSummary, isTweet bool) {
		lowerScreen := strings.ToLower(item.ScreenName)
		var existing *ArchivedUserSummary
		key := ""
		if item.UserID != "" {
			key = "id:" + item.UserID
			existing = entries[key]
			if existing == nil {
				if screenKey, ok := screenIndex[lowerScreen]; ok {
					if candidate := entries[screenKey]; candidate != nil && candidate.UserID == "" {
						delete(entries, screenKey)
						candidate.UserID = item.UserID
						key = "id:" + item.UserID
						entries[key] = candidate
						screenIndex[lowerScreen] = key
						existing = candidate
					}
				}
			}
		} else {
			key = "sn:" + lowerScreen
			existing = entries[key]
			if existing == nil {
				if screenKey, ok := screenIndex[lowerScreen]; ok {
					existing = entries[screenKey]
					key = screenKey
				}
			}
		}
		if existing == nil {
			if item.UserID != "" {
				key = "id:" + item.UserID
			} else {
				key = "sn:" + lowerScreen
			}
			copied := item
			entries[key] = &copied
			if lowerScreen != "" {
				screenIndex[lowerScreen] = key
			}
			return
		}
		if isTweet {
			existing.TweetCount += item.TweetCount
			if item.LatestAt.After(existing.LatestAt) {
				existing.LatestAt = item.LatestAt
			}
		} else {
			existing.MediaCount += item.MediaCount
			existing.TotalBytes += item.TotalBytes
			if item.LatestAt.After(existing.LatestAt) {
				existing.LatestAt = item.LatestAt
			}
		}
		if existing.UserID == "" && item.UserID != "" {
			existing.UserID = item.UserID
		}
		if existing.ScreenName == "" && item.ScreenName != "" {
			existing.ScreenName = item.ScreenName
		}
		if existing.DisplayName == "" && item.DisplayName != "" {
			existing.DisplayName = item.DisplayName
		}
		if existing.AvatarURL == "" && item.AvatarURL != "" {
			existing.AvatarURL = item.AvatarURL
		}
		if lowerScreen != "" {
			screenIndex[lowerScreen] = key
		}
	}
	for _, agg := range aggregates {
		mergeEntry(ArchivedUserSummary{
			UserID:      agg.AuthorID,
			ScreenName:  agg.ScreenName,
			DisplayName: agg.AuthorName,
			TweetCount:  agg.TweetCount,
			LatestAt:    agg.LatestAt,
		}, true)
	}
	for _, item := range libraryUsers {
		mergeEntry(ArchivedUserSummary{
			UserID:      item.UserID,
			ScreenName:  item.ScreenName,
			DisplayName: item.DisplayName,
			AvatarURL:   item.AvatarURL,
			MediaCount:  item.MediaCount,
			TotalBytes:  item.TotalBytes,
			LatestAt:    item.LatestAt,
		}, false)
	}
	for _, entry := range entries {
		user, ok := usersByID[entry.UserID]
		if !ok {
			if screenKey, found := screenIndex[strings.ToLower(entry.ScreenName)]; found {
				if indexed := entries[screenKey]; indexed != nil {
					user, ok = usersByID[indexed.UserID]
				}
			}
		}
		if !ok {
			user, ok = usersByScreen[strings.ToLower(entry.ScreenName)]
		}
		if ok {
			if entry.UserID == "" {
				entry.UserID = user.ID
			}
			if user.ScreenName != "" {
				entry.ScreenName = user.ScreenName
			}
			if user.Name != "" {
				entry.DisplayName = user.Name
			}
			if user.AvatarURL != "" {
				entry.AvatarURL = user.AvatarURL
			}
		}
		if entry.DisplayName == "" {
			entry.DisplayName = entry.ScreenName
		}
	}
	items := make([]ArchivedUserSummary, 0, len(entries))
	needle := strings.ToLower(strings.TrimSpace(q))
	for _, entry := range entries {
		if needle != "" {
			if !strings.Contains(strings.ToLower(entry.ScreenName), needle) &&
				!strings.Contains(strings.ToLower(entry.DisplayName), needle) &&
				!strings.Contains(strings.ToLower(entry.UserID), needle) {
				continue
			}
		}
		items = append(items, *entry)
	}
	sortArchivedUsers(items, sortOrder)
	total := len(items)
	totalPages := max(1, (total+pageSize-1)/pageSize)
	if page > totalPages {
		page = totalPages
	}
	start := (page - 1) * pageSize
	if start >= total {
		return []ArchivedUserSummary{}, total, nil
	}
	end := min(start+pageSize, total)
	return items[start:end], total, nil
}

func sortArchivedUsers(items []ArchivedUserSummary, order string) {
	less := func(i, j int) bool {
		a, b := items[i], items[j]
		switch order {
		case "bytes_desc":
			if a.TotalBytes != b.TotalBytes {
				return a.TotalBytes > b.TotalBytes
			}
		case "tweets_desc":
			if a.TweetCount != b.TweetCount {
				return a.TweetCount > b.TweetCount
			}
		default:
			if !a.LatestAt.Equal(b.LatestAt) {
				return a.LatestAt.After(b.LatestAt)
			}
		}
		if !a.LatestAt.Equal(b.LatestAt) {
			return a.LatestAt.After(b.LatestAt)
		}
		return strings.ToLower(a.ScreenName) < strings.ToLower(b.ScreenName)
	}
	sort.SliceStable(items, less)
}

type userCleanupDownload struct {
	ID       int64  `db:"id"`
	TweetID  string `db:"tweet_id"`
	FilePath string `db:"file_path"`
	Bytes    int64  `db:"bytes"`
	MediaKey string `db:"media_key"`
}

type userCleanupOrphan struct {
	Path  string
	Bytes int64
}

type userCleanupPlan struct {
	Target             userCleanupTarget
	TweetIDs           []string
	Downloads          []userCleanupDownload
	DownloadIDs        []int64
	LocalPaths         []string
	Orphans            []userCleanupOrphan
	EntityIDs          []int64
	CandidateAssetIDs  []string
	CandidateMediaKeys []string
	ArchiveMediaIDs    []string
	FailedTweetIDs     []int64
	HasSyncState       bool
}

func (s *Store) trustedCleanupRoots(ctx context.Context) []string {
	roots, _ := s.DownloadRoots(ctx)
	seen := make(map[string]bool, len(roots)+1)
	result := make([]string, 0, len(roots)+1)
	for _, root := range roots {
		clean := filepath.Clean(root)
		if clean != "" && !seen[clean] {
			seen[clean] = true
			result = append(result, clean)
		}
	}
	if cfg, err := s.GetConfig(ctx); err == nil && strings.TrimSpace(cfg.DownloadDir) != "" {
		if abs, absErr := filepath.Abs(cfg.DownloadDir); absErr == nil {
			clean := filepath.Clean(abs)
			if validateTrustedDownloadRoot(clean) == nil && !seen[clean] {
				seen[clean] = true
				result = append(result, clean)
			}
		}
	}
	return result
}

func (s *Store) collectUserCleanupPlan(ctx context.Context, q userCleanupQuery, target userCleanupTarget) (userCleanupPlan, error) {
	plan := userCleanupPlan{Target: target}
	screenNamesLower := make([]string, 0, len(target.ScreenNames))
	for _, name := range target.ScreenNames {
		if lower := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(name, "@"))); lower != "" {
			screenNamesLower = append(screenNamesLower, lower)
		}
	}
	sort.Strings(screenNamesLower)

	// 1) 推文集合
	tweetSet := map[string]bool{}
	var tweetIDs []string
	addTweetID := func(id string) {
		if id != "" && !tweetSet[id] {
			tweetSet[id] = true
			tweetIDs = append(tweetIDs, id)
		}
	}
	if target.UserID != "" {
		var ids []string
		if target.ScreenName != "" {
			if err := q.SelectContext(ctx, &ids, `SELECT id FROM tweets WHERE author_id = ? OR (author_id = '' AND lower(screen_name) = lower(?))`, target.UserID, target.ScreenName); err != nil {
				return plan, err
			}
		} else {
			if err := q.SelectContext(ctx, &ids, `SELECT id FROM tweets WHERE author_id = ?`, target.UserID); err != nil {
				return plan, err
			}
		}
		for _, id := range ids {
			addTweetID(id)
		}
	} else if len(screenNamesLower) > 0 {
		placeholders := sqlPlaceholders(len(screenNamesLower))
		args := make([]any, len(screenNamesLower))
		for i, v := range screenNamesLower {
			args[i] = v
		}
		var ids []string
		if err := q.SelectContext(ctx, &ids, `SELECT id FROM tweets WHERE lower(screen_name) IN (`+placeholders+`)`, args...); err != nil {
			return plan, err
		}
		for _, id := range ids {
			addTweetID(id)
		}
	}
	sort.Strings(tweetIDs)
	plan.TweetIDs = tweetIDs

	// 2) 下载记录集合（与媒体库归属规则对齐：tweet_id 关联 + 用户目录前缀 + asset/media_context）
	downloadByID := map[int64]userCleanupDownload{}
	collectDownloads := func(query string, args ...any) error {
		rows := []userCleanupDownload{}
		if err := q.SelectContext(ctx, &rows, query, args...); err != nil {
			return err
		}
		for _, row := range rows {
			if _, exists := downloadByID[row.ID]; !exists {
				downloadByID[row.ID] = row
			}
		}
		return nil
	}
	for start := 0; start < len(plan.TweetIDs); start += deleteChunkSize {
		chunk := plan.TweetIDs[start:min(start+deleteChunkSize, len(plan.TweetIDs))]
		args := cleanupStringArgs(chunk)
		if err := collectDownloads(`SELECT id, tweet_id, file_path, bytes, media_key FROM downloads WHERE tweet_id IN (`+sqlPlaceholders(len(chunk))+`) AND tweet_id <> ''`, args...); err != nil {
			return plan, err
		}
	}
	// 来源 B：用户实体目录前缀
	tweetAuthorCache := map[string]struct {
		exists     bool
		authorID   string
		screenName string
	}{}
	loadTweetAuthors := func(ids []string) error {
		missing := make([]string, 0, len(ids))
		seen := map[string]bool{}
		for _, id := range ids {
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			if _, ok := tweetAuthorCache[id]; !ok {
				missing = append(missing, id)
			}
		}
		for start := 0; start < len(missing); start += deleteChunkSize {
			chunk := missing[start:min(start+deleteChunkSize, len(missing))]
			rows := []struct {
				ID         string `db:"id"`
				AuthorID   string `db:"author_id"`
				ScreenName string `db:"screen_name"`
			}{}
			if err := q.SelectContext(ctx, &rows, `SELECT id, author_id, screen_name FROM tweets WHERE id IN (`+sqlPlaceholders(len(chunk))+`)`, cleanupStringArgs(chunk)...); err != nil {
				return err
			}
			for _, id := range chunk {
				tweetAuthorCache[id] = struct {
					exists     bool
					authorID   string
					screenName string
				}{}
			}
			for _, row := range rows {
				tweetAuthorCache[row.ID] = struct {
					exists     bool
					authorID   string
					screenName string
				}{exists: true, authorID: row.AuthorID, screenName: row.ScreenName}
			}
		}
		return nil
	}
	tweetBelongsToTarget := func(id string) bool {
		cached := tweetAuthorCache[id]
		if !cached.exists {
			return true // 推文行不存在时不排除
		}
		if cached.authorID != "" {
			return target.UserID != "" && cached.authorID == target.UserID
		}
		return target.matchesScreen(cached.screenName)
	}
	for _, absDir := range target.AbsDirs {
		prefix, upper := pathPrefixRange(absDir)
		rows := []userCleanupDownload{}
		if err := q.SelectContext(ctx, &rows, `SELECT id, tweet_id, file_path, bytes, media_key FROM downloads WHERE file_path >= ? AND file_path < ?`, prefix, upper); err != nil {
			return plan, err
		}
		likePrefix := escapeSQLiteLike(libraryMatchPath(absDir) + "/")
		likeRows := []userCleanupDownload{}
		if err := q.SelectContext(ctx, &likeRows, `SELECT id, tweet_id, file_path, bytes, media_key FROM downloads WHERE lower(replace(file_path, char(92), '/')) LIKE ? ESCAPE '\'`, likePrefix+"%"); err != nil {
			return plan, err
		}
		rows = append(rows, likeRows...)
		// 补充按 TweetID 判定的作者归属用到的推文
		tweetIDsForCheck := make([]string, 0, len(rows))
		for _, row := range rows {
			if row.TweetID != "" {
				tweetIDsForCheck = append(tweetIDsForCheck, row.TweetID)
			}
		}
		if err := loadTweetAuthors(tweetIDsForCheck); err != nil {
			return plan, err
		}
		for _, row := range rows {
			if row.TweetID != "" && !tweetBelongsToTarget(row.TweetID) {
				continue
			}
			if _, exists := downloadByID[row.ID]; !exists {
				downloadByID[row.ID] = row
			}
		}
	}
	// 来源 C：asset: 路径且 tweets 无对应行，通过 media_context 的 author 归属
	if len(screenNamesLower) > 0 || target.UserID != "" {
		conds := []string{}
		args := []any{}
		if target.UserID != "" {
			conds = append(conds, `json_extract(mc.payload, '$.author.id') = ?`)
			args = append(args, target.UserID)
		}
		if len(screenNamesLower) > 0 {
			conds = append(conds, `lower(json_extract(mc.payload, '$.author.screenName')) IN (`+sqlPlaceholders(len(screenNamesLower))+`)`)
			for _, name := range screenNamesLower {
				args = append(args, name)
			}
		}
		if len(conds) > 0 {
			query := `SELECT d.id, d.tweet_id, d.file_path, d.bytes, d.media_key
FROM downloads d
LEFT JOIN tweets t ON t.id = d.tweet_id
JOIN media_context mc ON mc.media_key = d.media_key
WHERE d.file_path LIKE 'asset:%' AND (d.tweet_id = '' OR t.id IS NULL) AND (` + strings.Join(conds, " OR ") + `)`
			if err := collectDownloads(query, args...); err != nil {
				return plan, err
			}
		}
	}
	downloadIDs := make([]int64, 0, len(downloadByID))
	for id := range downloadByID {
		downloadIDs = append(downloadIDs, id)
	}
	sort.Slice(downloadIDs, func(i, j int) bool { return downloadIDs[i] < downloadIDs[j] })
	plan.DownloadIDs = downloadIDs
	plan.Downloads = make([]userCleanupDownload, 0, len(downloadIDs))
	pathSeen := map[string]bool{}
	mediaKeySeen := map[string]bool{}
	assetSeen := map[string]bool{}
	for _, id := range downloadIDs {
		row := downloadByID[id]
		plan.Downloads = append(plan.Downloads, row)
		if row.FilePath != "" && !strings.HasPrefix(row.FilePath, "asset:") {
			if !pathSeen[row.FilePath] {
				pathSeen[row.FilePath] = true
				plan.LocalPaths = append(plan.LocalPaths, row.FilePath)
			}
		}
		if row.MediaKey != "" && !mediaKeySeen[row.MediaKey] {
			mediaKeySeen[row.MediaKey] = true
			plan.CandidateMediaKeys = append(plan.CandidateMediaKeys, row.MediaKey)
		}
		if strings.HasPrefix(row.FilePath, "asset:") {
			rest := strings.TrimPrefix(row.FilePath, "asset:")
			if slash := strings.IndexByte(rest, '/'); slash > 0 {
				rest = rest[:slash]
			}
			if rest != "" && !assetSeen[rest] {
				assetSeen[rest] = true
				plan.CandidateAssetIDs = append(plan.CandidateAssetIDs, rest)
			}
		}
	}
	sort.Strings(plan.CandidateMediaKeys)
	// 下载关联资产
	for start := 0; start < len(plan.DownloadIDs); start += deleteChunkSize {
		chunk := plan.DownloadIDs[start:min(start+deleteChunkSize, len(plan.DownloadIDs))]
		var assetIDs []string
		if err := q.SelectContext(ctx, &assetIDs, `SELECT DISTINCT asset_id FROM download_assets WHERE download_id IN (`+sqlPlaceholders(len(chunk))+`)`, cleanupInt64Args(chunk)...); err != nil {
			return plan, err
		}
		for _, aid := range assetIDs {
			if aid != "" && !assetSeen[aid] {
				assetSeen[aid] = true
				plan.CandidateAssetIDs = append(plan.CandidateAssetIDs, aid)
			}
		}
	}
	// media_assets 关联资产
	for start := 0; start < len(plan.CandidateMediaKeys); start += deleteChunkSize {
		chunk := plan.CandidateMediaKeys[start:min(start+deleteChunkSize, len(plan.CandidateMediaKeys))]
		var assetIDs []string
		if err := q.SelectContext(ctx, &assetIDs, `SELECT DISTINCT asset_id FROM media_assets WHERE media_key IN (`+sqlPlaceholders(len(chunk))+`) AND asset_id <> ''`, cleanupStringArgs(chunk)...); err != nil {
			return plan, err
		}
		for _, aid := range assetIDs {
			if aid != "" && !assetSeen[aid] {
				assetSeen[aid] = true
				plan.CandidateAssetIDs = append(plan.CandidateAssetIDs, aid)
			}
		}
	}
	sort.Strings(plan.CandidateAssetIDs)

	// 推文媒体关联（用于删除后清理无引用 archive_media）
	archiveMediaSeen := map[string]bool{}
	for start := 0; start < len(plan.TweetIDs); start += deleteChunkSize {
		chunk := plan.TweetIDs[start:min(start+deleteChunkSize, len(plan.TweetIDs))]
		var mediaIDs []string
		if err := q.SelectContext(ctx, &mediaIDs, `SELECT DISTINCT media_id FROM tweet_media WHERE tweet_id IN (`+sqlPlaceholders(len(chunk))+`)`, cleanupStringArgs(chunk)...); err != nil {
			return plan, err
		}
		for _, mid := range mediaIDs {
			if mid != "" && !archiveMediaSeen[mid] {
				archiveMediaSeen[mid] = true
				plan.ArchiveMediaIDs = append(plan.ArchiveMediaIDs, mid)
			}
		}
	}
	sort.Strings(plan.ArchiveMediaIDs)

	// 3) 用户实体目录下的孤儿媒体文件
	roots := s.trustedCleanupRoots(ctx)
	hidden := map[string]bool{}
	recorded := map[string]bool{}
	for _, root := range roots {
		prefix, upper := pathPrefixRange(root)
		var hiddenPaths []string
		if err := q.SelectContext(ctx, &hiddenPaths, `SELECT file_path FROM library_hidden_files WHERE file_path >= ? AND file_path < ?`, prefix, upper); err != nil {
			return plan, err
		}
		for _, p := range hiddenPaths {
			hidden[filepath.Clean(p)] = true
		}
		var recordedPaths []string
		if err := q.SelectContext(ctx, &recordedPaths, `SELECT file_path FROM downloads WHERE file_path >= ? AND file_path < ?`, prefix, upper); err != nil {
			return plan, err
		}
		for _, p := range recordedPaths {
			if p == "" || strings.HasPrefix(p, "asset:") {
				continue
			}
			if abs, err := filepath.Abs(p); err == nil {
				recorded[filepath.Clean(abs)] = true
			}
		}
	}
	orphanSeen := map[string]bool{}
	for _, dir := range target.AbsDirs {
		if !pathWithinAnyRoot(dir, roots) {
			continue
		}
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		_ = filepath.WalkDir(dir, func(p string, entry os.DirEntry, walkErr error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if walkErr != nil || entry.IsDir() {
				return nil
			}
			if entry.Type()&os.ModeSymlink != 0 {
				return nil
			}
			if !IsLibraryMediaPath(p) || strings.HasSuffix(strings.ToLower(p), ".preview.jpg") {
				return nil
			}
			cleaned := filepath.Clean(p)
			if orphanSeen[cleaned] || hidden[cleaned] || recorded[cleaned] {
				return nil
			}
			fileInfo, infoErr := entry.Info()
			if infoErr != nil || !fileInfo.Mode().IsRegular() {
				return nil
			}
			orphanSeen[cleaned] = true
			plan.Orphans = append(plan.Orphans, userCleanupOrphan{Path: cleaned, Bytes: fileInfo.Size()})
			return nil
		})
	}
	sort.Slice(plan.Orphans, func(i, j int) bool { return plan.Orphans[i].Path < plan.Orphans[j].Path })

	for _, entity := range target.Entities {
		plan.EntityIDs = append(plan.EntityIDs, entity.ID)
	}

	// 4) 失败推文集合
	failedSeen := map[int64]bool{}
	for start := 0; start < len(plan.TweetIDs); start += deleteChunkSize {
		chunk := plan.TweetIDs[start:min(start+deleteChunkSize, len(plan.TweetIDs))]
		var ids []int64
		if err := q.SelectContext(ctx, &ids, `SELECT id FROM failed_tweets WHERE tweet_id IN (`+sqlPlaceholders(len(chunk))+`)`, cleanupStringArgs(chunk)...); err != nil {
			return plan, err
		}
		for _, id := range ids {
			failedSeen[id] = true
		}
	}
	for start := 0; start < len(plan.EntityIDs); start += deleteChunkSize {
		chunk := plan.EntityIDs[start:min(start+deleteChunkSize, len(plan.EntityIDs))]
		var ids []int64
		if err := q.SelectContext(ctx, &ids, `SELECT id FROM failed_tweets WHERE entity_id IN (`+sqlPlaceholders(len(chunk))+`)`, cleanupInt64Args(chunk)...); err != nil {
			return plan, err
		}
		for _, id := range ids {
			failedSeen[id] = true
		}
	}
	for id := range failedSeen {
		plan.FailedTweetIDs = append(plan.FailedTweetIDs, id)
	}
	sort.Slice(plan.FailedTweetIDs, func(i, j int) bool { return plan.FailedTweetIDs[i] < plan.FailedTweetIDs[j] })

	// 5) 是否存在同步状态
	if target.UserID != "" {
		if len(plan.FailedTweetIDs) > 0 || len(target.Entities) > 0 {
			plan.HasSyncState = true
		} else {
			for _, query := range []string{
				`SELECT 1 FROM tweet_sync WHERE user_id = ? LIMIT 1`,
				`SELECT 1 FROM media_sync WHERE user_id = ? LIMIT 1`,
				`SELECT 1 FROM archive_user_firsts WHERE user_id = ? LIMIT 1`,
			} {
				var one int
				err := q.GetContext(ctx, &one, query, target.UserID)
				if err == nil {
					plan.HasSyncState = true
					break
				}
				if !errors.Is(err, sql.ErrNoRows) {
					return plan, err
				}
			}
		}
	}
	return plan, nil
}

func cleanupStringArgs(values []string) []any {
	args := make([]any, len(values))
	for i, v := range values {
		args[i] = v
	}
	return args
}

func cleanupInt64Args(values []int64) []any {
	args := make([]any, len(values))
	for i, v := range values {
		args[i] = v
	}
	return args
}

func escapeSQLiteLike(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, `%`, `\%`)
	value = strings.ReplaceAll(value, `_`, `\_`)
	return value
}

func parseAssetIDFromPath(filePath string) string {
	if !strings.HasPrefix(filePath, "asset:") {
		return ""
	}
	rest := strings.TrimPrefix(filePath, "asset:")
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		rest = rest[:slash]
	}
	return rest
}

type userCleanupReferenceAnalysis struct {
	SafeLocalPaths     []string
	SharedLocalPaths   []string
	SafeLocalSet       map[string]bool
	SharedLocalSet     map[string]bool
	UnreferencedAssets []Asset
	RetainedAssets     []Asset
	RemoteAssets       []userCleanupRemoteAsset
	EstimatedBytes     int64
	LocalPathBytes     map[string]int64
}

type userCleanupRemoteAsset struct {
	Asset  Asset
	Target config.StorageTarget
	Key    string
}

func findAssetStorageTarget(documents map[int64]config.StorageDocument, asset Asset) (config.StorageTarget, bool) {
	document, ok := documents[asset.PolicyVersion]
	if !ok {
		return config.StorageTarget{}, false
	}
	for _, target := range document.Targets {
		if target.ID == asset.TargetID && target.Version == asset.TargetVersion {
			return target, true
		}
	}
	return config.StorageTarget{}, false
}

func loadAssetsByIDs(ctx context.Context, q userCleanupQuery, ids []string) ([]Asset, error) {
	result := []Asset{}
	seen := map[string]bool{}
	for start := 0; start < len(ids); start += deleteChunkSize {
		chunk := ids[start:min(start+deleteChunkSize, len(ids))]
		rows := []Asset{}
		if err := q.SelectContext(ctx, &rows, `SELECT * FROM assets WHERE id IN (`+sqlPlaceholders(len(chunk))+`)`, cleanupStringArgs(chunk)...); err != nil {
			return nil, err
		}
		for _, row := range rows {
			if !seen[row.ID] {
				seen[row.ID] = true
				result = append(result, row)
			}
		}
	}
	return result, nil
}

func (s *Store) analyzeUserCleanupReferences(ctx context.Context, q userCleanupQuery, plan userCleanupPlan) (userCleanupReferenceAnalysis, error) {
	analysis := userCleanupReferenceAnalysis{
		SafeLocalSet:   map[string]bool{},
		SharedLocalSet: map[string]bool{},
		LocalPathBytes: map[string]int64{},
	}
	targetDownloadSet := make(map[int64]bool, len(plan.DownloadIDs))
	for _, id := range plan.DownloadIDs {
		targetDownloadSet[id] = true
	}
	documents, err := loadStorageDocumentsWith(ctx, q)
	if err != nil {
		return analysis, err
	}
	// 候选路径 -> 仍被其他下载记录或资产关联引用的判定
	localCandidates := map[string]bool{}
	for _, p := range plan.LocalPaths {
		if p != "" && !strings.HasPrefix(p, "asset:") {
			localCandidates[filepath.Clean(p)] = true
		}
	}
	// 候选资产引用分析
	remainingAssetRefs := map[string]bool{}
	assets, err := loadAssetsByIDs(ctx, q, plan.CandidateAssetIDs)
	if err != nil {
		return analysis, err
	}
	assetIDs := make([]string, len(assets))
	for i, asset := range assets {
		assetIDs[i] = asset.ID
	}
	for start := 0; start < len(assetIDs); start += deleteChunkSize {
		chunk := assetIDs[start:min(start+deleteChunkSize, len(assetIDs))]
		rows := []struct {
			AssetID    string `db:"asset_id"`
			DownloadID int64  `db:"download_id"`
		}{}
		if err := q.SelectContext(ctx, &rows, `SELECT asset_id, download_id FROM download_assets WHERE asset_id IN (`+sqlPlaceholders(len(chunk))+`)`, cleanupStringArgs(chunk)...); err != nil {
			return analysis, err
		}
		for _, row := range rows {
			if !targetDownloadSet[row.DownloadID] {
				remainingAssetRefs[row.AssetID] = true
			}
		}
	}
	// 将被删除的 media_keys 集合：仅删除不再被任何剩余 download 使用的 media_key
	stillUsedMediaKeys := map[string]bool{}
	for start := 0; start < len(plan.CandidateMediaKeys); start += deleteChunkSize {
		chunk := plan.CandidateMediaKeys[start:min(start+deleteChunkSize, len(plan.CandidateMediaKeys))]
		rows := []struct {
			ID       int64  `db:"id"`
			MediaKey string `db:"media_key"`
		}{}
		if err := q.SelectContext(ctx, &rows, `SELECT id, media_key FROM downloads WHERE media_key IN (`+sqlPlaceholders(len(chunk))+`)`, cleanupStringArgs(chunk)...); err != nil {
			return analysis, err
		}
		for _, row := range rows {
			if !targetDownloadSet[row.ID] {
				stillUsedMediaKeys[row.MediaKey] = true
			}
		}
	}
	for start := 0; start < len(assetIDs); start += deleteChunkSize {
		chunk := assetIDs[start:min(start+deleteChunkSize, len(assetIDs))]
		rows := []struct {
			MediaKey string `db:"media_key"`
			AssetID  string `db:"asset_id"`
		}{}
		if err := q.SelectContext(ctx, &rows, `SELECT media_key, asset_id FROM media_assets WHERE asset_id IN (`+sqlPlaceholders(len(chunk))+`) AND asset_id <> ''`, cleanupStringArgs(chunk)...); err != nil {
			return analysis, err
		}
		for _, row := range rows {
			if !containsString(plan.CandidateMediaKeys, row.MediaKey) || stillUsedMediaKeys[row.MediaKey] {
				remainingAssetRefs[row.AssetID] = true
			}
		}
	}
	for _, asset := range assets {
		if remainingAssetRefs[asset.ID] {
			analysis.RetainedAssets = append(analysis.RetainedAssets, asset)
			continue
		}
		analysis.UnreferencedAssets = append(analysis.UnreferencedAssets, asset)
		target, ok := findAssetStorageTarget(documents, asset)
		if !ok {
			continue
		}
		if target.Type == "s3" {
			analysis.RemoteAssets = append(analysis.RemoteAssets, userCleanupRemoteAsset{Asset: asset, Target: target, Key: asset.Key})
			continue
		}
		if localPath, ok := localAssetPath(documents, asset); ok {
			localCandidates[filepath.Clean(localPath)] = true
		}
	}
	// 对全部候选本地路径判断是否仍被其他下载记录或资产关联引用
	pathList := make([]string, 0, len(localCandidates))
	for p := range localCandidates {
		pathList = append(pathList, p)
	}
	sort.Strings(pathList)
	// 剩余下载直接引用
	remainingPathRefs := map[string]bool{}
	for start := 0; start < len(pathList); start += deleteChunkSize {
		chunk := pathList[start:min(start+deleteChunkSize, len(pathList))]
		rows := []struct {
			ID       int64  `db:"id"`
			FilePath string `db:"file_path"`
		}{}
		if err := q.SelectContext(ctx, &rows, `SELECT id, file_path FROM downloads WHERE file_path IN (`+sqlPlaceholders(len(chunk))+`)`, cleanupStringArgs(chunk)...); err != nil {
			return analysis, err
		}
		for _, row := range rows {
			if !targetDownloadSet[row.ID] {
				remainingPathRefs[filepath.Clean(row.FilePath)] = true
			}
		}
	}
	// 剩余下载关联的资产解析到同一路径
	pathToAssetIDs := map[string][]string{}
	for _, document := range documents {
		for _, target := range document.Targets {
			if target.Type == "s3" || strings.TrimSpace(target.Root) == "" {
				continue
			}
			absRoot, err := filepath.Abs(target.Root)
			if err != nil {
				continue
			}
			absRoot = filepath.Clean(absRoot)
			relToPath := map[string]string{}
			for _, p := range pathList {
				rel, relErr := filepath.Rel(absRoot, p)
				if relErr != nil || !filepath.IsLocal(rel) {
					continue
				}
				relSlash := filepath.ToSlash(rel)
				relToPath[relSlash] = p
			}
			if len(relToPath) == 0 {
				continue
			}
			rels := make([]string, 0, len(relToPath))
			for rel := range relToPath {
				rels = append(rels, rel)
			}
			for start := 0; start < len(rels); start += deleteChunkSize {
				chunk := rels[start:min(start+deleteChunkSize, len(rels))]
				rows := []struct {
					ID  string `db:"id"`
					Key string `db:"object_key"`
				}{}
				if err := q.SelectContext(ctx, &rows, `SELECT id, object_key FROM assets WHERE target_id = ? AND target_version = ? AND object_key IN (`+sqlPlaceholders(len(chunk))+`)`, append([]any{target.ID, target.Version}, cleanupStringArgs(chunk)...)...); err != nil {
					return analysis, err
				}
				for _, row := range rows {
					if p, ok := relToPath[row.Key]; ok {
						pathToAssetIDs[p] = append(pathToAssetIDs[p], row.ID)
					}
				}
			}
		}
	}
	pathAssets := make([]string, 0)
	for _, ids := range pathToAssetIDs {
		pathAssets = append(pathAssets, ids...)
	}
	assetToPath := map[string]string{}
	for p, ids := range pathToAssetIDs {
		for _, id := range ids {
			assetToPath[id] = p
		}
	}
	if len(pathAssets) > 0 {
		for start := 0; start < len(pathAssets); start += deleteChunkSize {
			chunk := pathAssets[start:min(start+deleteChunkSize, len(pathAssets))]
			rows := []struct {
				AssetID    string `db:"asset_id"`
				DownloadID int64  `db:"download_id"`
			}{}
			if err := q.SelectContext(ctx, &rows, `SELECT asset_id, download_id FROM download_assets WHERE asset_id IN (`+sqlPlaceholders(len(chunk))+`)`, cleanupStringArgs(chunk)...); err != nil {
				return analysis, err
			}
			for _, row := range rows {
				if !targetDownloadSet[row.DownloadID] {
					if p := assetToPath[row.AssetID]; p != "" {
						remainingPathRefs[p] = true
					}
				}
			}
		}
	}
	// 路径体积（优先磁盘 stat，其次下载记录/资产大小）
	pathDownloadBytes := map[string]int64{}
	for _, row := range plan.Downloads {
		if row.FilePath != "" && !strings.HasPrefix(row.FilePath, "asset:") {
			clean := filepath.Clean(row.FilePath)
			if row.Bytes > pathDownloadBytes[clean] {
				pathDownloadBytes[clean] = row.Bytes
			}
		}
	}
	for _, p := range pathList {
		if remainingPathRefs[p] {
			analysis.SharedLocalSet[p] = true
			analysis.SharedLocalPaths = append(analysis.SharedLocalPaths, p)
			continue
		}
		analysis.SafeLocalSet[p] = true
		analysis.SafeLocalPaths = append(analysis.SafeLocalPaths, p)
		size := pathDownloadBytes[p]
		if info, statErr := os.Stat(p); statErr == nil && info.Mode().IsRegular() {
			size = info.Size()
		}
		analysis.LocalPathBytes[p] = size
		analysis.EstimatedBytes += size
	}
	for _, orphan := range plan.Orphans {
		analysis.EstimatedBytes += orphan.Bytes
	}
	// 远端与未解析目标的资产体积
	for _, asset := range analysis.UnreferencedAssets {
		if _, ok := findAssetStorageTarget(documents, asset); !ok {
			continue
		}
		target, _ := findAssetStorageTarget(documents, asset)
		if target.Type == "s3" {
			analysis.EstimatedBytes += asset.Size
			continue
		}
		if localPath, ok := localAssetPath(documents, asset); ok && !analysis.SafeLocalSet[filepath.Clean(localPath)] && !analysis.SharedLocalSet[filepath.Clean(localPath)] {
			analysis.EstimatedBytes += asset.Size
		}
	}
	return analysis, nil
}

func cleanupInputMatchesTarget(input string, target userCleanupTarget) bool {
	userID, screen := parseCleanupUserInput(input)
	if userID != "" {
		if target.UserID != "" {
			return userID == target.UserID
		}
		return false
	}
	if screen != "" && target.matchesScreen(screen) {
		return true
	}
	plain := strings.TrimPrefix(strings.TrimSpace(input), "@")
	if plain != "" && target.matchesScreen(plain) {
		return true
	}
	return false
}

func checkpointPayloadMatchesTarget(payload []byte, target userCleanupTarget) bool {
	if len(payload) == 0 {
		return false
	}
	var value any
	if err := json.Unmarshal(payload, &value); err != nil {
		return false
	}
	userMatches := func(m map[string]any) bool {
		var id, screen string
		for k, v := range m {
			lower := strings.ToLower(k)
			switch lower {
			case "id", "userid", "user_id":
				switch typed := v.(type) {
				case string:
					id = typed
				case float64:
					id = strconv.FormatInt(int64(typed), 10)
				}
			case "screenname", "screen_name":
				if s, ok := v.(string); ok {
					screen = s
				}
			}
		}
		if target.UserID != "" && id != "" && id == target.UserID {
			return true
		}
		return screen != "" && target.matchesScreen(screen)
	}
	checkList := func(list []any, nestedUser bool) bool {
		for _, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if nestedUser {
				if user, ok := m["user"].(map[string]any); ok && userMatches(user) {
					return true
				}
				continue
			}
			if userMatches(m) {
				return true
			}
		}
		return false
	}
	switch root := value.(type) {
	case []any:
		if checkList(root, true) {
			return true
		}
	case map[string]any:
		if tasks, ok := root["tasks"].([]any); ok && checkList(tasks, true) {
			return true
		}
		if members, ok := root["members"].(map[string]any); ok {
			if users, ok := members["users"].([]any); ok && checkList(users, false) {
				return true
			}
		}
	}
	return false
}

func checkpointMatchesTarget(ctx context.Context, q userCleanupQuery, jobID int64, target userCleanupTarget) (bool, error) {
	var tasksPayload, payload string
	if err := q.GetContext(ctx, &tasksPayload, `SELECT payload FROM job_checkpoint_tasks WHERE job_id = ?`, jobID); err == nil {
		if checkpointPayloadMatchesTarget([]byte(tasksPayload), target) {
			return true, nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if err := q.GetContext(ctx, &payload, `SELECT payload FROM job_checkpoints WHERE job_id = ?`, jobID); err == nil {
		if checkpointPayloadMatchesTarget([]byte(payload), target) {
			return true, nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	return false, nil
}

func (s *Store) findActiveUserCleanupConflicts(ctx context.Context, q userCleanupQuery, plan userCleanupPlan) ([]UserCleanupJobRef, error) {
	activeJobs := []struct {
		ID     int64     `db:"id"`
		Kind   JobKind   `db:"kind"`
		Status JobStatus `db:"status"`
		Title  string    `db:"title"`
		Input  string    `db:"input"`
	}{}
	if err := q.SelectContext(ctx, &activeJobs, `SELECT id, kind, status, title, input FROM jobs WHERE status IN (`+activeJobStatusesSQL+`) ORDER BY id`); err != nil {
		return nil, err
	}
	if len(activeJobs) == 0 {
		return []UserCleanupJobRef{}, nil
	}
	tweetSet := make(map[string]bool, len(plan.TweetIDs))
	for _, id := range plan.TweetIDs {
		tweetSet[id] = true
	}
	conflicts := []UserCleanupJobRef{}
	for _, job := range activeJobs {
		conflict := false
		switch job.Kind {
		case JobKindAssetMigration, JobKindMediaDedup:
			conflict = true
		case JobKindUser:
			conflict = cleanupInputMatchesTarget(job.Input, plan.Target)
		case JobKindFollowing, JobKindList:
			runs := []struct {
				UserID     string `db:"user_id"`
				ScreenName string `db:"screen_name"`
			}{}
			if err := q.SelectContext(ctx, &runs, `SELECT user_id, screen_name FROM archive_user_runs WHERE job_id = ?`, job.ID); err != nil {
				return nil, err
			}
			for _, run := range runs {
				if plan.Target.UserID != "" && run.UserID == plan.Target.UserID {
					conflict = true
					break
				}
				if run.ScreenName != "" && plan.Target.matchesScreen(run.ScreenName) {
					conflict = true
					break
				}
			}
			if !conflict {
				matched, err := checkpointMatchesTarget(ctx, q, job.ID, plan.Target)
				if err != nil {
					return nil, err
				}
				conflict = matched
			}
		case JobKindTweetLink, JobKindThread:
			var jobTweetIDs []string
			if err := q.SelectContext(ctx, &jobTweetIDs, `SELECT tweet_id FROM tweet_jobs WHERE job_id = ?`, job.ID); err != nil {
				return nil, err
			}
			for _, id := range jobTweetIDs {
				if tweetSet[id] {
					conflict = true
					break
				}
			}
			if !conflict {
				if username, tweetID, err := parser.ExtractTweetURL(job.Input); err == nil {
					if tweetID != "" && tweetSet[tweetID] {
						conflict = true
					}
					if username != "" && plan.Target.matchesScreen(username) {
						conflict = true
					}
				}
			}
		case JobKindFailedRetry:
			conflict = len(plan.FailedTweetIDs) > 0
		}
		if conflict {
			conflicts = append(conflicts, UserCleanupJobRef{ID: job.ID, Kind: job.Kind, Status: job.Status, Title: job.Title})
		}
	}
	return conflicts, nil
}

func (s *Store) matchUserCleanupSchedules(ctx context.Context, q userCleanupQuery, target userCleanupTarget) ([]UserCleanupScheduleRef, error) {
	rows := []struct {
		ID        int64  `db:"id"`
		Name      string `db:"name"`
		Enabled   bool   `db:"enabled"`
		ItemsJSON string `db:"items_json"`
	}{}
	if err := q.SelectContext(ctx, &rows, `SELECT id, name, enabled, items_json FROM archive_schedules ORDER BY id`); err != nil {
		return nil, err
	}
	matches := []UserCleanupScheduleRef{}
	for _, row := range rows {
		items := []ArchiveScheduleItem{}
		if err := json.Unmarshal([]byte(row.ItemsJSON), &items); err != nil {
			continue
		}
		for _, item := range items {
			if item.Kind == JobKindUser && cleanupInputMatchesTarget(item.Input, target) {
				matches = append(matches, UserCleanupScheduleRef{ID: row.ID, Name: row.Name, Enabled: row.Enabled})
				break
			}
		}
	}
	return matches, nil
}

// PreviewUserCleanup 预览按用户清理的影响范围、活跃任务冲突与命中的定时计划。
func (s *Store) PreviewUserCleanup(ctx context.Context, userInput, explicitUserID string) (UserCleanupPreview, error) {
	target, err := resolveUserCleanupTarget(ctx, s.reader(), userInput, explicitUserID)
	if err != nil {
		return UserCleanupPreview{}, err
	}
	plan, err := s.collectUserCleanupPlan(ctx, s.reader(), target)
	if err != nil {
		return UserCleanupPreview{}, err
	}
	analysis, err := s.analyzeUserCleanupReferences(ctx, s.reader(), plan)
	if err != nil {
		return UserCleanupPreview{}, err
	}
	activeJobs, err := s.findActiveUserCleanupConflicts(ctx, s.reader(), plan)
	if err != nil {
		return UserCleanupPreview{}, err
	}
	schedules, err := s.matchUserCleanupSchedules(ctx, s.reader(), target)
	if err != nil {
		return UserCleanupPreview{}, err
	}
	downloadKeys := map[string]bool{}
	for _, row := range plan.Downloads {
		key := row.FilePath
		if key == "" {
			key = fmt.Sprintf("#%d", row.ID)
		}
		downloadKeys[key] = true
	}
	return UserCleanupPreview{
		UserID:           target.UserID,
		ScreenName:       target.ScreenName,
		DisplayName:      target.DisplayName,
		AvatarURL:        target.AvatarURL,
		TweetCount:       len(plan.TweetIDs),
		DownloadCount:    len(downloadKeys),
		DownloadRecords:  len(plan.Downloads),
		OrphanFileCount:  len(plan.Orphans),
		LocalFileCount:   len(analysis.SafeLocalPaths),
		SharedFileCount:  len(analysis.SharedLocalPaths),
		RemoteAssetCount: len(analysis.RemoteAssets),
		EstimatedBytes:   analysis.EstimatedBytes,
		FailedTweetCount: len(plan.FailedTweetIDs),
		HasSyncState:     plan.HasSyncState,
		ActiveJobs:       activeJobs,
		MatchedSchedules: schedules,
	}, nil
}

type cleanupRemovedAsset struct {
	Asset     Asset
	Remote    bool
	Target    config.StorageTarget
	LocalPath string
}

func deleteUnreferencedAssetsTx(ctx context.Context, tx *sqlx.Tx, plan userCleanupPlan) ([]cleanupRemovedAsset, error) {
	documents, err := loadStorageDocumentsWith(ctx, tx)
	if err != nil {
		return nil, err
	}
	stillUsedMediaKeys := map[string]bool{}
	for start := 0; start < len(plan.CandidateMediaKeys); start += deleteChunkSize {
		chunk := plan.CandidateMediaKeys[start:min(start+deleteChunkSize, len(plan.CandidateMediaKeys))]
		keys := []string{}
		if err := tx.SelectContext(ctx, &keys, `SELECT DISTINCT media_key FROM downloads WHERE media_key IN (`+sqlPlaceholders(len(chunk))+`) AND media_key <> ''`, cleanupStringArgs(chunk)...); err != nil {
			return nil, err
		}
		for _, key := range keys {
			stillUsedMediaKeys[key] = true
		}
	}
	assetIDSet := map[string]bool{}
	for _, id := range plan.CandidateAssetIDs {
		assetIDSet[id] = true
	}
	mediaKeysToDelete := map[string]bool{}
	for start := 0; start < len(plan.CandidateMediaKeys); start += deleteChunkSize {
		chunk := plan.CandidateMediaKeys[start:min(start+deleteChunkSize, len(plan.CandidateMediaKeys))]
		rows := []struct {
			MediaKey string `db:"media_key"`
			AssetID  string `db:"asset_id"`
		}{}
		if err := tx.SelectContext(ctx, &rows, `SELECT media_key, asset_id FROM media_assets WHERE media_key IN (`+sqlPlaceholders(len(chunk))+`)`, cleanupStringArgs(chunk)...); err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row.AssetID != "" {
				assetIDSet[row.AssetID] = true
			}
			if !stillUsedMediaKeys[row.MediaKey] {
				mediaKeysToDelete[row.MediaKey] = true
			}
		}
	}
	keysToDelete := make([]string, 0, len(mediaKeysToDelete))
	for key := range mediaKeysToDelete {
		keysToDelete = append(keysToDelete, key)
	}
	for start := 0; start < len(keysToDelete); start += deleteChunkSize {
		chunk := keysToDelete[start:min(start+deleteChunkSize, len(keysToDelete))]
		if _, err := tx.ExecContext(ctx, `DELETE FROM media_assets WHERE media_key IN (`+sqlPlaceholders(len(chunk))+`)`, cleanupStringArgs(chunk)...); err != nil {
			return nil, err
		}
	}
	candidateIDs := make([]string, 0, len(assetIDSet))
	for id := range assetIDSet {
		candidateIDs = append(candidateIDs, id)
	}
	sort.Strings(candidateIDs)
	assets, err := loadAssetsByIDs(ctx, tx, candidateIDs)
	if err != nil {
		return nil, err
	}
	remainingRefs := map[string]bool{}
	assetIDs := make([]string, len(assets))
	for i, asset := range assets {
		assetIDs[i] = asset.ID
	}
	for start := 0; start < len(assetIDs); start += deleteChunkSize {
		chunk := assetIDs[start:min(start+deleteChunkSize, len(assetIDs))]
		var ids []string
		if err := tx.SelectContext(ctx, &ids, `SELECT DISTINCT asset_id FROM download_assets WHERE asset_id IN (`+sqlPlaceholders(len(chunk))+`)`, cleanupStringArgs(chunk)...); err != nil {
			return nil, err
		}
		for _, id := range ids {
			remainingRefs[id] = true
		}
		if err := tx.SelectContext(ctx, &ids, `SELECT DISTINCT asset_id FROM media_assets WHERE asset_id IN (`+sqlPlaceholders(len(chunk))+`) AND asset_id <> ''`, cleanupStringArgs(chunk)...); err != nil {
			return nil, err
		}
		for _, id := range ids {
			remainingRefs[id] = true
		}
	}
	removed := []cleanupRemovedAsset{}
	deleteIDs := []string{}
	for _, asset := range assets {
		if remainingRefs[asset.ID] {
			continue
		}
		item := cleanupRemovedAsset{Asset: asset}
		if target, ok := findAssetStorageTarget(documents, asset); ok {
			item.Target = target
			if target.Type == "s3" {
				item.Remote = true
			} else if localPath, ok := localAssetPath(documents, asset); ok {
				item.LocalPath = localPath
			}
		}
		removed = append(removed, item)
		deleteIDs = append(deleteIDs, asset.ID)
	}
	for start := 0; start < len(deleteIDs); start += deleteChunkSize {
		chunk := deleteIDs[start:min(start+deleteChunkSize, len(deleteIDs))]
		if _, err := tx.ExecContext(ctx, `DELETE FROM assets WHERE id IN (`+sqlPlaceholders(len(chunk))+`)`, cleanupStringArgs(chunk)...); err != nil {
			return nil, err
		}
	}
	// 清理不再被任何剩余下载/媒体资产引用的 media_context
	for start := 0; start < len(plan.TweetIDs); start += deleteChunkSize {
		chunk := plan.TweetIDs[start:min(start+deleteChunkSize, len(plan.TweetIDs))]
		if _, err := tx.ExecContext(ctx, `DELETE FROM media_context WHERE tweet_id IN (`+sqlPlaceholders(len(chunk))+`)`, cleanupStringArgs(chunk)...); err != nil {
			return nil, err
		}
	}
	for start := 0; start < len(plan.CandidateMediaKeys); start += deleteChunkSize {
		chunk := plan.CandidateMediaKeys[start:min(start+deleteChunkSize, len(plan.CandidateMediaKeys))]
		if _, err := tx.ExecContext(ctx, `DELETE FROM media_context WHERE media_key IN (`+sqlPlaceholders(len(chunk))+`)
AND NOT EXISTS (SELECT 1 FROM downloads WHERE downloads.media_key = media_context.media_key)
AND NOT EXISTS (SELECT 1 FROM media_assets WHERE media_assets.media_key = media_context.media_key)`, cleanupStringArgs(chunk)...); err != nil {
			return nil, err
		}
	}
	return removed, nil
}

func cleanupHiddenPathValues(paths []string) []string {
	seen := map[string]bool{}
	result := []string{}
	for _, raw := range paths {
		raw = strings.TrimSpace(raw)
		if raw == "" || strings.HasPrefix(raw, "asset:") {
			continue
		}
		if abs, err := filepath.Abs(raw); err == nil {
			cleaned := filepath.Clean(abs)
			if !seen[cleaned] {
				seen[cleaned] = true
				result = append(result, cleaned)
			}
		}
	}
	return result
}

func (s *Store) removeCleanupHiddenPaths(ctx context.Context, tx *sqlx.Tx, paths []string) error {
	for start := 0; start < len(paths); start += deleteChunkSize {
		chunk := paths[start:min(start+deleteChunkSize, len(paths))]
		if _, err := tx.ExecContext(ctx, `DELETE FROM library_hidden_files WHERE file_path IN (`+sqlPlaceholders(len(chunk))+`)`, cleanupStringArgs(chunk)...); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) insertCleanupHiddenPaths(ctx context.Context, tx *sqlx.Tx, paths []string) error {
	for _, p := range paths {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO library_hidden_files(file_path) VALUES (?)`, p); err != nil {
			return err
		}
	}
	return nil
}

// CleanupUserData 原子化清理目标用户的推文、媒体索引、可选物理文件与同步状态。
func (s *Store) CleanupUserData(ctx context.Context, opts UserCleanupOptions) (UserCleanupResult, error) {
	result := UserCleanupResult{ResetSync: opts.ResetSync}
	s.userCleanupMu.Lock()
	defer s.userCleanupMu.Unlock()

	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()

	target, err := resolveUserCleanupTarget(ctx, tx, opts.User, opts.UserID)
	if err != nil {
		return result, err
	}
	plan, err := s.collectUserCleanupPlan(ctx, tx, target)
	if err != nil {
		return result, err
	}
	conflicts, err := s.findActiveUserCleanupConflicts(ctx, tx, plan)
	if err != nil {
		return result, err
	}
	if len(conflicts) > 0 {
		return result, NewUserCleanupConflictError("该用户存在进行中的任务，请等待任务完成或取消后再清理", conflicts)
	}
	result.UserID = target.UserID
	result.ScreenName = target.ScreenName

	var downloadResult DeleteResult
	var safeToRemove []string
	if len(plan.DownloadIDs) > 0 {
		downloadResult, safeToRemove, err = deleteDownloadsTx(ctx, tx, plan.DownloadIDs, opts.DeleteFiles)
		if err != nil {
			return result, err
		}
		result.DeletedDownloads = downloadResult.DeletedRecords
	}
	if len(plan.TweetIDs) > 0 {
		deleted, err := deleteTweetsTx(ctx, tx, plan.TweetIDs)
		if err != nil {
			return result, err
		}
		result.DeletedTweets = deleted
	}
	for start := 0; start < len(plan.ArchiveMediaIDs); start += deleteChunkSize {
		chunk := plan.ArchiveMediaIDs[start:min(start+deleteChunkSize, len(plan.ArchiveMediaIDs))]
		if _, err := tx.ExecContext(ctx, `DELETE FROM archive_media WHERE id IN (`+sqlPlaceholders(len(chunk))+`)
AND NOT EXISTS (SELECT 1 FROM tweet_media WHERE tweet_media.media_id = archive_media.id)`, cleanupStringArgs(chunk)...); err != nil {
			return result, err
		}
	}
	var removedAssets []cleanupRemovedAsset
	if opts.DeleteFiles {
		removedAssets, err = deleteUnreferencedAssetsTx(ctx, tx, plan)
		if err != nil {
			return result, err
		}
		hiddenCandidates := append([]string{}, plan.LocalPaths...)
		for _, orphan := range plan.Orphans {
			hiddenCandidates = append(hiddenCandidates, orphan.Path)
		}
		for _, asset := range removedAssets {
			if asset.LocalPath != "" {
				hiddenCandidates = append(hiddenCandidates, asset.LocalPath)
			}
		}
		if err := s.removeCleanupHiddenPaths(ctx, tx, cleanupHiddenPathValues(hiddenCandidates)); err != nil {
			return result, err
		}
	} else {
		hiddenCandidates := []string{}
		for _, p := range plan.LocalPaths {
			if IsLibraryMediaPath(p) {
				hiddenCandidates = append(hiddenCandidates, p)
			}
		}
		for _, orphan := range plan.Orphans {
			hiddenCandidates = append(hiddenCandidates, orphan.Path)
		}
		if err := s.insertCleanupHiddenPaths(ctx, tx, cleanupHiddenPathValues(hiddenCandidates)); err != nil {
			return result, err
		}
	}
	if opts.ResetSync {
		for start := 0; start < len(plan.FailedTweetIDs); start += deleteChunkSize {
			chunk := plan.FailedTweetIDs[start:min(start+deleteChunkSize, len(plan.FailedTweetIDs))]
			res, err := tx.ExecContext(ctx, `DELETE FROM failed_tweets WHERE id IN (`+sqlPlaceholders(len(chunk))+`)`, cleanupInt64Args(chunk)...)
			if err != nil {
				return result, err
			}
			if n, err := res.RowsAffected(); err == nil {
				result.DeletedFailedTweets += int(n)
			}
		}
		if target.UserID != "" {
			for _, stmt := range []string{
				`DELETE FROM tweet_sync WHERE user_id = ?`,
				`DELETE FROM media_sync WHERE user_id = ?`,
				`DELETE FROM archive_user_firsts WHERE user_id = ?`,
				`DELETE FROM user_entities WHERE user_id = ?`,
			} {
				if _, err := tx.ExecContext(ctx, stmt, target.UserID); err != nil {
					return result, err
				}
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return result, err
	}

	// 缩略图缓存随已删下载 ID 清理（无论是否删除物理文件）。
	thumbDir := s.ThumbnailDir()
	for _, id := range plan.DownloadIDs {
		_ = os.Remove(filepath.Join(thumbDir, fmt.Sprintf("%d.jpg", id)))
	}
	if opts.DeleteFiles {
		result.SkippedFiles += downloadResult.SkippedFiles
		localCandidates := append([]string{}, safeToRemove...)
		for _, asset := range removedAssets {
			if !asset.Remote && asset.LocalPath != "" {
				localCandidates = append(localCandidates, asset.LocalPath)
			}
		}
		deleted, reclaimed, skipped := s.deleteUserCleanupLocalFiles(ctx, localCandidates)
		result.DeletedLocalFiles += deleted
		result.ReclaimedBytes += reclaimed
		result.SkippedFiles += skipped

		orphanPaths := make([]string, 0, len(plan.Orphans))
		for _, orphan := range plan.Orphans {
			orphanPaths = append(orphanPaths, orphan.Path)
		}
		orphanDeleted, orphanBytes, orphanSkipped := s.removeUserCleanupOrphanFiles(ctx, orphanPaths)
		result.DeletedOrphanFiles += orphanDeleted
		result.ReclaimedBytes += orphanBytes
		result.SkippedFiles += orphanSkipped

		remoteAssets := make([]userCleanupRemoteAsset, 0)
		for _, asset := range removedAssets {
			if asset.Remote {
				remoteAssets = append(remoteAssets, userCleanupRemoteAsset{Asset: asset.Asset, Target: asset.Target, Key: asset.Asset.Key})
			}
		}
		remoteDeleted, remoteFailed, remoteBytes := removeUserCleanupRemoteAssets(ctx, remoteAssets)
		result.DeletedRemoteAssets += remoteDeleted
		result.FailedRemoteAssets += remoteFailed
		result.ReclaimedBytes += remoteBytes

		result.RemovedEmptyDirs = pruneUserCleanupEmptyDirs(target.AbsDirs, s.trustedCleanupRoots(ctx))
	}
	s.invalidateTweetAuthorsCache()
	s.invalidateTweetSummaryCache()
	s.invalidateLibraryDownloadsCache()
	return result, nil
}

type cleanupRootHandle struct {
	root     *os.Root
	resolved string
}

func openCleanupRootHandles(roots []string) map[string]*cleanupRootHandle {
	handles := map[string]*cleanupRootHandle{}
	for _, root := range roots {
		root = filepath.Clean(root)
		if _, exists := handles[root]; exists {
			continue
		}
		rootHandle, err := os.OpenRoot(root)
		if err != nil {
			continue
		}
		resolved, err := filepath.EvalSymlinks(root)
		if err != nil {
			rootHandle.Close()
			continue
		}
		handles[root] = &cleanupRootHandle{root: rootHandle, resolved: resolved}
	}
	return handles
}

func closeCleanupRootHandles(handles map[string]*cleanupRootHandle) {
	for _, handle := range handles {
		if handle != nil && handle.root != nil {
			_ = handle.root.Close()
		}
	}
}

func findCleanupRootForPath(cleanPath string, roots []string) (string, string, bool) {
	bestRoot := ""
	bestRel := ""
	for _, root := range roots {
		cleanRoot := filepath.Clean(root)
		rel, err := filepath.Rel(cleanRoot, cleanPath)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			continue
		}
		if len(cleanRoot) > len(bestRoot) {
			bestRoot = cleanRoot
			bestRel = rel
		}
	}
	return bestRoot, bestRel, bestRoot != ""
}

func regularFileSizeWithinRoot(handle *cleanupRootHandle, rel string) (int64, bool) {
	info, err := handle.root.Lstat(rel)
	if err != nil || !info.Mode().IsRegular() {
		return 0, false
	}
	return info.Size(), true
}

func (s *Store) deleteUserCleanupLocalFiles(ctx context.Context, paths []string) (deleted int, reclaimed int64, skipped int) {
	cleaned := cleanupHiddenPathValues(paths)
	if len(cleaned) == 0 {
		return 0, 0, 0
	}
	roots := s.trustedCleanupRoots(ctx)
	handles := openCleanupRootHandles(roots)
	defer closeCleanupRootHandles(handles)
	documents, err := loadStorageDocumentsWith(ctx, s.reader())
	if err != nil {
		documents = map[int64]config.StorageDocument{}
	}
	for _, p := range cleaned {
		rootPath, rel, ok := findCleanupRootForPath(p, roots)
		if !ok {
			skipped++
			continue
		}
		handle := handles[rootPath]
		if handle == nil {
			skipped++
			continue
		}
		info, err := handle.root.Lstat(rel)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			skipped++
			continue
		}
		resolved, err := filepath.EvalSymlinks(p)
		if err != nil || resolved != filepath.Join(handle.resolved, rel) {
			skipped++
			continue
		}
		referenced, err := pathStillReferencedWith(ctx, s.reader(), documents, p)
		if err != nil || referenced {
			skipped++
			continue
		}
		if err := handle.root.Remove(rel); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				skipped++
			}
			continue
		}
		deleted++
		reclaimed += info.Size()
		if size, ok := regularFileSizeWithinRoot(handle, rel+".json"); ok {
			if handle.root.Remove(rel+".json") == nil {
				reclaimed += size
			}
		}
		if size, ok := regularFileSizeWithinRoot(handle, rel+videoPosterSuffix); ok {
			if handle.root.Remove(rel+videoPosterSuffix) == nil {
				reclaimed += size
			}
		}
	}
	return deleted, reclaimed, skipped
}

func (s *Store) removeUserCleanupOrphanFiles(ctx context.Context, paths []string) (deleted int, reclaimed int64, skipped int) {
	cleaned := cleanupHiddenPathValues(paths)
	if len(cleaned) == 0 {
		return 0, 0, 0
	}
	roots := s.trustedCleanupRoots(ctx)
	handles := openCleanupRootHandles(roots)
	defer closeCleanupRootHandles(handles)
	for start := 0; start < len(cleaned); start += 200 {
		chunk := cleaned[start:min(start+200, len(cleaned))]
		tx, err := s.db.BeginTxx(ctx, nil)
		if err != nil {
			skipped += len(chunk)
			continue
		}
		documents, err := loadStorageDocumentsWith(ctx, tx)
		if err != nil {
			tx.Rollback()
			skipped += len(chunk)
			continue
		}
		for _, p := range chunk {
			rootPath, rel, ok := findCleanupRootForPath(p, roots)
			if !ok {
				skipped++
				continue
			}
			handle := handles[rootPath]
			if handle == nil {
				skipped++
				continue
			}
			info, err := handle.root.Lstat(rel)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil || !info.Mode().IsRegular() {
				skipped++
				continue
			}
			resolved, err := filepath.EvalSymlinks(p)
			if err != nil || resolved != filepath.Join(handle.resolved, rel) {
				skipped++
				continue
			}
			referenced, err := pathStillReferencedWith(ctx, tx, documents, p)
			if err != nil || referenced {
				skipped++
				continue
			}
			if err := handle.root.Remove(rel); err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					skipped++
				}
				continue
			}
			deleted++
			reclaimed += info.Size()
			if size, ok := regularFileSizeWithinRoot(handle, rel+".json"); ok {
				if handle.root.Remove(rel+".json") == nil {
					reclaimed += size
				}
			}
			if size, ok := regularFileSizeWithinRoot(handle, rel+videoPosterSuffix); ok {
				if handle.root.Remove(rel+videoPosterSuffix) == nil {
					reclaimed += size
				}
			}
		}
		if err := tx.Commit(); err != nil {
			skipped += len(chunk)
		}
	}
	return deleted, reclaimed, skipped
}

func removeUserCleanupRemoteAssets(ctx context.Context, assets []userCleanupRemoteAsset) (deleted int, failed int, reclaimed int64) {
	if len(assets) == 0 {
		return 0, 0, 0
	}
	workers := min(8, len(assets))
	jobs := make(chan userCleanupRemoteAsset)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for item := range jobs {
				if err := filestore.RemoveAsset(ctx, item.Target, item.Key); err != nil {
					log.Printf("user cleanup: remove remote asset %s/%s: %v", item.Target.ID, item.Key, err)
					mu.Lock()
					failed++
					mu.Unlock()
					continue
				}
				mu.Lock()
				deleted++
				reclaimed += item.Asset.Size
				mu.Unlock()
			}
		}()
	}
	for _, item := range assets {
		jobs <- item
	}
	close(jobs)
	wg.Wait()
	return deleted, failed, reclaimed
}

func pruneUserCleanupEmptyDirs(dirs []string, roots []string) (removed int) {
	if len(dirs) == 0 || len(roots) == 0 {
		return 0
	}
	handles := openCleanupRootHandles(roots)
	defer closeCleanupRootHandles(handles)
	forbidden := map[string]bool{"image": true, "video": true, "users": true}
	for _, rawDir := range dirs {
		cleanDir := filepath.Clean(rawDir)
		rootPath, rel, ok := findCleanupRootForPath(cleanDir, roots)
		if !ok || rel == "." {
			continue
		}
		if strings.Contains(rel, string(filepath.Separator)) == false && forbidden[strings.ToLower(rel)] {
			continue
		}
		handle := handles[rootPath]
		if handle == nil {
			continue
		}
		info, err := os.Lstat(cleanDir)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		subdirs := []string{cleanDir}
		_ = filepath.WalkDir(cleanDir, func(p string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil || !entry.IsDir() {
				return nil
			}
			cleanP := filepath.Clean(p)
			if cleanP != cleanDir {
				subdirs = append(subdirs, cleanP)
			}
			return nil
		})
		sort.Slice(subdirs, func(i, j int) bool {
			return len(subdirs[i]) > len(subdirs[j])
		})
		for _, sub := range subdirs {
			subRel, err := filepath.Rel(rootPath, sub)
			if err != nil || subRel == "." || strings.HasPrefix(subRel, "..") {
				continue
			}
			if subRel == rel || strings.HasPrefix(subRel, rel+string(filepath.Separator)) {
				if handle.root.Remove(subRel) == nil {
					removed++
				}
			}
		}
	}
	return removed
}
