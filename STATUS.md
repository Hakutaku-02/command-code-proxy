# 项目状态仪表盘

## 一、架构健康度

- **模块总数**：7 个（`main` 入口 + 6 个内部包：`internal/config`、`internal/accounts`、`internal/models`、`internal/cc`、`internal/proxy`、`internal/app`）
- **依赖关系**：单向无环（`app` -> `config` / `accounts` / `models` / `cc` / `proxy`；`proxy` -> `accounts` / `cc` / `config` / `models`；底层包互不反向依赖）
- **违规跨模块调用**：0 处

## 二、本次变更影响范围

- **修改与构建的功能**：
  1. 初始化仅面向 Command Code 的轻量级原生桌面网关（MyGo Native UI + 系统托盘常驻）。
  2. 兼容原版 AES-256-GCM 账号池读取，修复 OAuth `/callback` 表单解析及 `/callback/complete` 跳转前端口提前关闭的问题。
  3. 对齐 `/alpha/generate` 上游封包结构（`config`、`memory`、`params`、part 数组格式 `messages`、`tools` 与 `totalUsage` 用量提取），仅暴露 `GET /v1/models` 和 `POST /v1/chat/completions`。
  4. 建立核心三模型 + 官网 Go 订阅模型双配置文件机制（`models_current.json` / `models_previous.json`），支持 GUI 开关、增删与回退。
  5. 对齐原版 0.8.5 / 0.86.1 配额解析（月度余额、5 小时窗口、周窗口与重置倒计时）及 `plan_id` 上限查表，并在桌面端渲染三项进度条。
  6. 移除网关 `os.Getwd()` 假路径回退，改为自动嗅探 MiniMax Code / DeepseekHarness 等客户端携带的真实工作目录（无则回退 `"."`），规范化流式/非流式 `finish_reason`（`"tool-calls"` → `"tool_calls"`）、过滤 `tool-input-delta` 等上游内部事件防止工具参数 JSON 泄漏进正文，并补全 `x-cli-environment: production` 请求头。
  7. 将请求体读取上限从 `16 MiB` 静默截断改为 `128 MiB` `http.MaxBytesReader`（超限显式返回 `413` 并记入日志），实现按天切分 + 20 MiB 分片 + 14 天清理的 JSONL 磁盘日志持久化（区分 Portable `<exe目录>\logs` 与安装版 `%LocalAppData%\cmdc-proxy\logs`），并在桌面端展示与重启回读最新 100 条日志。
  8. 修复 OpenAI 响应 `usage` 缺失 `prompt_tokens_details.cached_tokens` 导致客户端缓存命中率始终显示 0% 的问题，并在 `LogEntry` 与界面日志行中补全 `cache_read_tokens` 记录。
  9. 调整 `.gitignore`（移除 `STATUS.md` 忽略规则、忽略 `.idea/`），将 `STATUS.md` 正式纳入 Git 版本管理。
  10. 新增 `build/{portable,setup}/.gitkeep` 与统一构建脚本 `build.ps1`，并在 `.gitignore` 补充忽略 `build/*/logs/`，使所有 worktree 统一按 `build\setup\` 与 `build\portable\` 存放产物而不污染代码根目录。
- **涉及的文件**：
  - `main.go`
  - `build.ps1`、`build/{portable,setup}/.gitkeep`
  - `internal/config/{config.go,config_test.go}`
  - `internal/accounts/{store.go,exec_windows.go,exec_other.go,store_test.go}`
  - `internal/models/{catalog.go,catalog_test.go}`
  - `internal/cc/{client.go,oauth.go,oauth_test.go}`
  - `internal/proxy/{translate.go,logger.go,logger_test.go,server.go,server_test.go}`
  - `internal/app/gui.go`
  - `go.mod`、`go.sum`、`.gitignore`、`STATUS.md`
- **接口契约变化**：无接口契约变更；对外仍只提供 `GET /v1/models` 与 `POST /v1/chat/completions`（非白名单模型返回 `400 model_not_allowed`，单次请求体上限 `128 MiB`，超限返回 `413 request_too_large`，工具调用流结束固定返回 `"finish_reason":"tool_calls"`）。

## 三、已知风险点

1. Command Code `/alpha/generate`、`/alpha/billing/credits` 等属于非公开上游接口，若官方后续变更请求体或响应字段结构，需要同步跟进解析逻辑；且虽然本地网关已放宽到 `128 MiB`，若极端超长图文上下文触及 Command Code 上游自身限制，上游仍可能拒收（现已可在本地日志中直接查看 `request_bytes` 与完整上游错误）。
2. 账号加密密钥依赖当前 Windows 机器标识（`MachineGuid` / `MachineID`），跨设备复制账号文件或系统重装后无法解密旧文件，需重新扫码/OAuth 登录。
3. 若接入完全不携带任何工作目录描述（也不传 `x-cwd`）且无 `system` 提示词的极简客户端，上游仍会按 `"."` 注入默认系统提示词（工作目录显示 `.`，不再泄露网关磁盘路径）。

## 四、下次最该做的事

1. 若尚未验证最新修复版便携产物，重新编译后在 MiniMax Code 中用多轮长对话复测「缓存命中率」与磁盘日志 `cache_read_tokens` 字段。
2. `visualize` / `ai_data_visualization` 工作树后续合并回 `main` 或再次同步 `main` 时，顺带带入本次 `.gitignore` 与 `STATUS.md` 的提交；如不再需要单独的 `ai_data_visualization` 分支和工作树，合入后按需清理。
