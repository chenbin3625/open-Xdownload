# xscrape：twscrape 风格账号池移植设计

本文件是各模块并行开发的契约。改动契约前先改这里。

## 目标与范围

- 用 twscrape 的模型替换 `internal/xclient` 底层：SQLite 账号表、持久化的按 queue 限流锁、`x-client-transaction-id`、queryId 自动发现、账号管理页。
- 账号只通过导入 Cookie 添加。**不做用户名密码登录。**
- jobs/httpapi 只依赖 `xapi.Source` 接口；`OPEN_XDOWNLOAD_SCRAPER=legacy|xscrape` 切换实现，**默认 `xscrape`**，显式设置 `legacy` 才退回旧实现。
- 不做：密码登录、TLS 指纹伪装、SearchTimeline。

## 包结构

```
internal/xapi       共享类型、错误、端点定义、纯解析与分页逻辑（不关心账号怎么选）
internal/xscrape    新实现：账号池、请求层、queryId、各接口
internal/xscrape/xtid  x-client-transaction-id 生成器
internal/xclient    旧实现：过渡期保留，凭据改从 x_accounts 读
internal/storage    x_accounts 表与查询
```

依赖方向：`xapi` 只依赖 `parser`/`config`/`httpx`；`xclient`、`xscrape` 依赖 `xapi`；`storage` 不依赖任何 x* 包；`jobs`/`httpapi` 依赖 `xapi` 和两个实现的构造函数。

## 兼容性硬约束

- `User`、`List`、`UserPage`、`TweetTimelinePage`、`UserMediaTimelinePage`、`MediaFetchStats` 的字段名不变：jobs 检查点按 JSON 持久化了它们。
- 成员分页的 `viewerKey` 继续是 `hex(sha256(auth_token))`，已保存的检查点要能续跑。
- 错误分类函数（`IsUnauthorized`、`IsAllClientsRateLimited`、`RateLimitRetryAt`、`IsInvalidTimelineCursor`、`ErrQueryIDStale`、`RateLimitedError`、`WithYieldToScheduler`）语义不变，移到 `xapi`，`xclient` 里保留同名别名。

## 账号表（storage）

```sql
CREATE TABLE IF NOT EXISTS x_accounts (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  screen_name TEXT NOT NULL DEFAULT '',
  auth_token TEXT NOT NULL UNIQUE,
  ct0 TEXT NOT NULL,
  extra_cookies TEXT NOT NULL DEFAULT '',   -- JSON 对象 {name: value}，不含 auth_token/ct0
  user_agent TEXT NOT NULL DEFAULT '',      -- 空 = 全局默认
  proxy TEXT NOT NULL DEFAULT '',           -- 空 = 全局 ProxyURL
  is_primary INTEGER NOT NULL DEFAULT 0,    -- 至多一条为 1
  source TEXT NOT NULL DEFAULT 'db',        -- 'db' | 'env'
  active INTEGER NOT NULL DEFAULT 1,
  error_msg TEXT NOT NULL DEFAULT '',
  last_used DATETIME,
  verified_at DATETIME,
  created_at DATETIME NOT NULL,
  updated_at DATETIME NOT NULL
);
CREATE TABLE IF NOT EXISTS x_account_locks (
  account_id INTEGER NOT NULL REFERENCES x_accounts(id) ON DELETE CASCADE,
  queue TEXT NOT NULL,          -- GraphQL operation 名；'*' 表示账号级冷却
  until DATETIME NOT NULL,
  reason TEXT NOT NULL DEFAULT '',
  PRIMARY KEY(account_id, queue)
);
CREATE TABLE IF NOT EXISTS x_account_stats (
  account_id INTEGER NOT NULL REFERENCES x_accounts(id) ON DELETE CASCADE,
  queue TEXT NOT NULL,
  day TEXT NOT NULL,            -- UTC 'YYYY-MM-DD'
  requests INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY(account_id, queue, day)
);
CREATE INDEX IF NOT EXISTS idx_x_account_stats_account_day ON x_account_stats(account_id, day);
```

只持久化**限流和冷却锁**。"正在使用"的租约放在内存里（沿用每账号单槽 + 3 秒间隔），否则两个并发任务撞同一 queue 时第二个会被当成限流、交还调度器 15 分钟。

### 一次性迁移

`runMigrationOnce("migrate_cookies_to_x_accounts")`：把 `app_config` 的 `auth_token`/`csrf_token` 写成 `is_primary=1` 账号，`additional_cookies` 用 `config.ParseCookiePairs` 逐条导入；重复 auth_token 跳过。旧列保留不删（下个版本删）。

`normalize_x_account_last_used` 将旧库的 `last_used` 转成定宽 UTC 文本，供轮换窗口比较使用。

### 环境变量账号

`OPEN_XDOWNLOAD_AUTH_TOKEN` + `OPEN_XDOWNLOAD_CT0` 存在时，启动时 `UpsertEnvXAccount` 写成 `source='env'`、`is_primary=1` 的账号；UI 中只读，不能删除、不能改 Cookie。

### Store API（Go）

