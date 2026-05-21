# AGENTS.md

本文件给进入本仓库的 AI 代理和开发者使用。默认使用中文沟通；用户明确指定其他语言时再切换。

修改代码前先读这里，再按需阅读 [README.md](README.md)、[API 规范](docs/04-API规范.md)、[部署与运维规范](docs/06-部署与运维规范.md)、[外部集成指南](docs/集成指南.md) 和 [启动脚本验证与修复记录](docs/启动脚本验证与修复记录.md)。

## Project Structure & Module Organization

`gpt2api` / KleinAI 是 Go + React monorepo，用于把 GPT / GROK 账号池能力封装成 OpenAI 兼容 AIGC 网关。

- `backend/`：Go 后端服务、业务代码、配置、迁移和后端测试。
- `backend/cmd/api`：用户端 API，默认监听 `17180`，路由前缀 `/api/v1`。
- `backend/cmd/admin`：管理后台 API，默认监听 `17188`，路由前缀 `/admin/api/v1`。
- `backend/cmd/openai`：OpenAI 兼容 API，默认监听 `17200`，路由前缀 `/v1`。
- `backend/cmd/worker`：Asynq worker；当前主要保留任务框架与 GROK CF 刷新服务，生成链路仍由 `GenerationService` inline 触发后台 goroutine 执行。
- `backend/internal/handler`：HTTP 入参绑定、鉴权上下文读取、响应组装。
- `backend/internal/service`：业务编排、事务边界、账号池调度、计费流程。
- `backend/internal/repo`：GORM 数据访问。
- `backend/internal/model`：GORM 实体和表名定义。
- `backend/internal/provider`：GPT / GROK / mock provider 适配。
- `backend/pkg/`：可复用基础库，不依赖 `internal/`。
- `backend/migrations/`：MySQL SQL 迁移。
- `frontend/apps/user`：用户前台，默认开发端口 `5173`。
- `frontend/apps/admin`：管理后台，默认开发端口 `5174`。
- `frontend/packages/theme`：共享主题 token、Tailwind preset 和基础样式。
- `deploy/`：Docker Compose、Nginx/Caddy、环境样例和数据库初始化脚本。
- `docs/`：开发规范、数据库设计、API 规范、部署规范和集成说明。

## Build, Test, and Development Commands

后端：

```bash
cd backend
make test
make build
make run-api
make run-admin
make run-openai
make run-worker
```

前端：

```bash
cd frontend
pnpm install
pnpm dev:user
pnpm dev:admin
pnpm typecheck
pnpm lint
pnpm build
```

容器启动：

```bash
./scripts/start.sh
cd deploy && docker compose -f docker-compose.dev-full.yml up -d --build
cd deploy && docker compose -f docker-compose.dev.yml up -d
```

`scripts/start.sh` 面向完整 compose 栈；`docker-compose.dev-full.yml` 适合全容器本地开发；`docker-compose.dev.yml` 只启动 MySQL/Redis，业务进程由本机 `go run` / `pnpm dev` 启动。

## Backend Coding Rules

- 保持 `handler -> service -> repo -> model` 分层。handler 只做参数绑定、调用 service、响应组装，不写业务判断、事务或上游请求。
- service 是业务编排和事务入口。涉及计费、账号池、幂等、退款、任务状态流转时，优先扩展既有 service，不要绕过它直接改 repo。
- repo 只封装数据访问，不承载跨表业务规则。新增表或字段时同步更新 migration、model、repo 和必要 DTO。
- provider/账号池/代理/计费逻辑走既有 `internal/provider`、`AccountPool`、`BillingService`、`ProxyService`。不要在 handler 或前端拼接上游凭证。
- 账号 Cookie、OAuth token、API key 等敏感凭证必须使用 AES-256-GCM 加密落库，密钥来自 `KLEIN_AES_KEY`。
- OpenAI 兼容接口的真实路由以 `backend/internal/router/openai.go` 为准：`/v1/models`、`/v1/chat/completions`、`/v1/images/generations`、`/v1/images/edits`、`/v1/video/generations`，以及 `/v1/videos/generations` 兼容别名。
- `docs/` 中有些内容是设计蓝图。实现或修文档时，以当前代码、迁移和 `PROGRESS.md` 的真实状态为准，不要把未落地规划写成已实现能力。

### ChatGPT 上游调试日志要求

