# 代理池设计（Issue #65）

## 背景

此前数据 API 使用「账号绑定代理（未绑定时回退全局代理）」，媒体下载固定使用全局代理
（`app_config.proxy_url`）。全局代理流量用完后媒体下载会持续失败且无法切换出口。

## 数据模型（schema v19）

新增 `proxies` 表：

| 列 | 说明 |
| --- | --- |
| `id` | 主键 |
| `name` | 显示名（为空时用主机名） |
| `url` | 代理地址，含凭据（仅存库，API 返回前脱敏） |
| `api` | 用途：API 获取（可用于账号绑定、未绑定账号的全局出口） |
| `media` | 用途：媒体下载 |
| `is_default` | 全局默认代理（同一时刻最多一个） |
| `enabled` | 是否启用 |
| `traffic_limit_bytes` | 周期流量上限，0 = 不限 |
| `reset_day` | 每月重置日（1–28，UTC 零点切换） |
| `period_start` | 当前计费周期起始日 `YYYY-MM-DD` |
| `used_bytes` | 当前周期已用流量（接收 + 发送） |

`x_accounts` 新增 `proxy_id INTEGER NOT NULL DEFAULT 0`（0 = 未绑定，使用全局默认）。
原 `proxy` 列保留为绑定代理 URL 的冗余副本（代理改地址时在同一事务里同步更新），
旧代码读取 `account.Proxy` 的行为不变。

`app_config.proxy_url` 保留为兼容镜像：等于勾选了 API 用途的全局默认代理 URL；没有默认
代理或默认代理未勾选 API 时为空（直连）。旧接口 `PUT /api/config` 提交 `proxyUrl` 时同步
创建/更新/取消默认代理（提交新地址时默认同时勾选 API 与媒体用途），旧配置导入导出因此
继续可用。

## 选路规则

- 环境变量 `OPEN_XDOWNLOAD_PROXY_URL` 存在时，仍作为全局出口覆盖所有选路（不计量、无上限）。
- **媒体下载** `Select(media)`：
  1. 候选 = 启用的 `media` 代理，默认代理优先，其余按 id 升序。
  2. 依次选择第一个未超限的候选。
  3. 没有任何代理勾选 `media` → 返回空（直连，保持旧行为）。
  4. 有 `media` 代理但全部停用/超限 → 返回 `NoAvailableProxyError`（含最早重置时间）。
     任务把该错误视为致命错误立即失败并给出明确文案，不写失败队列、不自动重试。
- **API 获取**：
  - 已绑定代理的账号（`proxy_id > 0`）：固定走该代理，**不因超限切换出口 IP**。
    代理停用或超限时该账号的请求明确报错，并把账号锁到重置时间（原因「代理流量已达上限」），
    池子改选其他账号；代理调高上限/重新启用/周期重置后自动解锁。
  - 未绑定账号：只使用勾选了 API 用途的全局默认代理（`Select(api)`）；没有默认代理或默认
    代理未勾选 API 时直连。默认代理停用/超限时明确报错，不自动改用其他账号的绑定代理。
    非默认的 api 用途代理只用于账号绑定。
  - 链接解析、Webhook 等非账号请求继续使用 `cfg.ProxyURL`（镜像的全局默认），
    经代理的连接同样受流量闸门约束。

## 流量计量与闸门

- `httpx.Transport(proxyURL)` 的 `DialContext` 包装为 `meteredConn`：在拨号层按代理地址
  累计连接上收发字节（HTTP CONNECT 隧道与 SOCKS5 都经过这条连接）。`xscrape`/`xclient`
  克隆 Transport 时保留该拨号函数，因此所有经代理的流量统一计量。
- `internal/proxy.Manager` 每 5 秒（及关闭时）把增量落库到 `used_bytes`，并按 `reset_day`
  滚动周期（跨周期清零）。界面展示的已用流量 = 已落库 + 待落库 + 未取走增量。
- 闸门：拨号前与关键请求前调用 `httpx.CheckProxy(proxyURL)`，超限/停用返回带代理名
  （不含地址与密码）的错误；`ErrProxyQuotaExceeded` / `ErrProxyDisabled` 哨兵便于识别。

## 迁移（v18 → v19）

一次性迁移 `migrate_proxies_from_legacy`（记录在 `schema_migrations`，幂等）：

1. `app_config.proxy_url` 非空 → 新建默认代理（`api=1, media=1, is_default=1`）。
2. 每个账号上非空的 `proxy` URL：与全局代理相同则绑定到该默认代理；否则按 URL 复用或
   新建 `api=1, media=0` 的代理；写回 `x_accounts.proxy_id`。
3. 重新计算 `app_config.proxy_url` 镜像。

升级后无需重新配置：未绑定账号仍走原全局代理，账号绑定代理仍是原地址，媒体下载走原全局代理
（同时具备 `media` 用途）。

## 安全

- 代理 URL 含密码：API 列表/详情返回 `config.RedactURLUserinfo` 脱敏值；编辑时回传脱敏值
  不覆盖库内密码；错误文案与日志只使用代理名称，不输出 URL；配置导出同样脱敏。
- 环境变量代理不落库。

## 待确认

见 PR 描述「待确认」部分。