```go
type XAccount struct {
    ID           int64        `db:"id"`
    ScreenName   string       `db:"screen_name"`
    AuthToken    string       `db:"auth_token"`
    CSRFToken    string       `db:"ct0"`
    ExtraCookies string       `db:"extra_cookies"`
    UserAgent    string       `db:"user_agent"`
    Proxy        string       `db:"proxy"`
    IsPrimary    bool         `db:"is_primary"`
    Source       string       `db:"source"`
    Active       bool         `db:"active"`
    ErrorMsg     string       `db:"error_msg"`
    LastUsed     sql.NullTime `db:"last_used"`
    VerifiedAt   sql.NullTime `db:"verified_at"`
    CreatedAt    time.Time    `db:"created_at"`
    UpdatedAt    time.Time    `db:"updated_at"`
}
type XAccountLock struct { AccountID int64; Queue, Reason string; Until time.Time }
type XAccountStat struct { AccountID int64; Queue, Day string; Requests int64 }
type XAccountPatch struct {
    Active    *bool
    IsPrimary *bool   // true 时清掉其他账号的 primary
    UserAgent *string
    Proxy     *string
    AuthToken, CSRFToken *string // env 账号拒绝
    ExtraCookies *string
}

ListXAccounts(ctx) ([]XAccount, error)                 // primary 在前，然后按 id
GetXAccount(ctx, id) (XAccount, error)                 // 不存在 -> ErrNotFound
CreateXAccount(ctx, XAccount) (XAccount, error)        // 重复 auth_token -> ErrValidation；首个账号自动 primary
UpdateXAccount(ctx, id, XAccountPatch) (XAccount, error)
DeleteXAccount(ctx, id) error                          // env 账号 -> ErrValidation；删 primary 后把最小 id 的 active 账号设为 primary
UpsertEnvXAccount(ctx, authToken, ct0 string) error
// PickXAccount 原子选出 active、未被排除且 queue 与 '*' 都没有生效锁的账号并记录使用时间。
// 空闲账号优先，窗口外比较 UTC 今日与昨日的成功请求量，之后按 last_used 和 ID 轮换。
PickXAccount(ctx, queue string, exclude []int64, now time.Time, opts XAccountPickOptions) (acc XAccount, ok bool, err error)
// EarliestXAccountUnlock：在 active、不在 exclude 的账号里，queue 或 '*' 锁最早的解锁时间。
EarliestXAccountUnlock(ctx, queue string, exclude []int64, now time.Time) (time.Time, bool, error)
LockXAccount(ctx, id int64, queue string, until time.Time, reason string) error   // 已有锁取更晚者
UnlockXAccount(ctx, id int64, queue string) error      // queue == "" 解除全部
DeactivateXAccount(ctx, id int64, msg string) error
ActivateXAccount(ctx, id int64) error                  // 清 error_msg
MarkXAccountVerified(ctx, id int64, screenName string, at time.Time) error
SetXAccountError(ctx, id int64, msg string) error      // 只记录，不停用
IncrementXAccountStat(ctx, id int64, queue string, at time.Time) error
ListXAccountLocks(ctx, now time.Time) ([]XAccountLock, error)   // 只返回未过期
ListXAccountStats(ctx, day string) ([]XAccountStat, error)
PurgeExpiredXAccountLocks(ctx, now time.Time) error
```

池化请求的轮换窗口是每账号最小请求间隔 3 秒乘以本轮活跃且未排除的账号数。队列或全局冷却锁继续控制账号何时可用，全部候选有锁时按最早解锁时间恢复任务。

## Cookie 输入解析（config）

`config.ParseCookieInput(text string) ([]CookieInput, []CookieInputIssue)`

```go
type CookieInput struct { AuthToken, CSRFToken string; Extra map[string]string }
type CookieInputIssue struct { Index int; Reason string }
```

接受：
1. 浏览器 Cookie 请求头字符串 `a=b; auth_token=..; ct0=..`（一行一个账号）
2. 两个裸值 `auth_token ct0` / `auth_token,ct0`（兼容旧备用 Cookie 格式，走 `ParseCookiePairs`）
3. JSON 对象 `{"auth_token":"..","ct0":"..",...}` 或其数组
4. 浏览器扩展导出 `[{"name":"auth_token","value":".."},...]`（一个数组 = 一个账号）

缺 auth_token 或 ct0 的条目进 issues。Extra 里丢掉 auth_token/ct0，只保留 `[A-Za-z0-9_\-.]+` 的名字和不含 `;`、换行的值。

## 共享接口（xapi）

```go
type Requester interface {
    GraphQL(ctx context.Context, path string, values url.Values) ([]byte, error)
}
```

纯解析与分页函数接受 `Requester`。选账号相关的部分（主账号、viewer 绑定、年龄限制换号）由各实现自己处理。

`xapi.Source` 是 jobs/httpapi 唯一依赖的接口。方法集由 xapi 抽取时按 jobs/httpapi 的实际调用确定，并在本文件下方"Source 方法集"一节登记。

## xtid