- 修改或排查 ChatGPT Web、Codex Responses、GPT Image、Grok Web 等上游链路时，必须记录可用于复盘的上游请求与响应信息，包括阶段、method、URL/path、HTTP 状态、耗时、模型、请求参数、选中的账号 ID、响应摘要、事件流关键片段和解析失败原因。
- 上游接口返回 HTTP 2xx 但本地没有解析到资产或结果时，例如 `gpt image2 returned 0 image`，必须记录足够的脱敏响应内容或 SSE 事件摘要，用于判断是额度/账号限制、上游拒绝、schema 变化、空输出，还是本地 parser 漏解析。
- 优先复用现有 `GenerationUpstreamLog`、`UpstreamLogEntry` 或同类结构化日志落库/输出，避免只在临时 `fmt.Println` 中打印；日志字段要稳定，便于后续按任务 ID、账号 ID、模型和 stage 检索。
- 日志可以直接输出 ChatGPT 侧接口的请求/响应内容，但必须先脱敏并限制长度：不得输出 `Authorization`、`Cookie`、OAuth access/refresh/session token、API key、签名 URL 查询参数、JWT、AES key、DSN、密码、完整账号凭证、完整 base64 图片或 data URL。
- 大体积 payload、图片输入/输出、SSE 全量事件和 HTML/JSON 响应必须截断或摘要化，保留结构、关键字段、错误码、错误消息、finish/status、asset 指针和前后若干片段即可。

## Frontend Coding Rules

- 用户端和管理端独立维护：用户端 API client 在 `frontend/apps/user/src/lib/api.ts` 与 `services.ts`，管理端 API client 在 `frontend/apps/admin/src/lib/api.ts` 与 `services.ts`。
- UI 主题优先复用 `@kleinai/theme`、现有 CSS 变量和 Tailwind preset。不要绕过主题硬编码大面积颜色。
- 新增接口调用先放入对应 `services.ts`，页面组件只消费领域 API 方法，不直接散落 axios 请求。
- 路由、登录态、toast、layout 按既有 `src/stores`、`src/routes`、`src/layouts` 模式扩展。
- 用户端默认通过 Vite proxy 访问 `/api` 和 `/v1`；管理端默认通过 proxy 访问 `/admin/api`。

## Agent Workflow Notes

### 先思考，再编码

- 实现前先显式写出关键假设；如果自己并不确定，不得假装确定。
- 若需求存在多种合理解释，先列出分歧与取舍，不能静默选择其一。
- 若存在更简单、范围更小的实现路径，应先说明并优先采用简单方案。
- 若关键信息不足或存在真实歧义，暂停并向用户确认。

### 简单优先

- 只写解决当前问题所需的最小代码或最小改动，不做未被请求的功能、抽象、配置化或“顺便支持以后”。
- 不为单次需求引入一次性之外的通用层。
- 不为不可能发生的场景增加额外错误处理，避免防御性过度设计。

### 外科手术式修改

- 只修改完成当前任务所必需的文件、代码、注释与格式，不顺手优化邻近代码。
- 保持既有风格与结构，除非当前任务明确要求调整。
- 只清理由本次改动直接造成的废弃 import、变量、函数或注释；已有无关死代码只报告，不擅自删除。
- 每一处修改都必须能直接追溯到当前需求；若不能，默认不改。

### 目标驱动执行

- 将任务改写为可验证目标，再实施；避免“做到差不多”为止。
- 多步骤任务先给出简短计划，至少包含步骤、验证方式、成功标准。
- 能用测试验证的改动，优先先写失败用例或复现步骤，再实现通过。
- 无法合理自动化测试的微小任务，也必须给出最小可执行的验证方式。

## Worktree And Branch Rules

- 默认优先使用隔离分支或 `git worktree` 开发，避免直接污染主工作区。
- 如果当前工作区已经位于非 `main` 的任务分支，或本身就是某个任务 worktree，默认直接在当前分支/工作区继续，不重复新建 worktree。
- 当前仓库没有 lovbrowser 的 `scripts/common/create-worktree.sh` helper；如确实需要新建 worktree，使用 `git worktree add -b <branch> .worktrees/<task> <base>`，并在创建后自行同步必要的本地 env 文件。
- 不要推送临时 worktree 分支，除非用户明确要求。
- 创建或切换分支前先查看 `git status --short --branch`，不要回退或覆盖用户未提交改动。

## 文件同步确认

当用户要求“同步文件”“复制文件”“同步改动”“同步到 worktree/分支/工作区”时，必须先列出：

