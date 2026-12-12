# open-Xdownload

推文/媒体下载工具，包含 Web UI 和 Go 后端服务。

## 技术栈

- 后端: Go 1.26+（`cmd/server` 入口，`internal/` 业务模块）
- 前端: React 19 + TypeScript + Vite + TailwindCSS + Semi UI
- 国际化: i18next
- 部署: Docker 多阶段构建

## 构建

```sh
# 前端开发
npm run dev

# 前端生产构建
npm run build

# 构建前端并同步到 Go embedded
npm run build:embedded

# 启动后端
go run ./cmd/server
```

## 测试

```sh
# Go 单元测试
go test ./...

# 前端单元测试 (Vitest)
npm --prefix apps/web run test

# 前端 E2E 测试 (Playwright)
npm --prefix apps/web run test:e2e

# 全量测试（Go + 前端 + 构建）
npm test
```

## 代码规范

```sh
gofmt -l .                              # Go 格式化检查
npx --prefix apps/web tsc --noEmit      # TypeScript 类型检查
go mod tidy                             # Go 模块整理
```

## 发布

仓库不使用 GitHub Actions。测试、构建、镜像推送和 GitHub Release 都由本地 `scripts/release` 完成，详见 `RELEASING.md`。

## 发布 SOP

1. 确认工作区干净且与 `origin/main` 同步：`scripts/release --check`
2. 预演：`scripts/release X.Y.Z --dry-run`
3. 正式发布：`scripts/release X.Y.Z`

脚本会依次完成版本校验、前端构建与嵌入资源同步、测试、发布提交、多平台编译、镜像推送、tag、draft release 和资产校验，最后才公开 release。

## 注意事项

- 前端构建产物由 `scripts/release` 同步到 `internal/webui/dist` 并纳入发布提交
- 发布前必须保证版本文件、嵌入资源和源码一致
- `.env` 文件不入库