```go
package xtid
func New(client *http.Client, baseURL, userAgent string) *Generator
func (g *Generator) Generate(ctx context.Context, method, path string) (string, error) // 懒初始化，TTL 1 小时
func (g *Generator) Invalidate()                                                       // 下次 Generate 重新抓取
```

`path` 是不带 query 的 URL path（如 `/i/api/graphql/xxx/UserMedia`），与 Python 版一致。

## HTTP API（/api/x-accounts）

都要求登录（沿用 `requireLogin`）。错误统一 `{"error": "..."}`。

```
GET    /api/x-accounts                 -> {scraper: "legacy"|"xscrape", accounts: XAccountView[]}
POST   /api/x-accounts                 {cookie, userAgent?, proxy?, isPrimary?} -> 201 XAccountView
POST   /api/x-accounts/import          {text} -> {created: XAccountView[], issues: [{index, reason}]}
PATCH  /api/x-accounts/{id}            {active?, isPrimary?, userAgent?, proxy?, cookie?} -> XAccountView
DELETE /api/x-accounts/{id}            -> 204
POST   /api/x-accounts/{id}/check      -> {ok, screenName?, error?, account: XAccountView}
POST   /api/x-accounts/{id}/unlock     -> XAccountView   （清除全部锁）
POST   /api/x-accounts/check-all       -> {results: [{id, ok, screenName?, error?}], accounts: XAccountView[]}
```

```ts
interface XAccountView {
  id: number;
  screenName: string;
  authToken: string;      // 打码："abcd…wxyz"
  csrfToken: string;      // 打码
  hasExtraCookies: boolean;
  userAgent: string;
  proxy: string;          // 打码掉 userinfo
  isPrimary: boolean;
  source: "db" | "env";
  active: boolean;
  errorMsg: string;
  lastUsed: string | null;    // RFC3339
  verifiedAt: string | null;
  createdAt: string;
  locks: { queue: string; until: string; reason: string }[];
  requestsToday: number;
  requestsByQueue: { queue: string; requests: number }[];
}
```

检测（check）用注入的 `xapi.HomeProber` 临时探测，不影响生产池：成功 -> `MarkXAccountVerified` + `ActivateXAccount` + 解除 `*` 锁；确认失效（`Unauthorized`）-> `DeactivateXAccount`；其他错误 -> `SetXAccountError`，不停用。探测端点见文末「2026-11-13 修订」。

`/api/config` 不再接受 `authToken`/`csrfToken`/`additionalCookies` 的写入（读取时也不再返回）；`/api/auth/check` 和"是否已配置 Cookie"改为看 x_accounts 是否有 active 账号。

## 错误处置（xscrape）

| 响应 | 处置 |
|---|---|
| 429 / API 88 | `LockXAccount(queue, x-rate-limit-reset)`，换号 |
| 401 | `/home` 确认失效 -> `DeactivateXAccount`；无法确认 -> 锁 `*` 5 分钟 |
| API 32/64/89/215/326 | `DeactivateXAccount` |
| 403 WAF 挑战页 | 锁 `*` 60 秒，换号 |
| 403 非 WAF | 锁 `*` 5 分钟 |
| 404 | `xtid.Invalidate()` + 重新发现 queryId，重试一次；仍 404 -> `ErrQueryIDStale` |

全部账号被锁：调度器上下文立即返回 `RateLimitedError{RetryAt: EarliestXAccountUnlock}`；否则最多等 `15m10s`。

## 账号管理 HTTP 层与 /home 探测（httpapi）

httpapi 不直接依赖 xscrape/xclient 的内部类型。账号检测通过一个探测函数注入：

```go
package xapi

// HomeProbeResult 是一次 /home 登录校验的结果。
type HomeProbeResult struct {
    ScreenName   string // 成功时为当前登录账号
    Unauthorized bool   // /home 明确返回 401：Cookie 确认失效
    Err          error  // 其他失败（网络、WAF、限流、页面改版）：不能证明失效
}

// AccountCredentials 是一次探测所需的凭据；Proxy 为空时使用全局代理。
type AccountCredentials struct {
    AuthToken, CSRFToken string
    ExtraCookies         map[string]string
    UserAgent, Proxy     string
}

type HomeProber func(ctx context.Context, creds AccountCredentials) HomeProbeResult
```

`Server.SetHomeProber(xapi.HomeProber)` 用于注入探测函数，由 `cmd/server` 负责接线；测试注入假函数。探测结果对应的存储操作见上面的「检测」说明。check-all 并发上限为 4，单个账号超时 20 秒。

`GET /api/x-accounts` 里的 `scraper` 字段取自 `jobs.ScraperMode()`，返回 `"legacy"` 或 `"xscrape"`，由环境变量 `OPEN_XDOWNLOAD_SCRAPER` 决定，默认 `xscrape`。

改动账号的接口（POST/PATCH/DELETE/unlock，以及确认失效的 check）成功后，要调用 `manager.InvalidateXSource()`，让正在缓存的 Source 下次使用前重建或刷新。

代理字段用 `config.RestoreURLUserinfo(submitted, stored)` 还原打码值，用法与全局 ProxyURL 一致。前端编辑时会把打码后的代理原样带回来。

## Source 方法集