- 来源位置与目标位置。
- 候选同步文件清单。
- 来源文件是否包含已提交或未提交改动。
- 目标文件是否会新增、覆盖或与现有文件冲突。

等待用户明确确认后再执行。禁止自行决定只同步部分文件，除非用户已经明确指定具体文件、目录、提交或同步范围。

## Mandatory Development Principles

### 意外文件处理

开发过程中如果发现“我没有主动创建/修改”的异常文件或变更：

1. 立刻暂停继续开发。
2. 向用户报告发现了什么。
3. 询问用户如何处理。
4. 获得明确指令后再继续。

已知属于当前任务链路产生的文件，例如本仓库当前分支上的 `AGENTS.md`、`docs/集成指南.md`、`scripts/start.sh`，不视为异常文件。

### 计划输出与 UI 确认

- 进入实现前，先给出可执行计划，包含关键假设、改动范围、验证方式、风险点、成功标准。
- 若存在多种解释或更简单方案，必须在计划中先说明取舍，不能直接静默实现。
- 如果开发涉及前端 UI/交互改动，必须在计划中提供 ASCII 草图并等待用户确认后再实现。

### 开发前文档回顾

- 不强制每次开发通读全部文档；按任务范围回顾 `README.md`、`docs/` 下相关文档和对应代码入口。
- 涉及历史决策、接口契约、部署或数据库时，先定位对应文档后再编码。

### 需求与实现一致性

- 若实现与 PRD/PLAN/既有约束冲突，优先暂停并提请用户确认，不得自行偏离。
- 关键行为变更需同步更新对应文档。
- 默认采用最小必要改动，不为单次需求额外引入抽象层、配置项或前瞻性扩展。
- 除本次改动直接导致的清理项外，不顺手重构、格式化或删除无关代码；发现无关问题应先报告。

### Issue 驱动开发

- 实现前明确任务范围、交付物、验收标准、测试场景和依赖项。
- 如果没有正式 Issue，以用户当前请求和确认过的计划作为任务单。
- 实现后回填结果与验证记录。

### 记忆固化

- 不依赖对话短期记忆；重要上下文与决策必须固化到仓库文档、计划文档或变更说明。

### TDD 开发规范

- 默认对功能开发和缺陷修复采用 TDD：Red -> Green -> Refactor，除非用户明确允许跳过。
- 对文档更新、纯发布执行、纯配置搬运或无法合理自动化测试的微小改动，可采用更轻量验证，但必须说明理由并执行最小可验证检查。
- 每次提交/PR 应包含新增或更新的测试用例，或说明为何不适用，并附相关测试命令与结果。

### 第三方接口对接顺序

- 对接任何第三方接口前，必须先查阅并记录第三方官方资料或接口文档，不得凭印象直接开发。
- 在写业务实现前，先用最小请求测通第三方接口，确认认证方式、请求参数、响应结构、错误码与限流/重试要求。
- 第三方接口测通后，先根据真实行为编写或更新测试用例，再进入业务实现。
- 若第三方接口无法在本地或测试环境实际调用，先说明原因、记录替代验证方式，并经用户确认后再继续。

## Startup Script Repair And Verification Requirements

当任务涉及 `scripts/start.sh`、Dockerfile、Docker Compose、Nginx、本地启动环境或新电脑启动链路时，必须遵守以下要求：

