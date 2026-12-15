# 项目状态仪表盘

## 一、架构健康度

- **模块总数**：9 个（`main` 入口 + 8 个内部包：`internal/config`、`internal/accounts`、`internal/models`、`internal/cc`、`internal/stats`、`internal/logging`、`internal/proxy`、`internal/app`）
- **依赖关系**：单向无环（`app` -> `config` / `accounts` / `models` / `cc` / `stats` / `logging` / `proxy`；`proxy` -> `accounts` / `cc` / `config` / `logging` / `models` / `stats`；`cc` -> `config`；`config` / `logging` 仅依赖 Go 标准库，各包无循环依赖）
- **违规跨模块调用**：0 处

## 二、本次变更影响范围

- **修改与构建的功能**：
  1. 初始化仅面向 Command Code 的轻量级原生桌面网关（MyGo Native UI + 系统托盘常驻）。
  2. 兼容原版 AES-256-GCM 账号池读取，修复 OAuth `/callback` 表单解析及 `/callback/complete` 跳转前端口提前关闭的问题。
  3. 对齐 `/v1/generate` 上游封包结构（`config`、`memory`、`params`、`threadId`、part 数组格式 `messages`、`tools` 与 `totalUsage` 用量提取），仅暴露 `GET /v1/models` 和 `POST /v1/chat/completions`。
  4. 建立核心三模型 + 官网 Go 订阅模型双配置文件机制（`models_current.json` / `models_previous.json`），支持 GUI 开关、增删与回退。
  5. 对齐原版 0.8.5 / 0.86.1 配额解析（月度余额、5 小时窗口、周窗口与重置倒计时）及 `plan_id` 上限查表，并在桌面端渲染三项进度条。
  6. 移除网关 `os.Getwd()` 假路径回退，改为自动嗅探 MiniMax Code / DeepseekHarness 等客户端携带的真实工作目录（无则回退 `"."`），规范化流式/非流式 `finish_reason`（`"tool-calls"` → `"tool_calls"`）、过滤 `tool-input-delta` 等上游内部事件防止工具参数 JSON 泄漏进正文，并补全 `x-cli-environment: production` 请求头。
  7. 将请求体读取上限从 `16 MiB` 静默截断改为 `128 MiB` `http.MaxBytesReader`（超限显式返回 `413` 并记入日志），实现按天切分 + 20 MiB 分片 + 14 天清理的 JSONL 磁盘日志持久化（区分 Portable `<exe目录>\logs` 与安装版 `%LocalAppData%\cmdc-proxy\logs`），并在桌面端展示与重启回读最新 100 条日志。
  8. 修复 OpenAI 响应 `usage` 缺失 `prompt_tokens_details.cached_tokens` 导致客户端缓存命中率始终显示 0% 的问题，并在 `LogEntry` 与界面日志行中补全 `cache_read_tokens` 记录。
  9. 调整 `.gitignore`（移除 `STATUS.md` 忽略规则、忽略 `.idea/`），将 `STATUS.md` 正式纳入 Git 版本管理。
  10. 新增 `build/{portable,setup}/.gitkeep` 与统一构建脚本 `build.ps1`，并在 `.gitignore` 补充忽略 `build/*/logs/`，使所有 worktree 统一按 `build\setup\` 与 `build\portable\` 存放产物而不污染代码根目录。
  11. 新增 `internal/stats`（JSONL 持久化 `usage_events.jsonl` 与多维度聚合）与「数据统计」标签页（Token 趋势柱状图、模型排行、健康度环形图与按项目工作目录统计，不区分账号）。
  12. 将 `HardcodedCoreModels()` 调整为仅内置三款核心模型（`DeepSeek V4.1 Flash 1017` -> `deepseek/deepseek-v4.1-flash`、`MiMo V2.6 Flash` -> `xiaomi/mimo-v2.6-flash`、`Muse Spark 1.3 Contributor` -> `meta/muse-spark-1.3-contributor`），彻底移除模型别名与旧版全量预置列表；新增独立官网 Go 模型缓存（`models_cache.json`）与「添加放行模型」多选浮窗（空缓存显示「暂无模型」、支持浮窗内更新缓存、搜索与合并「全选未添加 / 取消全选」切换，新加入模型默认不放行），启动加载旧配置时自动清理旧 `remote-go` 残留并置顶核心三款；「模型配置」移除「全部放行」「仅放行核心三款」、来源标签与单行删除按钮，条目仅展示名称、ID 及「复制 ID」按钮，左侧提供多选框配合筛选行合并「全选 / 取消全选」、智能「批量放行 / 批量禁用」与「批量删除」（操作后清空勾选），右侧仅保留无边框的「已放行 / 未放行 + 开关」。
  13. 首页「概览与设置」接入持久化 `stats.Store`：顶部提供 `24小时 / 7天` 联动切换与 4 张核心卡片（请求次数、输入/输出 Tokens、**缓存读取与命中率** `cached/(input+cached)`、已放行模型），中部左右并排展示固定 **30 天日历热力图**与 **Token 消耗折线面积图**（均支持悬停提示且不按账号区分），下方并排展示等高对齐的「网关参数」（窄窗口自动换行不溢出）与「接入端点」。
  14. 扩展代理层（`translate.go`/`server.go`）与统计存储（`stats/store.go`）采集 `reasoning_tokens`（思考输出），并重构「数据统计」页为 Token 深度拆解视图：包含 Token 全景 4 段结构条与 3 个效率指标（上下文命中率、单次平均体量、输入/输出比）、趋势图「用量构成 / 缓存命中率」切换、模型与项目宽敞拆解卡、高消耗请求 Top 10（支持「净消耗 / 总上下文」双排序切换）以及底部单行紧凑「服务健康摘要」，全页在 `740px` 最窄宽度下自适应换行不错位。
  15. 将 `visualize`（`14443f1`）通过快进合并正式合入 `main`，并将 `visualize` 分支推送至远端 `origin/visualize`，同时清理 `ai_data_visualization` 临时工作树。
  16. 统一按 OpenAI Chat Completions 语义校准统计口径：`input_tokens` 视为已包含 `cache_read_tokens` 的总输入，统计聚合层统一拆出未命中新输入（`max(input - cache_read, 0)`）并按 `cache_read / total_input` 计算命中率（修复先前重复计入分母导致命中率被腰斩且上限卡死 50% 的问题），同时移除 Anthropic 风格的 `cache_write_tokens` 解析与展示；「模型 Token 拆解」卡片统一按全景总吞吐排序、计算占比并绘制 4 段全色进度条，同时在右上角保留净消耗参考，并在每个模型的明细行「输出」后补充显示「缓存命中率」。
  17. 优化桌面端顶部与通知交互（`gui.go`、`model_picker.go`、`stats_view.go`、`proxy/server.go`）：「复制地址」与「启动/停止代理」按钮与标题水平对齐；「当前账号」名称以主色/橙色胶囊徽章高亮区分；原 `a.notice` 槽位升级为常驻 4 态代理状态栏（`运行中`、`运行中 · 未登录账号`、`已停止`、`监听异常`）；移除「代理已在 ... 持续监听」提示，各页面操作提示按标签页隔离并在切页时自动清空；所有滚动容器向右侧外移 14px 轨道留白，彻底消除滚动条与卡片右边框重合同时保持工具栏与卡片右边界对齐；统一全页 `pillBadge`（`Padding(2, 8)` 居中包裹）使文字与徽章垂直居中对齐；重构「账号与配额」卡片为两行头部 + 分割线 + 三列并排配额仪表板（当前激活卡片带主色描边与淡底纹，第一行放置账号名称与 `Height(24)` 紧凑操作按钮，第二行统一 12px 展示邮箱、订阅标签与「当前使用」徽章，下方三列并排展示月度额度、5 小时配额与周配额）。
  18. 重构统一日志模块（新建 `internal/logging`，移除 `internal/proxy/logger.go` 与 `logger_test.go`，调整 `proxy/server.go` 与 `internal/app`）：统一采用单份按天切分（20 MiB 分片、14 天清理、内存窗口 200 条）的 JSONL 时间线，通过 `kind`（`request` / `action` / `system`）与 `level`（`info` / `warn` / `error`）区分记录，将请求专属字段收进 `request` 子对象并新增 `stream` 与失败阶段 `stage`（`read_body` / `validate` / `auth` / `upstream` / `stream`）；在桌面端埋点状态变更类关键操作（启停代理、网络与开关配置、模型放行/增删/缓存刷新/回退、OAuth 与手动导号/切号/删号、配额失败告警、清空统计，严格不记录密钥与正文）；将界面「请求日志」页升级为「运行日志」，支持 `全部 / 请求 / 操作与系统 / 仅异常` 4 态筛选与按类别排版着色，并在流式失败且 0 Token 时隐藏 `in:0 out:0`。同时在 `proxy/translate.go` 为客户端传入的 `max_tokens` / `max_completion_tokens` 增加 `2048` 最小下限兜底，避免小请求触发上游默认思考模型的 `thinking_budget`（1024）校验报错。
  19. 质量与稳定性审计修复（针对已确认问题闭环）：
      - 统一首页与统计页口径：`internal/stats/overview.go` 改为按未命中新输入 `InputTokens`、净消耗 `TotalTokens` 与总上下文 `TotalContextTokens` 聚合（与 `aggregate.go` 一致）；`splitOutputTokens` 在 `reasoning > output` 脏数据时钳位为 `0 / output` 避免双计。
      - `internal/stats/store.go` 与 `internal/logging/store.go` 改用 `bufio.NewReaderSize` + `ReadBytes('\n')` 逐行流式解析并区分真实 I/O 错误，彻底解除 1–2 MiB 行长限制及日志静默截断。
      - `internal/models/catalog.go` 在 `models_current.json` 损坏时备份 `.corrupt`，优先回退读取 `models_previous.json`，再回退 `HardcodedCoreModels()`，并在桌面端通过 `LoadWarning()` 提示告警而不阻塞启动。
      - `internal/accounts/store.go` 修复 `Upsert` 更新已有账号时 `CreatedAt == 0` 死分支并保留原创建时间；`Remove` 改为先删除加密文件（仅忽略 `os.ErrNotExist`）再改内存和写 `index.json`，避免占用删除失败导致重启后孤儿文件复活账号。
      - `internal/proxy/server.go` 修复非流式在部分正文后出现上游错误仍回 `200` 与日志 `502` 冲突的问题；`internal/cc/client.go` 为 `CLIVersion` 读写补齐 `sync.RWMutex` 并发保护（`SetCLIVersion` / `cliVersion`）。
  20. 应用启动 `ready()` 时从仅刷新当前账号改为调用 `refreshAllQuotas()` 后台全量并发拉取全部账号配额，避免打开「账号与配额」页时未选中账户始终显示待刷新占位；并统一重构三列配额卡片排版（顶行统一「名称 + 剩余百分比」，底行统一「左美元余量 + 右重置倒计时」），同时在 `cc.QuotaInfo` 补充 `MonthlyResetAt`（解析 `/alpha/billing/subscriptions` 的 `currentPeriodEnd`）与 `FiveHourResetAt` 解析及无计时窗口的清晰状态提示。
  21. 实现 5 分钟周期的配额自动同步与事件协同刷新（`internal/proxy/server.go`、`internal/app/gui.go`）：新增 `proxy.Server.SetOnChatComplete` 回调，在常规对话受 5 分钟节流保护的前提下，遇到 `402/429` 超限报错无视冷却立即全量强制刷新；后台 1 分钟轻量检查配合 5 分钟周期全刷（窗口 `ResetAt` 到期补刷、切至「账号与配额」页或恢复窗口过期补刷，并在停留账号页时每分钟刷新倒计时）；账号卡片第 2 行右侧展示淡灰 `更新于 HH:MM:SS`，后台静默刷新期间保留旧进度条不隐藏并仅在异常时保留旧值提示 `刷新失败`；按批写入一条 `account.quota_sync` 汇总日志（自动刷新仅在配额变化或失败时落盘防刷屏，手动刷新与超限强制每次必记）。
  22. 将默认配置 `config.Default().AutoStartProxy` 由 `true` 调整为 `false`（保留「概览与设置」中的「启动时自动开启代理」开关，默认打开应用时代理保持停止，需用户手动点击「启动代理」后再监听）。
  23. 接入 Matt Pocock 工程技能套件（`/setup-matt-pocock-skills`）：确立本仓库的议题追踪为 GitHub Issues（`Hakutaku-02/command-code-proxy`，经 `gh` CLI），triage 五档标签沿用默认角色名并已全部在远端创建（`needs-triage`、`needs-info`、`ready-for-agent`、`ready-for-human`，`wontfix` 复用仓库原有标签），领域文档采用单上下文布局（根目录 `GLOSSARY.md` + `docs/adr/`）。本机已安装 GitHub CLI 2.106.0 并完成 `hakutaku-02` 账号登录。该套配置属于本机环境私有约定，`AGENTS.md` 与 `docs/agents/` 已写入 `.gitignore` 并从 Git 索引移除（磁盘文件保留），不入库、不参与版本分发。
  24. 修复安装版多次点击快捷方式出现多个实例的问题（`internal/app/gui.go`）：`Run()` 最开头先 `SetName(appName)` 再 `RequestSingleInstanceLock()`，第二次启动仅把命令行转发给已有实例后返回 false 并立即退出，避免多进程并发读写同一配置目录、日志文件与争抢 11459 端口；新增 `appName` 常量承载锁身份（刻意不复用 `displayName`，改品牌名不改变锁标识），并注册 `OnSecondInstance` 把已有窗口唤回前台、`showWindow` 补最小化还原。实机回归：连续三次启动后仅保留 1 个进程，第 2、3 次均在 82ms 内自行退出，`go test ./...` 全绿。
  25. 新增并美化根目录 `README.md`：采用居中 Logo/徽章/锚点导航头部、Mermaid 工作原理图、结构化表格（核心特性/五大桌面页签/默认模型/打包产物/数据路径）、折叠式目录树及 GitHub Alert 提示块，完整说明项目与产品显示名关系（`cmdc-proxy` / `Parcel`）、OpenAI 兼容接口能力、快速上手与已知限制。
  26. 对齐 `command-code@1.96.2` 迁移至 Command Code API v1，并补充 `403 upgrade_required` 运行期自动升级重放（`internal/config/config.go`、`internal/cc/client.go`、`internal/proxy/{translate,server}.go`、`internal/app/gui.go`）：将上游端点由 `/alpha/*` 迁至 `/v1/generate`、`/v1/whoami`、`/v1/billing/credits` 与 `/v1/billing/subscriptions`（支持 `orgId` 透传）；将最低/默认 CLI 版本基线升至 `1.96.0` / `1.96.2` 并统一以 `config.NormalizeSemver` / `config.CompareSemver` 自动抬升旧配置与跳过低于 `1.96.0` 的本机 CLI（启动探测仅升不降）；在代理服务端识别上游 `403 upgrade_required` 中的更高 `minVersion`，自动更新运行期配置、持久化写盘、记录 `proxy.version` 日志并重放当前请求一次；同时在 `/v1/generate` 补齐 `x-cli-surface: cli`、`memory: null`、UUID `threadId` 与上游 JSON 错误透传。
- **涉及的文件**：
  - `README.md`
  - `main.go`
  - `build.ps1`、`build/{portable,setup}/.gitkeep`
  - `internal/config/{config.go,config_test.go}`
  - `internal/accounts/{store.go,exec_windows.go,exec_other.go,store_test.go}`
  - `internal/models/{catalog.go,catalog_test.go}`
  - `internal/cc/{client.go,oauth.go,oauth_test.go}`
  - `internal/stats/{store.go,aggregate.go,overview.go,store_test.go}`
  - `internal/logging/{entry.go,store.go,store_test.go}`
  - `internal/proxy/{translate.go,server.go,server_test.go}`
  - `internal/app/{gui.go,model_picker.go,overview_charts.go,stats_view.go,logs_view.go,stats_view_test.go,logs_view_test.go}`
  - `go.mod`、`go.sum`、`.gitignore`、`STATUS.md`
  - `AGENTS.md`、`docs/agents/{issue-tracker,triage-labels,domain}.md`（本机私有，已由 `.gitignore` 排除入库）
- **接口契约变化**：外部 HTTP 接口无变化；上游客户端转发路径迁至 `/v1/*`（`memory: null`、UUID `threadId`、`x-cli-surface: cli`），`config.Normalize()` 会自动将低于 `1.96.0` 的已存 `command_code_version` 升至 `1.96.2` 并新增公开版本工具函数 `config.NormalizeSemver` / `config.CompareSemver`；`proxy.Server` 新增 `SetOnVersionUpgrade` 回调；内部 `proxy.Server.Snapshot()` 简化为仅返回 `Stats`，日志读写统一由 `logging.Store` 承载，回读历史日志文件时自动跳过不含 `kind` 的旧格式行。

## 三、已知风险点

1. Command Code `/v1/generate`、`/v1/billing/credits` 等属于非公开上游接口，且官方自 2026-12-15 起明确声明 `$1 Go` 套餐仅限官方客户端使用、禁止第三方代理/脚本（存在服务端风控拦截或后续再次变更协议字段的风险）；虽然本地网关已放宽请求体上限到 `128 MiB` 并兼容 `403 upgrade_required` 错误透传，极端超长上下文或套餐策略拦截仍可能被上游拒收（可在本地日志中直接查看 `request_bytes`、`stage` 与完整上游错误）。
2. 账号加密密钥依赖当前 Windows 机器标识（`MachineGuid` / `MachineID`），跨设备复制账号文件或系统重装后无法解密旧文件，需重新扫码/OAuth 登录。
3. 若接入完全不携带任何工作目录描述（也不传 `x-cwd`）且无 `system` 提示词的极简客户端，上游仍会按 `"."` 注入默认系统提示词（工作目录显示 `.`，不再泄露网关磁盘路径）。
4. 本次升级前遗留的不含 `kind` 字段的旧版 `.log` 行在启动回读「运行日志」界面时会被跳过（磁盘原文件仍保留，可手动查阅），新产生的请求、操作与系统事件均按新结构落盘。
5. 单实例锁由 mygo 的锁文件 + 本地 socket 实现，锁身份取自 `appName`。若覆盖升级时旧版（无锁）进程仍在运行，新版无法接管旧实例（安装器 `cmdc-proxy.nsi` 会先 `taskkill` 掉旧进程，实际影响极小）；若锁文件目录不可写，mygo 会退回「当单实例继续启动」，不会阻塞用户打开程序。

## 四、下次最该做的事

1. 重新运行 `.\build.ps1 -Target all` 产出包含 API v1 迁移、单实例修复与 `403 upgrade_required` 自动升级重放的便携版与安装包，实机验证：旧配置 `"command_code_version": "1.62.1"` 环境下可直接以 `1.96.2` 放行，窗口隐藏到托盘时点击快捷方式可唤回已有窗口且仅保留一个 `cmdc-proxy.exe`。
2. 关闭正在运行的 `cmdc-proxy.exe`（若有）后运行 `.\build.ps1` 重新编译双版本产物，实机验证界面 5 分钟同步、静默刷新、更新时间展示与代理默认关闭启动，再按需排期处理剩余理论/可选项（如 OAuth `/callback/complete` 的 `state` 校验、`gui.go` 托盘读取状态加锁）。