```go
type Source interface {
    GetUserByInput(ctx context.Context, input string) (User, error)
    GetListByID(ctx context.Context, id string) (List, error)
    GetUserByIDAsPrimary(ctx context.Context, id string) (User, error)
    FollowUserAsPrimary(ctx context.Context, user User) error
    FetchTweet(ctx context.Context, id string, options parser.ParseOptions) (parser.TweetData, error)
    WalkUserMedia(ctx context.Context, user User, options UserMediaTimelineOptions, save func(UserMediaTimelinePage) error) (MediaFetchStats, error)
    WalkUserTweets(ctx context.Context, user User, options TweetTimelineOptions, save func(TweetTimelinePage) error) error
    GetListMembersPage(ctx context.Context, list List, cursor, viewerKey string) (UserPage, error)
    GetFollowingPage(ctx context.Context, user User, cursor, viewerKey string) (UserPage, error)
    RecheckDisabledClients(ctx context.Context) bool
    CheckAll(ctx context.Context) PoolDiagnostics
    Diagnostics() PoolDiagnostics
    HasPrimary() bool
}
```

语义：

- `GetUserByInput`：按数字 ID 或 `@screen_name` 查询用户（对应 `UserByRestId` / `UserByScreenName`）。
- `GetListByID`：查询列表元信息；返回值的 `ViewerKey` 是读取该列表的账号 `hex(sha256(auth_token))`，供成员分页绑定视角。
- `GetUserByIDAsPrimary`：用主账号查询用户，受保护账号的 `following`/`muting` 等关系字段必须由主账号视角读取。
- `FollowUserAsPrimary`：用主账号关注用户，不经过账号轮换。
- `FetchTweet`：由账号池选中的账号抓取单条推文，受账号池限流与轮换约束；未配置 Cookie 时 legacy 仍以 guest/public 身份请求（无池可选的回退）。
- `WalkUserMedia`：交替逐页抓取新 x-web 个人页图片/视频时间线（`UserPhotoTimeline` + `UserVideoTimeline`），每页解析/早停后回调 `save`，由调用方持久化包含两条时间线进度的合并游标。
- `WalkUserTweets`：逐页抓取全文时间线（独立 operation 与游标，不复用媒体时间线水位线）。
- `GetListMembersPage`：抓取列表成员一页；`viewerKey` 非空时固定使用该账号，保证私有列表视角一致。
- `GetFollowingPage`：抓取关注列表一页；受保护用户固定使用主账号视角。
- `RecheckDisabledClients`：立即对被禁用的 Cookie 做 `/home` 校验，返回此后是否至少有一个可用账号。
- `CheckAll`：并发校验全部账号并返回诊断快照（会 disable 失效账号）。
- `Diagnostics`：只读返回当前账号池诊断快照，不发起校验请求。
- `HasPrimary`：报告是否存在主账号，替代调用方直接访问 `Primary()`。

legacy 实现（`xclient.Pool`）直接实现该接口；其工厂 `xclient.NewSource` 在凭据缺失时返回一个仅支持 `FetchTweet` 的 source，其余方法返回与 `xclient.NewPool` 相同的错误。

## legacy 与 xscrape 的行为差异

两套实现共用 `xapi` 的解析、分页与错误分类，账号来源也相同（`x_accounts`），但状态存放位置不同：

| 维度 | legacy（`xclient`） | xscrape |
|---|---|---|
| 每账号 3 秒请求间隔 | 有（`request_limit.go`，按 `sha256(auth_token)` 跨池重建共享） | 有（`slots.go`，Engine 内共享） |
| 同账号并发 | 内存单槽串行 | 内存单槽串行 |
| 进程级节流 | 有（`httpx.WaitXRequest`） | 有（同一入口） |
| 限流/冷却锁 | 只在内存，重启或多实例不共享 | 持久化在 `x_account_locks`，跨重启生效 |
| 请求统计 | 无 | `x_account_stats`，按 UTC 天 + queue |
| 账号禁用状态 | 只在内存，重启后恢复 | 写回 `x_accounts.active`/`error_msg` |
| 账号读取时机 | 池在构建时固化，账号变化依赖 `InvalidateXSource` 重建 | 每次选号都重读 `x_accounts`，直接改库的热变更也能生效 |
| 401 确认 | `/home` 自检 | `account/multi/list.json` 探测（见 2026-11-13 修订） |
| queryId | 内置表 | 环境变量 > 发现 > 内置表，404 时刷新 |
| `x-client-transaction-id` | 无 | 有（`xtid`） |

"正在使用"的租约两边都只在内存里：多进程共用一个库时，同一账号仍可能被两个进程同时使用（设计上按单进程部署）。

## 2026-11-13 修订（实现前核对 x.com 现状）

