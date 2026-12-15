# open-Xdownload

open-Xdownload is a local-first X / Twitter media downloader with a built-in Web UI and background task queue. It is built for people who want to archive posts, user media timelines, lists, and followed accounts to their own disk — running it as a container on a home server or NAS, with your own cookies and your own storage.

![Task center](https://raw.githubusercontent.com/chenbin3625/open-Xdownload/main/docs/screenshots/task-center.png)

## Quick Start

```bash
docker run -d \
  --name open-xdownload \
  --restart unless-stopped \
  -p 127.0.0.1:8787:8787 \
  -e OPEN_XDOWNLOAD_ADDR=0.0.0.0:8787 \
  -e OPEN_XDOWNLOAD_DATA_DIR=/data \
  -e OPEN_XDOWNLOAD_DOWNLOAD_DIR=/downloads \
  -e TZ=Asia/Shanghai \
  -e PUID="$(id -u)" \
  -e PGID="$(id -g)" \
  -v "$PWD/data:/data" \
  -v "$PWD/downloads:/downloads" \
  chenbin3625/open-xdownload:latest
```

Then open `http://127.0.0.1:8787` and go to the **Configuration** page.

Docker Compose is the recommended way to run. Create a `compose.yml`:

```yaml
services:
  open-xdownload:
    image: chenbin3625/open-xdownload:latest
    container_name: open-xdownload
    restart: unless-stopped
    ports:
      - "127.0.0.1:8787:8787"
    environment:
      OPEN_XDOWNLOAD_ADDR: 0.0.0.0:8787
      OPEN_XDOWNLOAD_DATA_DIR: /data
      OPEN_XDOWNLOAD_DOWNLOAD_DIR: /downloads
      TZ: Asia/Shanghai
      PUID: ${PUID:-1000}
      PGID: ${PGID:-1000}
    volumes:
      - ./data:/data
      - ./downloads:/downloads
```

```bash
docker compose up -d      # start
docker compose pull       # upgrade
docker compose up -d
docker compose down       # stop
```

On a Linux host, set `PUID` / `PGID` to match your current user so the database and downloaded files inside the mounted directories don't become container-user files you can't read or write directly. Create a `.env` next to `compose.yml`:

```env
PUID=1000
PGID=1000
```

## Image Tags

| Tag | Description |
| --- | --- |
| `latest` | Latest stable release. Recommended for normal use. |
| `v*` | Stable release tags, e.g. `v0.34.0`. Pin one for a reproducible deployment. |
| `X.Y` | Minor release channel, e.g. `0.34`. |
| `sha-<short>` | Immutable build of a specific commit, e.g. `sha-1a2b3c4`. Useful for rollbacks. |

Images are multi-platform: `linux/amd64` and `linux/arm64`.

## Key Features

- Single-post parsing & download: paste an `x.com` or `twitter.com` post link to parse its text, author, and media list, then download the best available version of each image, video, or GIF.
- Multiple archive sources: archive users, lists, followed accounts, long threads, bookmarks, likes, and search results. Single posts and direct media URLs are also supported.
- Batch tasks: enter targets separated by new lines, commas, Chinese commas, semicolons, or spaces. Up to 200 targets can be submitted per batch, with validation, deduplication, and per-target filters.
- Task center: follow live progress, following-archive user progress, per-user archive counts, errors, and downloaded files. Pin failed retries or batch-cancel, retry, and delete tasks.
- Scheduled plans: run at fixed intervals from 5 to 43200 minutes or with a cron expression and IANA timezone. Each target keeps its own filters when edited.
- Duplicate skipping and reuse: match the same media across retweets, quotes, cards, and quality variants. Existing readable files and SHA-256-identical assets are reused across storage policies.
- Tweet archive: browse by user, vertical date timeline, tags, collections, media type, date, favorites, and full-text search. Includes compact and comfortable layouts, J/K shortcuts, thread view, infinite scrolling, Markdown and offline HTML export, and RSS subscriptions.
- Media library: switch between grid, masonry, timeline, and list views. Filter by user, tags, type, date, and favorites, with published-time sorting by default and preview zoom, keyboard navigation, batch download, and export.
- Duplicate cleanup: scan trusted local and NAS targets, group identical files, verify contents byte by byte, update references first, and delete only selected redundant copies. S3 targets are not scanned.
- Cookie pool: distribute requests across enabled accounts and promote an enabled backup when the primary account is confirmed invalid.
- Flexible storage: use local directories, NAS mounts, or S3/R2/MinIO targets with custom directory and filename templates, per-media rules, historical-file migration, metadata sidecars/XMP, and offline-first thumbnails.
- Automation and alerts: create Personal API Tokens for browser scripts, shortcuts, automation, and RSS. Send task, schedule, and X account alerts to Telegram, Discord, Bark, Feishu, WeCom, DingTalk, or a generic webhook.
- Chinese and English interface, following the browser language by default.

## Configuration

The container listens on port **8787** and sets `OPEN_XDOWNLOAD_ADDR=0.0.0.0:8787` by default so the published port works. The binary itself binds to `127.0.0.1:8787` unless told otherwise.

| Environment variable | Default (container) | Description |
| --- | --- | --- |
| `OPEN_XDOWNLOAD_ADDR` | `0.0.0.0:8787` | HTTP listen address. |
| `OPEN_XDOWNLOAD_DATA_DIR` | `/data` | SQLite database directory; the database file is `open-xdownload.db`. |
| `OPEN_XDOWNLOAD_DOWNLOAD_DIR` | `/downloads` | Default download directory used when the config is first generated. |
| `OPEN_XDOWNLOAD_WEB_DIR` | `apps/web/dist` | Frontend static file directory; falls back to the built-in Web UI if it doesn't exist. |
| `TZ` | — | Container timezone, e.g. `Asia/Shanghai`. |
| `PUID` / `PGID` | `1000` / `1000` | UID/GID the service runs as inside the container. |
| `OPEN_XDOWNLOAD_FORCE_CHOWN` | `0` | Set to `1` to force a recursive `chown` of the data and download directories at startup. |

| Port | Purpose |
| --- | --- |
| `8787` | Web UI and HTTP API. Published as `127.0.0.1:8787:8787` in the examples. |

| Volume | Purpose |
| --- | --- |
| `/data` | SQLite database (config, tasks, download records, users, lists, scheduled plans, failure queue). |
| `/downloads` | Downloaded media files. |

**First-time setup** — open the Web UI and create a local account with a password of at least 8 characters. This account protects your instance and is separate from your X account. Then go to **Settings**: set the download directory (`/downloads` for Docker), optionally configure a proxy, concurrency, filename pattern, and max filename length, then import an X Cookie (`auth_token` and `ct0`) in **X account pool** and click **Check**. A cookie is required for user, list, and followed-account archiving; single-post parsing usually works without one.

**Getting the cookie** — log in to `https://x.com` in a desktop browser, open the developer tools (`F12`), then go to **Application** (Firefox: **Storage**) → **Cookies** → `https://x.com` and copy the **Value** of the `auth_token` row and of the `ct0` row. Both must come from the same browser and the same account, because X rejects a `ct0` that doesn't match its `auth_token`. `auth_token` is `HttpOnly`, so `document.cookie` in the console won't show it. Copy the pair again if logging out or changing the password invalidates it, and for the backup pool log the other account in through a private window or a second browser profile. A cookie is equivalent to the account password — never share it.

The download directory and X Cookie are normally configured through the Web UI. Alternatively, `OPEN_XDOWNLOAD_AUTH_TOKEN`, `OPEN_XDOWNLOAD_CT0`, and `OPEN_XDOWNLOAD_ADDITIONAL_COOKIES` inject cookies as environment variables; values supplied only by the environment are used at runtime and are not written into the database. Sensitive fields are shown as `********` when read, and leaving them empty or as `********` on a later save won't overwrite the stored values.

## Data Persistence

Both directories must be mounted as volumes, or everything is lost when the container is recreated:

```text
data/open-xdownload.db     # config, tasks, download records, users, lists, plans, failure queue
downloads/                 # the actual media files
```

The default storage policy uses `downloads/image/<username>/` for images and `downloads/video/<username>/` for videos and GIFs. Folder and filename templates, per-media rules, and additional local, NAS, or S3/R2/MinIO targets can be configured in **Settings > Storage settings**. Existing files stay in their original locations until you run historical-file migration.

At startup the entrypoint recursively fixes ownership of `/data`. `/downloads` is only auto-fixed when the top-level directory owner mismatches, so a large directory isn't fully scanned on every start; if old files or subdirectories inside it still have permission issues, start once with `OPEN_XDOWNLOAD_FORCE_CHOWN=1`.

## Security Notes

open-Xdownload targets personal or family archiving and protects the Web UI with a single local account. Create the account before exposing the service, use a strong password, and keep the `data/` directory private because it contains cookies, API tokens, and archived records. The binary binds to `127.0.0.1:8787` by default. LAN access requires `-addr 0.0.0.0:8787` or `OPEN_XDOWNLOAD_ADDR=0.0.0.0:8787`.

The Docker image sets `0.0.0.0` by default for port mapping — restrict the published port accordingly. The Compose example maps it as:

```yaml
ports:
  - "127.0.0.1:8787:8787"
```

This means only the host machine can reach it. To expose it to a LAN or the public internet, configure HTTPS, a reverse proxy, firewall rules, and additional access control first. X Cookies are equivalent to account passwords and should never be shared.

Please make sure you have the right to download and keep the content, and comply with X / Twitter's terms of service, the rules of the target sites, and applicable local laws.

## Links

- GitHub: https://github.com/chenbin3625/open-Xdownload
- Releases: https://github.com/chenbin3625/open-Xdownload/releases

---

# 中文

open-Xdownload 是一个本地优先的 X / Twitter 媒体下载器，内置 Web 界面与后台任务队列。它面向希望把推文、用户媒体时间线、列表和关注账号归档到自己磁盘上的用户，适合以容器方式运行在家庭服务器或 NAS 上，使用自己的 Cookie 和自己的存储。

![任务中心](https://raw.githubusercontent.com/chenbin3625/open-Xdownload/main/docs/screenshots/task-center.png)

## 快速开始

```bash
docker run -d \
  --name open-xdownload \
  --restart unless-stopped \
  -p 127.0.0.1:8787:8787 \
  -e OPEN_XDOWNLOAD_ADDR=0.0.0.0:8787 \
  -e OPEN_XDOWNLOAD_DATA_DIR=/data \
  -e OPEN_XDOWNLOAD_DOWNLOAD_DIR=/downloads \
  -e TZ=Asia/Shanghai \
  -e PUID="$(id -u)" \
  -e PGID="$(id -g)" \
  -v "$PWD/data:/data" \
  -v "$PWD/downloads:/downloads" \
  chenbin3625/open-xdownload:latest
```

然后打开 `http://127.0.0.1:8787`，进入「配置」页面。

推荐用 Docker Compose 运行。新建 `compose.yml`：

```yaml
services:
  open-xdownload:
    image: chenbin3625/open-xdownload:latest
    container_name: open-xdownload
    restart: unless-stopped
    ports:
      - "127.0.0.1:8787:8787"
    environment:
      OPEN_XDOWNLOAD_ADDR: 0.0.0.0:8787
      OPEN_XDOWNLOAD_DATA_DIR: /data
      OPEN_XDOWNLOAD_DOWNLOAD_DIR: /downloads
      TZ: Asia/Shanghai
      PUID: ${PUID:-1000}
      PGID: ${PGID:-1000}
    volumes:
      - ./data:/data
      - ./downloads:/downloads
```

```bash
docker compose up -d      # 启动
docker compose pull       # 升级镜像
docker compose up -d
docker compose down       # 停止服务
```

Linux 宿主机建议让 `PUID` / `PGID` 与当前用户一致，避免挂载目录里的数据库和下载文件变成无法直接读写的容器用户文件。可在 `compose.yml` 同目录新建 `.env`：

```env
PUID=1000
PGID=1000
```

## 镜像标签

| 标签 | 说明 |
| --- | --- |
| `latest` | 最新稳定版本，日常使用推荐。 |
| `v*` | 稳定版本标签，例如 `v0.34.0`。需要可复现部署时可固定使用。 |
| `X.Y` | 次版本通道，例如 `0.34`。 |
| `sha-<短哈希>` | 对应具体提交的不可变构建，例如 `sha-1a2b3c4`，便于回滚。 |

镜像为多平台构建：`linux/amd64` 与 `linux/arm64`。

## 功能概览

- 单条推文解析与下载：输入 `x.com` 或 `twitter.com` 推文链接，解析正文、作者和媒体列表，下载图片、视频、GIF 的最佳可用版本。
- 多种归档来源：支持用户、列表、关注关系、长串对话、书签、点赞和搜索结果，也支持单条推文与媒体直链。
- 批量任务：目标支持换行、逗号、中文逗号、分号和空格分隔，单次最多 200 个，支持目标校验、自动去重和每个目标的过滤规则。
- 任务中心：查看实时进度、关注用户进度、单用户归档数量、失败原因和入库文件，支持置顶失败重试以及批量取消、重试和删除。
- 定时计划：支持 5 到 43200 分钟的固定间隔，或使用 Cron 表达式和 IANA 时区。编辑计划时会保留每个目标的过滤规则。
- 去重与复用：转推、引用、卡片和质量版本会识别为同一媒体。可读的历史文件和 SHA-256 相同的资产会跨存储策略复用。
- 推文归档：支持按用户导航、竖直日期时间线、标签与合集、媒体类型、日期、收藏和全文搜索，并提供紧凑 / 舒适布局、J/K 快捷键、对话视图、无限滚动、Markdown / 离线 HTML 导出和 RSS 订阅。
- 媒体归档库：支持网格、瀑布流、时间线和列表视图，可按用户、标签、类型、日期和收藏筛选，默认按推文发布时间排序，支持预览缩放、键盘切换、批量下载和导出清单。
- 重复媒体清理：扫描可信的本地与 NAS 目标，对相同文件分组并逐字节校验，先更新引用再删除选中的副本。S3 目标不在扫描范围内。
- Cookie 池：按近期请求量和最近使用时间分配请求，主账号确认失效后会自动提升启用的备用账号。
- 多目标存储：支持本地目录、NAS 挂载路径和 S3 / R2 / MinIO，可自定义目录与文件命名模板、按媒体类型设置规则、迁移历史文件、写入元数据 Sidecar / XMP，并启用离线优先缩略图。
- 自动化与通知：可创建 Personal API Token 用于浏览器脚本、快捷指令、自动化程序和 RSS，也可把任务、计划与 X 账号异常推送到 Telegram、Discord、Bark、飞书、企业微信、钉钉或通用 Webhook。
- 中文 / English 界面，默认跟随浏览器语言。

## 配置说明

容器监听端口 **8787**，并默认设置 `OPEN_XDOWNLOAD_ADDR=0.0.0.0:8787` 以便端口映射生效。二进制本身在未指定时只监听 `127.0.0.1:8787`。

| 环境变量 | 容器内默认值 | 说明 |
| --- | --- | --- |
| `OPEN_XDOWNLOAD_ADDR` | `0.0.0.0:8787` | HTTP 监听地址。 |
| `OPEN_XDOWNLOAD_DATA_DIR` | `/data` | SQLite 数据库目录，数据库文件为 `open-xdownload.db`。 |
| `OPEN_XDOWNLOAD_DOWNLOAD_DIR` | `/downloads` | 首次生成配置时使用的默认下载目录。 |
| `OPEN_XDOWNLOAD_WEB_DIR` | `apps/web/dist` | 前端静态文件目录；目录不存在时使用内置 Web UI。 |
| `TZ` | — | 容器时区，例如 `Asia/Shanghai`。 |
| `PUID` / `PGID` | `1000` / `1000` | 容器内服务运行使用的 UID/GID。 |
| `OPEN_XDOWNLOAD_FORCE_CHOWN` | `0` | 设为 `1` 时在启动阶段强制递归修正数据目录和下载目录的归属。 |

| 端口 | 用途 |
| --- | --- |
| `8787` | Web UI 与 HTTP API，示例中映射为 `127.0.0.1:8787:8787`。 |

| 挂载点 | 用途 |
| --- | --- |
| `/data` | SQLite 数据库（配置、任务、下载记录、用户、列表、定时计划、失败队列）。 |
| `/downloads` | 下载的媒体文件。 |

**首次配置** —— 打开 Web UI 后先创建一个至少 8 位密码的本地账号，它只用于保护你自己的实例，不是 X 账号。然后进入「系统配置」：设置下载目录（Docker 部署通常保持 `/downloads`），按需填写代理、并发、命名方式和最大文件名长度，再在「X 账号池」中导入 `auth_token` 和 `ct0` 并点击「检测」。用户、列表、关注归档需要 Cookie；单条推文解析通常不需要。

**获取 Cookie** —— 在桌面浏览器中登录 `https://x.com`，打开开发者工具（`F12`），进入「应用」（Firefox 为「存储」）→「Cookies」→ `https://x.com`，复制 `auth_token` 和 `ct0` 两行的 **Value**。两个值必须来自同一个浏览器、同一个账号，`ct0` 与 `auth_token` 不匹配时 X 会按 CSRF 校验失败拒绝请求。`auth_token` 是 `HttpOnly` Cookie，控制台执行 `document.cookie` 看不到。退出登录或修改密码后 Cookie 会失效，按同样步骤重新复制即可；备用 Cookie 需在无痕窗口或另一个浏览器配置中登录其他账号后获取。Cookie 等同于账号密码，请勿分享。

下载目录与 X Cookie 通常通过 Web UI 配置；也可用 `OPEN_XDOWNLOAD_AUTH_TOKEN`、`OPEN_XDOWNLOAD_CT0`、`OPEN_XDOWNLOAD_ADDITIONAL_COOKIES` 环境变量注入 Cookie，仅由环境变量提供的值只在运行时生效，不会写入数据库。敏感字段读取时会显示为 `********`，再次保存时留空或保持 `********` 不会覆盖已存的值。

## 数据持久化

两个目录都必须挂载为卷，否则容器重建后数据会全部丢失：

```text
data/open-xdownload.db     # 配置、任务、下载记录、用户、列表、定时计划、失败队列
downloads/                 # 实际媒体文件
```

默认策略会把图片保存在 `downloads/image/<用户名>/`，把视频和 GIF 保存在 `downloads/video/<用户名>/`。目录与文件命名模板、按媒体类型设置的规则，以及本地、NAS 或 S3 / R2 / MinIO 目标，都可以在「系统配置 > 存储设置」中配置。已有文件会保留在原位置，直到执行历史文件整理。

启动时入口脚本会递归修正 `/data` 的归属。`/downloads` 只在顶层目录所有者不匹配时自动修正，避免大目录每次启动都被完整扫描；如果其中旧文件或子目录仍有权限问题，可临时加 `OPEN_XDOWNLOAD_FORCE_CHOWN=1` 启动一次。

## 安全说明

open-Xdownload 面向个人或家庭归档，Web 界面使用单个本地账号保护。对外开放前请先创建账号并设置强密码，同时妥善保护 `data/` 目录，因为其中包含 Cookie、API 令牌和归档记录。二进制默认只监听本机回环地址 `127.0.0.1:8787`，局域网访问需通过 `-addr 0.0.0.0:8787` 或 `OPEN_XDOWNLOAD_ADDR=0.0.0.0:8787` 显式放开。

Docker 镜像为便于端口映射默认设置了 `0.0.0.0`，发布端口时请自行限制。Compose 示例中的端口映射为：

```yaml
ports:
  - "127.0.0.1:8787:8787"
```

这表示只有宿主机本机可以访问。如需暴露到局域网或公网，请先配置 HTTPS、反向代理、防火墙和额外的访问控制。X Cookie 等同于账号密码，请勿分享或粘贴到其他网站。

请确认你有权下载和保存相关内容，并遵守 X / Twitter 的服务条款、目标站点规则以及所在地法律法规。

## 链接

- GitHub：https://github.com/chenbin3625/open-Xdownload
- Releases：https://github.com/chenbin3625/open-Xdownload/releases
