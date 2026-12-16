package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/storage"
	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

type memberCheckpoint struct {
	Users       []xapi.User `json:"users"`
	Cursor      string      `json:"cursor"`
	ViewerKey   string      `json:"viewerKey"`
	SeenCursors []string    `json:"seenCursors"`
	Complete    bool        `json:"complete"`
	// EmptyPages 记录连续没有有效用户的页数，持久化后分段恢复仍能累计。
	EmptyPages int `json:"emptyPages,omitempty"`
}

// memberPageDelay 是成员分页之间的间隔，测试中可置零。
var memberPageDelay = xapi.PaginationPageDelay

// memberCheckpointFlushInterval 控制成员翻页期间检查点落盘频率（每 N 页一次，
// 终态/让出/出错/取消时必刷），避免每页重复序列化整份成员列表导致 O(P²) 写放大。
const memberCheckpointFlushInterval = 10

func (m *Manager) collectArchiveMembers(ctx, saveCtx context.Context, job storage.Job, fetch func(string, string) (xapi.UserPage, error)) ([]xapi.User, error) {
	return m.collectArchiveMembersWithRecheck(ctx, saveCtx, job, nil, fetch)
}

func (m *Manager) collectArchiveMembersWithRecheck(ctx, saveCtx context.Context, job storage.Job, recheck func(context.Context) bool, fetch func(string, string) (xapi.UserPage, error)) ([]xapi.User, error) {
	cp, _, err := m.loadArchiveCheckpointProgress(saveCtx, job.ID)
	if err != nil {
		return nil, err
	}
	if cp.Members == nil {
		cp.Members = &memberCheckpoint{}
	}
	state := cp.Members
	seenUsers, seenCursors := map[string]bool{}, map[string]bool{}
	for _, user := range state.Users {
		seenUsers[user.ID] = true
	}
	for _, cursor := range state.SeenCursors {
		seenCursors[cursor] = true
	}
	started := time.Now()
	startCursor := state.Cursor
	retriedStaleCursor := false
	unsavedPages := 0
	savedUsers := len(state.Users)
	flushCheckpoint := func() error {
		// 只写进度部分：任务表可能已单独持久化，不能把整张表塞回进度 payload。
		payload, marshalErr := json.Marshal(cp.progress())
		if marshalErr != nil {
			return marshalErr
		}
		if saveErr := m.store.SaveJobCheckpoint(saveCtx, job.ID, payload); saveErr != nil {
			return saveErr
		}
		unsavedPages = 0
		if len(state.Users) > savedUsers {
			savedUsers = len(state.Users)
			m.markProgress(job.ID)
		}
		return nil
	}
	for fetched := 0; !state.Complete; fetched++ {
		if fetched > 0 && memberPageDelay > 0 {
			select {
			case <-ctx.Done():
				if unsavedPages > 0 {
					_ = flushCheckpoint()
				}
				return nil, ctx.Err()
			case <-time.After(memberPageDelay):
			}
		}
		if err := ctx.Err(); err != nil {
			if unsavedPages > 0 {
				_ = flushCheckpoint()
			}
			return nil, err
		}
		if len(state.SeenCursors) >= 1000 {
			if unsavedPages > 0 {
				_ = flushCheckpoint()
			}
			return nil, fmt.Errorf("成员列表超过安全页数上限")
		}
		page, err := fetch(state.Cursor, state.ViewerKey)
		if err != nil {
			// 仅当带着持久化游标续跑且首页请求即失效时才重置游标，
			// 避免全新扫描或已成功翻页后因瞬时错误被清空回第 0 页。
			staleCursor := fetched == 0 && startCursor != "" && !retriedStaleCursor &&
				(xapi.IsInvalidTimelineCursor(err) || (recheck != nil && xapi.IsUnauthorized(err) && recheck(ctx)))
			if staleCursor {
				retriedStaleCursor = true
				startCursor = ""
				state.Cursor = ""
				state.ViewerKey = ""
				state.SeenCursors = nil
				state.EmptyPages = 0
				seenCursors = map[string]bool{}
				if saveErr := flushCheckpoint(); saveErr != nil {
					return nil, saveErr
				}
				fetched = -1
				continue
			}
			if unsavedPages > 0 {
				_ = flushCheckpoint()
			}
			return nil, err
		}
		// 服务端到末尾时会返回原样（或已见过）的 Bottom cursor。与媒体时间线一致：
		// 游标不再前进即视为正常结束，而不是让整个列表归档失败。
		stalled := page.Cursor != "" && (page.Cursor == state.Cursor || seenCursors[page.Cursor])
		before := len(state.Users)
		hasUsers := false
		for _, user := range page.Users {
			if user.ID == "" {
				continue
			}
			hasUsers = true
			if !seenUsers[user.ID] {
				state.Users = append(state.Users, user)
				seenUsers[user.ID] = true
			}
		}
		state.Cursor, state.ViewerKey = page.Cursor, page.ViewerKey
		state.Complete = page.Cursor == "" || stalled
		if stalled {
			log.Printf("jobs: 成员列表游标不再前进，视为已到末尾 (job=%d, users=%d)", job.ID, len(state.Users))
		}
		// X 翻到末尾后仍会返回不断前进的 Bottom cursor（如 "0|..."）但不再有用户；
		// 不加判断会一直翻到安全页数上限并让整个任务失败。
		if hasUsers {
			state.EmptyPages = 0
		} else if !state.Complete {
			state.EmptyPages++
			if state.EmptyPages >= xapi.MaxConsecutiveEmptyPages {
				log.Printf("jobs: 成员列表连续 %d 页没有有效用户，视为已到末尾 (job=%d, users=%d)", state.EmptyPages, job.ID, len(state.Users))
				state.Complete = true
			}
		}
		if page.Cursor != "" && !stalled {
			state.SeenCursors = append(state.SeenCursors, page.Cursor)
			seenCursors[page.Cursor] = true
		}
		unsavedPages++
		shouldYield := !state.Complete && time.Since(started) >= archiveSliceBudget
		if state.Complete || shouldYield || unsavedPages >= memberCheckpointFlushInterval {
			if err := flushCheckpoint(); err != nil {
				return nil, err
			}
		}
		// 人数随分页更新，不必等整份成员快照落盘。
		if job.Kind == storage.JobKindFollowing && !state.Complete && len(state.Users) > before {
			job.Message = fmt.Sprintf("%s已获取 %d 个关注用户", followingProgressPrefix(job), len(state.Users))
			m.save(saveCtx, job)
		}
		if shouldYield {
			return state.Users, errYieldExecution
		}
	}
	return state.Users, nil
}