- **账号校验探测改用 `GET /i/api/1.1/account/multi/list.json`。** X 现在对失效 Cookie 的 `/home` 返回 307 跳回首页并清掉 `auth_token`，不再返回 401，无法据此确认失效。2026-11-14 用真实 Cookie 实测：
  - `account/settings.json` 和 `account/verify_credentials.json`（x.com 与 api.x.com）即使 Cookie 有效也返回 404 + 错误码 34，不能用。
  - `multi/list.json`：有效 Cookie 返回 200 `{"users":[{"user_id","screen_name","name","is_auth_valid","is_suspended","is_protected",...}]}`；失效 Cookie 返回 401 + 错误码 32；ct0 与 auth_token 不匹配返回 403 `{"code":353,...}`（顶层对象，不是 errors 数组）。
  - 判定：200 时取 `is_auth_valid=true` 的条目（优先 `user_id` 与 `twid` Cookie 一致的那条），`is_suspended=true` 视为确认失效；401、错误码 32/64/89/215/326、403+353 视为确认失效；其余无法判断。
  - `xapi.HomeProber` 保留原名，判定规则写在 `internal/xapi/probe.go`。legacy 的 `/home` 自检不在本次范围内改动。
- **请求中遇到 HTTP 401 的处置顺序**：先用探测确认（2 分钟内确认过有效的账号不重复探测）。探测成功说明是目标/接口级 401，原样返回 `HTTPError`（`IsUnauthorized` 为真）；确认失效则 `DeactivateXAccount` 并换号；无法判断则锁 `*` 5 分钟并换号。错误码 32/64/89/215/326 出现在非 401 响应里时直接停用。
- **queryId 自动发现适配新 x-web（2026-12-25 更新）。** 未登录首页是 x-web（Vite + Relay persisted query），入口脚本通过 `modulepreload` 与相对 import 加载 `startup-*` 和路由 chunk；个人页（`/x`）HTML 内嵌该路由所需 chunk 清单。发现逻辑现在会跟随模块引用抓取脚本，解析旧格式 `queryId`/`operationName` 与新 Relay 格式 `params:{id:\`...\`,metadata:{},name:\`...\`}`，且新格式只允许已确认变量/响应契约一致的 `UserOriginalsTimeline` 覆盖内置表（避免同名新操作 `UserByScreenName`/`UserTweets` 覆盖 responsive-web 契约）。发现失败时使用内置表。优先级：环境变量覆盖 > 发现结果 > 内置表。
- **环境变量账号用 `Store.SyncEnvXAccounts` 同步**：`OPEN_XDOWNLOAD_AUTH_TOKEN`/`OPEN_XDOWNLOAD_CT0` 是主账号，`OPEN_XDOWNLOAD_ADDITIONAL_COOKIES` 按 `config.ParseCookiePairs` 逐条导入为非主账号。不再出现在环境变量里的 env 账号会被删除；同一组 Cookie 重启时保留 active/error_msg，换了 ct0 才重新启用。
- **爬虫开关**由 `jobs.ScraperMode()` 解析（`jobs.EnvScraper`、`jobs.ScraperLegacy`、`jobs.ScraperXScrape`）：未设置或空值用 `xscrape`，只有显式 `legacy`（大小写不敏感）才退回旧实现；其他未识别的值按默认 `xscrape` 处理并告警一次。
- **legacy 账号池从 x_accounts 构建**：只使用 active=1 的账号，主账号（is_primary=1 且 active）排第一位。主账号停用或不存在时 legacy 池没有主账号（`HasPrimary()` 为 false，主账号专用操作返回错误），不会把备用账号当主账号用。账号级 proxy、user_agent、extra_cookies 在 legacy 里同样生效。没有任何 active 账号时退回 guest 推文抓取，且不再读取已废弃的 `cfg.AuthToken`。legacy 的禁用状态仍只在内存里，不写回 x_accounts。
- **账号检测的重新启用规则**：`PATCH active=false` 同时清空 error_msg；检测成功时只有被系统停用的账号（active=0 且 error_msg 非空）才重新启用，用户手动停用的账号保持停用。检测成功只解除 `*` 锁，不解除按 queue 的限流锁。
- **jobs 的 Source 缓存键只含全局代理**；账号变化统一通过 `InvalidateXSource` 触发重建。运行时不再读取 `AppConfig.AuthToken`/`CSRFToken`/`AdditionalCookies`，只有一次性迁移读取旧列。
- **`/api/config`**：GET/PUT 响应不再包含这三个字段；PUT 时空值和打码占位符静默忽略，真实值返回 400 并提示到账号池导入。
- **`/api/auth/check`** 保留为兼容接口：`configured` 表示存在 active 账号；对主账号（主账号不可用时取第一个 active 账号）做一次探测，不写库。
- **请求统计**只在请求成功时 +1（`IncrementXAccountStat`）。
- **xscrape 公共 API** 固定为 `internal/xscrape/engine.go` 里的 `Options`、`NewEngine(store, opts)`、`(*Engine).Source(ctx, cfg)`（签名与 `jobs.XSourceFactory` 一致）、`(*Engine).HomeProber()`。Engine 进程内只建一个，持有 xtid、queryId 表和每账号的内存执行槽；Source 重建时复用。cmd/server 无论哪种模式都创建 Engine，并把 `HomeProber()` 注入 httpapi；默认（xscrape）把 `engine.Source` 设为 jobs 的工厂，显式 legacy 时保留 Manager 的 xclient 工厂。
- **jobs 的 Source 工厂签名**改为 `jobs.XSourceFactory func(ctx, cfg) (xapi.Source, error)`；`Manager.XSource`、`Manager.NewXSource` 同样增加 ctx 参数。
- **`xapi.ViewerKey(authToken)`** 是 viewerKey 的唯一实现，两套实现共用。
- **没有 active 账号时，xscrape 的 FetchTweet 用 guest token 请求**（`POST {APIBaseURL}/1.1/guest/activate.json`，请求带 `x-guest-token`，loggedIn=false）。2026-11-13 实测：只带 bearer 请求 `TweetResultByRestId` 返回 403，带 guest token 返回 200。

