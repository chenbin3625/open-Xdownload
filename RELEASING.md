# 发布流程

所有发布都在本地完成，不再依赖 GitHub Actions。

## 前置条件

- 已登录 `gh`（`gh auth status`）。
- 已安装 Go、Node.js、npm，以及 `tar`、`zip`、`gzip`。
- 如需推送镜像：本机已安装 Docker + buildx，并已 `docker login`。
- 工作区干净，当前分支与 `origin/main` 一致。

## 发布

```bash
scripts/release --check          # 查看当前版本、分支、远端和工具状态
scripts/release 0.30.0 --dry-run # 只打印计划
scripts/release 0.30.0           # 完整发布
```

`scripts/release` 固定执行以下步骤：

1. 预检：工作区、分支、远端同步、tag 不存在、版本文件一致、工具齐全。
2. 构建 Web UI 并同步到 `internal/webui/dist`。
3. 执行 `release.json` 中 `verify` 列出的检查（gofmt、go mod tidy、vet、race 测试、前端单测）。
4. 如有版本/构建产物变化，提交 `chore(release): vX.Y.Z`。
5. 交叉编译 6 个平台，生成确定性归档和每个资产的 `.sha256`。
6. 构建并推送 `chenbin3625/open-xdownload`（`linux/amd64`、`linux/arm64`）。
7. 生成 `SHA256SUMS`、`release-manifest.json`、`RELEASE_NOTES.md`。
8. 打 annotated tag、推送分支和 tag。
9. 创建 draft release、上传、校验资产名称/大小/摘要，再正式发布。

版本文件：`package.json`、`apps/web/package.json`、`apps/web/package-lock.json`。版本不一致时：

```bash
scripts/release 0.30.0 --bump   # 自动更新版本文件，纳入发布提交
```

## 常用选项

```bash
scripts/release 0.30.0 --build-only --skip-tests   # 只构建，不提交/打 tag/发布
scripts/release 0.30.0 --skip-docker               # 跳过镜像
scripts/release 0.30.0 --resume                    # draft 已存在时续传并发布
scripts/release 0.30.0 --allow-dirty --dry-run     # 本地预演
```

## 发布产物

每次发布包含：

- `open-xdownload-{linux,darwin}-{amd64,arm64}.tar.gz`
- `open-xdownload-windows-{amd64,arm64}.zip`
- 每个归档对应的 `.sha256`
- `SHA256SUMS`、`release-manifest.json`、`RELEASE_NOTES.md`

镜像标签：`vX.Y.Z`、`X.Y`、`latest`（仅稳定版）、`sha-<短提交>`。不再发布 `main` 标签；需要固定版本时使用 `vX.Y.Z` 或 digest。

## 失败与回滚

- 打 tag 前失败：直接修复后重跑。
- 已打 tag、draft 未发布：用 `--resume` 续传。
- 已正式发布：不允许覆盖或删除，发新的补丁版本。
- 镜像已推送但 release 失败：`--resume` 会复用已生成的资产，不会重建镜像。

本地发布记录保存在 `dist/release/<version>/`，该目录不提交。
