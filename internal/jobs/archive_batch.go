package jobs

import (
	"sort"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/xapi"
)

// shouldSkipArchiveUser 统一批次筛选与执行期的用户跳过规则：
// 被屏蔽/静音的用户跳过；但当账号为私密且配置了主账号时，列表成员里的
// Blocking/Muting 可能来自小号视角，需保留到执行期由主账号刷新真实关系后再决定。
func shouldSkipArchiveUser(user xapi.User, hasPrimary bool) bool {
	return (user.Blocking || user.Muting) && !(user.Protected && hasPrimary)
}

// selectArchiveBatchWithPrimary 按“最久未做全文归档”优先挑选最多 limit 个用户。
// 没有 tweet_sync 行的用户视为从未归档，排在最前；时间相同保持入参顺序。
// limit <= 0 表示不限制数量，仍执行去重、跳过筛选与排序（空输入直接返回 nil）。
func selectArchiveBatchWithPrimary(users []xapi.User, syncedAt map[string]time.Time, limit int, hasPrimary bool) []xapi.User {
	if len(users) == 0 {
		return nil
	}
	type rankedUser struct {
		user     xapi.User
		syncedAt time.Time
		missing  bool
	}
	ranked := make([]rankedUser, 0, len(users))
	seen := make(map[string]struct{}, len(users))
	for _, user := range users {
		if user.ID == "" || shouldSkipArchiveUser(user, hasPrimary) {
			continue
		}
		if _, ok := seen[user.ID]; ok {
			continue
		}
		seen[user.ID] = struct{}{}
		ts, ok := syncedAt[user.ID]
		ranked = append(ranked, rankedUser{
			user:     user,
			syncedAt: ts,
			missing:  !ok || ts.IsZero(),
		})
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].missing != ranked[j].missing {
			return ranked[i].missing
		}
		if ranked[i].missing {
			return false
		}
		return ranked[i].syncedAt.Before(ranked[j].syncedAt)
	})
	if limit > 0 && len(ranked) > limit {
		ranked = ranked[:limit]
	}
	out := make([]xapi.User, len(ranked))
	for i, item := range ranked {
		out[i] = item.user
	}
	return out
}