## 2026-11-14 真实 Cookie 只读验收（xapi 层）

用户提供的账号（未写入仓库）对 x.com 的只读请求结果；请求参数由 `internal/xapi` 生成，响应交给 xapi/parser 的解析代码：

| 接口 | 结果 |
|---|---|
| UserByScreenName / UserByRestId（内置 queryId） | 200，`ParseUser` 正常 |
| UserMedia | 200，第一页 12 条媒体推文，Bottom 游标存在 |
| UserTweets | 200，`WalkUserTweets` 第一页 15 条本人推文 |
| Following | 200，第一页 50 个用户，有下一页游标 |
| ListByRestId / ListMembers（公开列表） | 200，元信息与成员正常；横幅子字段 code 214 部分错误按设计被容忍 |
| TweetResultByRestId（登录态） | 200，正文正常 |
| 不存在的列表 | 200，`data.list` 只有 `id`/`id_str`（没有 name），GetListByID 不报错 |
| legacy 未配置 Cookie 时的推文抓取 | 403（只带 bearer，没有 guest token） |

内置 queryId 目前全部有效。限流头 `x-rate-limit-limit/remaining/reset` 在 200 和 404 上都有，`reset` 为 unix 秒。

## 2026-11-14 xscrape 模式端到端验收

同一账号在 `OPEN_XDOWNLOAD_SCRAPER=xscrape` 下的完整链路（本地 `127.0.0.1:8799`、全新 data-dir、嵌入资源；凭据只在进程内使用，验收后已从库里删除）：

| 步骤 | 结果 |
|---|---|
| `POST /api/x-accounts` 导入 Cookie | 主账号入库，响应里 auth_token/ct0 打码、代理去掉 userinfo |
| `POST /api/x-accounts/{id}/check` | `ok=true`，`screenName` 正确，写 `verified_at`；探测走 `account/multi/list.json` |
| `tweet_link` 任务（`archiveMode=both`） | 完成，正文落库（tweet 20 "just setting up my twttr"） |
| `user` 任务 @jack（`archiveMode=tweets`） | `UserTweets` 连续翻页 35 次，取消前进度到 522 条推文；任务被手动取消（`canceled`），取消后的数据完整性未校验 |
| `user` 任务 @NASA（`archiveMode=media`） | 下载 80 个媒体文件后手动取消；磁盘占用是本机限制，不是代码问题 |
| 账号统计 | `requestsByQueue` 按 operation 累加（TweetResultByRestId / UserByRestId / UserByScreenName / UserMedia / UserTweets），口径是 HTTP 200 请求数；全程无锁、无 error_msg |
| queryId 发现 | 本次观察：当前未登录首页与其引用的 bundle 里没有 operation 名，日志只打一次 `首页/脚本中未发现 queryId，继续使用内置表`，全部请求用内置表成功。这只是一次观察，不是保证；发现成功时仍优先于内置表 |
| 兼容接口 `/api/auth/check` | 只探测主账号，不写库（不影响账号池状态） |

Playwright：`x-accounts.spec.ts` 12/12 通过（6 个项目 × 导入编辑检测删除 / 解锁）。`tweets.spec.ts` 与 `upgrade.spec.ts` 依赖预览库里预置的长推文与媒体，空库下必然失败，需按既有预览数据准备流程运行。

### 分模块验收（2026-11-14）

四个模块独立验收，全部通过；除下面「已知观察」外没有契约级缺陷。