- 目标是让 `./scripts/start.sh` 在新电脑上能一键启动完整本地服务栈；它不是替代真实生产部署流程。
- 本地一键启动应避免依赖真实 TLS 证书；真实生产仍使用 `deploy/nginx/` 的 HTTPS 配置和正式证书。
- 启动脚本继续自动生成/复用被 Git 忽略的 `deploy/env/.env.local`，不得打印密码、JWT secret、AES key、DSN 或 API key 原值。
- `scripts/start.sh` 必须保持薄入口；按功能拆到 `scripts/start/lib/` 等小脚本中，避免把环境生成、前置检查、Compose 控制、输出说明和信号处理堆在一个大文件里。
- 默认启动模式应前台守护，按 `Ctrl+C` 必须停止完整本地 Compose 栈；同时保留 `--detach` / `--no-wait` 作为启动后立即退出的兼容模式，保留 `--stop` 作为显式停止入口。
- 信号处理要幂等，避免重复 cleanup；`Ctrl+C` / `TERM` / `HUP` 路径不得打印敏感配置。
- 如果验证发现启动失败，必须记录到 [启动脚本验证与修复记录](docs/启动脚本验证与修复记录.md)，至少包含：验证命令、失败日志摘要、根因、修复点、新电脑启动步骤、常见失败处理、清理/重置命令。
- 修复启动链路时必须重点检查这些已知风险：
  - Nginx 是否因缺少证书或配置错误无法启动。
  - 后端镜像 `ENTRYPOINT` 与 Compose `command` 是否导致 `api/admin/openai/worker` 没有运行正确二进制。
  - 后端日志目录 `/app/logs` 是否对运行用户可写。
  - Docker named volume 是否覆盖了镜像内预设的 `/app/logs` ownership；仅在 Dockerfile 中 `chown` 目录不一定足够，必要时用 entrypoint 在挂载后修复权限再降权运行。
  - healthcheck 是否依赖 distroless 镜像不存在的 `/bin/sh`、`wget`、`curl` 等工具。
  - `api` 的 `/healthz` 当前返回服务元信息，不包含 `ok` 字段；本地启动 healthcheck 应以 HTTP 成功为准，OpenAI 网关外部健康检查使用 `/v1/health`。
  - `deploy/mysql-init/01-run-migrations.sh` 是否有执行权限，首次初始化是否真的执行了 goose Up 迁移。
- 修改 Nginx 配置、重建后端/前端容器或发现端口页面反向后，必须重建并验证实际网关容器；不要只看 `nginx -T`、`docker compose config` 或容器 Up 状态。
- 验证前如果存在失败初始化后的本地测试 volume，必须说明并在用户确认或计划允许时使用 `docker compose ... down -v` 清理后重新测试。
- 启动修复的验收至少包括：
  - `bash -n scripts/start.sh`
  - `bash -n scripts/start/lib/*.sh`
  - `docker compose --env-file deploy/env/.env.local -f deploy/docker-compose.yml -f deploy/docker-compose.start.yml config`（如存在 start 覆盖文件）
  - `./scripts/start.sh`
  - `./scripts/start.sh --detach`
  - `./scripts/start.sh --stop`
  - `curl -i http://127.0.0.1:17200/v1/health`
  - `curl -I http://127.0.0.1:17080`
  - `curl -I http://127.0.0.1:17088`
  - 确认 `17080` 实际是用户端、`17088` 实际是管理后台，并验证 `17088/admin/api/v1/auth/login` 可用。
  - 检查 `api/admin/openai/worker/nginx/mysql` 日志，确认无证书缺失、无 `/bin/sh` healthcheck 错误、无 `/app/logs` 权限错误。

## Testing Guidelines

- 后端行为变更至少运行相关包测试；共享 service、middleware、provider、billing、账号池变更优先运行 `cd backend && go test ./...`。
- 前端 TS/页面/API client 变更至少运行 `cd frontend && pnpm typecheck`；可构建性风险较高时运行 `pnpm build`。
- 脚本变更至少运行语法检查，例如 `bash -n scripts/start.sh`，涉及 Docker Compose 时运行 `docker compose ... config`。
- 文档-only 变更不需要完整构建，但要检查链接、路径和关键接口名称是否准确。
- 数据库变更必须添加 migration，并说明兼容性、默认值、回滚或数据修复策略。

## Commit & Pull Request Guidelines

- Commits follow Conventional Commits，例如 `feat(api): ...`、`fix(openai): ...`、`docs: ...`。
- Keep each commit independently buildable; avoid mixing unrelated frontend, backend, deployment, and documentation edits.
- PR 需要包含摘要、影响模块、验证命令与结果；涉及前端 UI 时附截图；涉及 SQL 时附迁移说明。

## Environment & Security Tips

- 不要提交真实 `.env`、`.env.local`、`deploy/env/.env.*`、数据库密码、JWT secret、AES key、账号 Cookie、OAuth token、OpenAI/GROK API key 或用户生成的 `sk-*` key。
- 生产必须使用足够长度的 `KLEIN_JWT_SECRET`、`KLEIN_JWT_REFRESH_SECRET`、`KLEIN_AES_KEY`，不要沿用样例值。
- 管理后台和 OpenAI 兼容 API 建议在反向代理层加 IP 白名单、限流和 HTTPS。
- 日志和错误信息不要输出明文凭证；涉及上游报文时只保留必要排障信息。
- `deploy/env/.env.local` 是本地可运行配置，真实上线前必须替换为正式密码、域名、CORS 和 provider 设置。