| 模块 | 方法 | 结果 |
|---|---|---|
| 账号池并发与错误处置 | 假 X 上游 + 临时 SQLite + 假时钟，未打 x.com | 12 项全 PASS：LRU/exclude/queue 与 `*` 锁/过期锁；同账号并发峰值恒为 1、账号间并行；全锁时非调度器等约 15m 预算后 `RateLimitedError`（RetryAt=最早解锁），调度器 ctx 立即返回；3 秒间隔只在同账号第二次请求出现；429/API 88 锁到 reset、403 WAF 60s、非 WAF 5m、401 三分支、32/64/89/215/326 在 200/400/403 共 15 组组合全部停用、404 刷新 queryId 后重试一次返回 `ErrQueryIDStale`；统计只在 HTTP 200 且无 API 错误时 +1；锁跨 Store 重开仍生效；nil-map 回归 `-race` 通过 |
| 只读时间线 | 真实 Cookie，flock 串行，10 次 GraphQL 请求，未触发 429 | 8 个接口全 PASS：UserByScreenName / UserByRestId 结果一致、UserMedia 首页 12 条含 cursor、UserTweets 首页 15 条正文非空且 HeadID=页内最大 ID、Following 50 人、ListByRestId + ListMembers（公开列表 461 成员，首页 100 人）、TweetResultByRestId 正文/媒体/时间齐全；404 路径只刷新 queryId，不加锁、不计数；账号池前后快照完全一致 |
| 账号池 HTTP API | 真实后端 + 真实 Cookie | 11 组全 PASS：CRUD、三种 Cookie 格式导入、多行 issues 行号、primary 接替、env 账号只读、打码、代理 userinfo 脱敏与回填、检测停用与 errorMsg、check-all 并发 4、解锁、`/api/auth/check` 不写库（调用前后账号 JSON 逐字节一致） |
| 前端账号池页面 | Playwright 6 个项目 + 独立脚本复核 | `x-accounts.spec.ts` 12/12；导入 issues 行号、列表 DOM 无完整 token、编辑代理回传打码值不丢密码、启停、检测失败 toast（zh/en）、删除二次确认、解锁后 `locks=[]`；i18n zh/en 各 604 key、双向缺失 0、en 无中文残留；pageerror/console.error/4xx/5xx 均为 0；Vitest 332/332、tsc 0 |
| legacy 对照 | 真实请求 10 次认证 GraphQL/探测 + 8 次未认证发现，flock | 8 项全 PASS：四种 `OPEN_XDOWNLOAD_SCRAPER` 取值启动日志正确（当时默认 legacy、未识别回落 legacy；该验收后默认已改为 xscrape，未识别值改为按默认处理并告警一次）；legacy 模式下 `/api/auth/check` 同样走 xscrape 探测且账号行不变；legacy 工厂的 inactive 过滤/primary 排首/停用 primary 后 `HasPrimary=false`/无 active 退化为 guest；同一推文两实现逐字段一致（含 bestURL 逐字符相同）；`GetUserByInput` 结构体完全相等；不存在的推文两实现同样报「推文详情接口没有返回正文」；账号 active/error_msg/锁状态与统计只增不减 |

已知观察（均未构成失败，未在本次修改）：

- `nextAccount` 先 `PickXAccount` 再 `acquire`，只有等过执行槽才重读锁；若 Pick 后、acquire 前账号被 HTTP 层停用或加锁，会多发一次请求。窗口很窄，未复现。
- 执行槽只在内存，多进程共库时同账号可并发（设计上按单进程部署）。
- 后端错误文案是中文直出（如「X 拒绝了该账号（code 32: …）」「缺少 ct0」），en-US 界面下会显示中文。要本地化需要给后端错误码做前端映射，留到后续版本。

## 2026-11-14 归档失败修复：全文时间线末尾误判

群晖 NAS（v0.11.0，xscrape，`archiveMode=both`）上关注归档每个周期都失败，任务错误为「全文时间线游标未前进，保留进度以供重试；目标: chenbin3625」。用 NAS 上的真实 Cookie 复现后确认：

- 失效的是**每个用户全文时间线走到末尾时的结束判定**。X 到达末尾时返回 HTTP 200，`profile_with_replies_timeline_v2` 里只有 Top/Bottom 两个 cursor 条目、**0 条推文**，且 Bottom cursor 与请求里的 cursor **逐字节相同**；既没有空的 `next`，也没有 `TimelineTerminateTimeline`。
- `WalkUserTweets` 把「`next == cursor` 且未命中 StopID」当成异常返回错误。走完整条时间线的用户必然命中，于是该用户的 `tweet_sync` 停在最后 66 字节游标上、状态 `failed`，每轮归档都在同一处重试并失败；`archiveBoth` 的媒体补齐阶段也永远到不了。实测 12 条推文的 @chenbin3625 第 2 页即复现，说明与账号大小无关。
- 修复：与 `WalkUserMedia`、`GetFollowing`/`GetListMembers` 的语义对齐——游标不再前进（重复或回退到已见 cursor）即视为已到末尾，本页作为最后一页正常 `save(Complete=true)`。回归测试覆盖重复 cursor、回退 cursor、空 cursor 三种形态（`TestWalkUserTweetsEndOfTimelineRepeatingCursor`、`TestWalkUserTweetsEmptyCursorCompletes`）。
- 附带观察：NAS 上 97 个用户 `tweet_sync` 的 HTTP 401 记录是 2026-11-13 旧 Cookie 的残留，换成 11-14 的新 Cookie 后同一批用户实测 200，不属于本次缺陷；`tweet_sync` 是每用户增量状态，重跑归档会覆盖。


## 2026-12-25 接口变更修复（issue #94：连续采集失败 / UserTweets 很快触及每日上限）

- **现象**：v0.53.0 归档用户时全文时间线失败或很快消耗完每日 1000 次 `UserTweets` 额度；浏览器 Network 里个人页时间线请求是 `api.x.com/graphql/<qid>/UserOriginalsTimeline`，而代码仍请求旧 `screenName` 版 `UserTweets`（`jiF1DduqwzFSPmvRffg82g`）。guest 实测旧 operation 只返回 `profile_with_replies_timeline_v2` 空壳（无 `timeline`/instructions），新 x-web `UserOriginalsTimeline`（`JPHh5YxR8-2_Y5zRE0FHrQ`，`screenName/count/cursor/sortByMostLiked` + 16 个 `__relay_internal__pv__*` 变量，不传 `features`）返回 `data.user_result_by_screen_name.result.profile_user_originals_timeline.timeline.instructions`，限流头 250/15min（旧 UserTweets 为 50/15min）。
- **修复**：
  - `UserTweetsPath()` 改走新 x-web `UserOriginalsTimeline`（环境变量 `OPEN_XDOWNLOAD_USER_TWEETS_QUERY_ID` 仍可覆盖）；`RequestQueue` 把 `UserOriginalsTimeline` 归并回 `UserTweets`，每日限额、统计与前端展示保持不变。
  - `FullTimelineItems` 支持 `profile_user_originals_timeline` 等新 x-web 路径以及 `timeline`（无 `_v2`）路径；`ParseUser` 兼容新 x-web 无 `legacy` 的用户结构（`core/avatar/privacy/relationship_counts`，`rest_id` 缺失时从 Relay 全局 ID 解码兜底）。
  - 内置 queryId 与 `TimelineFeatures` 更新为 2026-12-23 接口文档/当前部署核对值；`TweetResultByRestId` 保留已验证可用的旧 queryId。
  - `queryId` 自动发现支持上述新 x-web 页面/模块爬取与 Relay 定义解析；发现结果只在白名单内覆盖内置表。
- **验证**：guest 实测旧/新接口与文档 queryId；真实新 x-web 响应（jack 个人页，含置顶与新 schema `details.full_text`/`created_at_ms`/`media_entities2`/`quoted_tweet_results`）经 `FullTimelineItems` + parser 5/5 解析成功；真实网络运行 `discoverQueryIDs` 1.4s / 18 次请求内发现 `UserOriginalsTimeline=JPHh5YxR8-2_Y5zRE0FHrQ`；`go test ./internal/xapi ./internal/xscrape ./internal/xclient ./internal/parser ./internal/jobs ./internal/storage` 通过（1338 项）。未做真实登录 Cookie 的端到端验收（仓库无凭据），登录态分页行为待用户侧验证。

## 2026-12-28 接口变更修复（issue #96：仅媒体归档全部失败）

- **现象**：v0.53.1 所有 `archiveMode=media` 用户归档第一步即失败：`读取 @<account> 的媒体时间线失败: 无法解析 timeline instructions（data.user.result.timeline_v2.timeline.instructions）`，下载 0 个文件；`archiveMode=both` 正常，说明账号池/Cookie/代理正常。
- **根因**：x-web 个人页媒体标签已改为两条 Relay 操作，旧的 responsive-web `UserMedia`（userId 版 `o3AFZstutfMe1EMu7T_Rqg`）不再返回 `data.user.result.timeline_v2`。当前前端使用 `UserPhotoTimeline`（`2pYYeC3MBq5qhG_Xl6PsZw`，响应 `data.user_result_by_screen_name.result.profile_user_photo_timeline.timeline.instructions`）与 `UserVideoTimeline`（`lY-ZPVeACOA3-6jxhfq17w`，`profile_user_video_timeline`），请求变量与 `UserOriginalsTimeline` 同类：`screenName/count/cursor`（首页显式 `cursor:null`）+ Relay 开关，不传 `features`。
- **修复**：
  - `internal/xapi` 新增 `UserPhotoTimeline` / `UserVideoTimeline` queryId、路径与变量构造；`RequestQueue` 将两个新 operation 归并回 `UserMedia` 队列，保持账号限流锁、每日额度与统计口径。
  - `WalkUserMediaPages` 交替逐页抓取图片/视频时间线：每页成功解析后立即调用 `save` 并持久化合并游标（JSON 状态 + `media:v2:` 前缀，分别记录两条时间线的 cursor/done）；图片与视频共用的推文按 tweet ID 去重；`StopID` 早停、置顶、空页、连续不可用页暂停与全量解析失败保护对两条时间线分别生效，两条都结束后才返回 `Complete: true`。旧版单流原始游标兼容映射为图片流游标，失效时仍按 `ErrInvalidTimelineCursor` 交由上层清空重扫。
  - `internal/xscrape` queryId 自动发现的内置表与 Relay 白名单加入两个新 operation；懒加载分包不阻塞发现提前结束。
- **验证**：新增/更新 `internal/xapi` 单测覆盖新路径/变量契约、双时间线分页与合并游标续跑、跨流去重、`StopID` 对两流分别生效、旧游标兼容、不可用用户错误；同步更新 `xclient` / `jobs` / `xscrape` 相关测试与 fixtures。`go test ./internal/xapi ./internal/xclient ./internal/xscrape ./internal/parser ./internal/storage ./internal/jobs` 全部通过。当前环境没有登录态 Cookie，未做真实 X 登录账号的线上分页验收；已用公开前端 bundle 核对两个 operation 的 queryId、变量声明与响应字段路径。
