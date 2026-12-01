<div align="center">

<img src="design/icon/out/final_180/cmdc-proxy-256.png" alt="Parcel Logo" width="84" />

<h1>Parcel</h1>

<p>
  <strong>面向 Windows 的轻量原生桌面 AI 代理网关</strong><br />
  将标准 OpenAI 客户端请求无缝转译至 Command Code 上游，自带原生桌面界面与系统托盘管理
</p>

<p>
  <img src="https://img.shields.io/badge/Go-1.27.4-00ADD8?style=flat-square&logo=go&logoColor=white" alt="Go 1.27.4" />
  <img src="https://img.shields.io/badge/Platform-Windows-0078D6?style=flat-square&logo=windows&logoColor=white" alt="Windows" />
  <img src="https://img.shields.io/badge/UI-MyGo%20Native-2563EB?style=flat-square" alt="MyGo Native UI" />
  <img src="https://img.shields.io/badge/API-OpenAI%20Compatible-10B981?style=flat-square" alt="OpenAI Compatible" />
</p>

<p>
  <a href="#工作原理">工作原理</a> ·
  <a href="#核心特性">核心特性</a> ·
  <a href="#桌面端功能">桌面端功能</a> ·
  <a href="#快速上手">快速上手</a> ·
  <a href="#打包与发布">打包与发布</a> ·
  <a href="#数据路径与环境变量">数据路径</a> ·
  <a href="#注意事项与已知限制">注意事项</a>
</p>

</div>

> [!NOTE]
> **名称说明**：代码仓库、Go 模块与可执行文件名均为 `cmdc-proxy`；桌面窗口、系统托盘与安装程序中的产品显示名为 **Parcel**。两者共用同一套本机配置与账号数据。

---

## 工作原理

```mermaid
flowchart LR
    Client["OpenAI 兼容客户端<br/>(任意工具 / IDE 插件)"]
    subgraph Parcel["Parcel 本地网关 (127.0.0.1:11459)"]
        GW["协议转译层<br/>/v1/models · /v1/chat/completions"]
        Guard["白名单放行 · 自动注入凭据<br/>工作目录嗅探 · 128 MiB 限额"]
        UI["原生桌面端 & 系统托盘<br/>配额同步 · 用量统计 · 运行日志"]
        GW --> Guard
        Guard -. 事件/日志 .-> UI
    end
    Upstream["Command Code 上游<br/>/alpha/generate · /alpha/billing/*"]

    Client -- "OpenAI 协议 (占位 API Key)" --> GW
    Guard -- "上游封包 + 当前账号凭据" --> Upstream
    Upstream -- "SSE 流式 / JSON + 用量缓存" --> Client
```

---

## 核心特性

| 维度              | 能力说明                                                                                                  |
|:--------------- |:----------------------------------------------------------------------------------------------------- |
| **OpenAI 兼容网关** | 仅开放 `GET /v1/models` 与 `POST /v1/chat/completions`，已启用 CORS；请求体上限 `128 MiB`（超限明确返回 `413`）。            |
| **流式与工具调用**     | 完整支持 SSE 流式输出与普通 JSON 返回；自动规范化结束原因（如 `tool-calls` → `tool_calls`），过滤上游内部片段防止工具参数 JSON 漏入正文。           |
| **精确用量与缓存**     | 向客户端完整回传输入/输出 Token、缓存读取 Token（`prompt_tokens_details.cached_tokens`）与思考输出 Token（`reasoning_tokens`）。 |
| **免客户端填真密钥**    | 客户端只需填写任意非空占位 API Key（如 `sk-local`），由网关在转发时自动注入当前激活账号的真实凭据。                                           |
| **真实工作目录嗅探**    | 优先读取请求头或查询参数 `x-cwd` / `cwd`；未提供时自动从提示词文本提取项目路径，提取不到则回退为 `.`，不泄露网关自身路径。                               |
| **加密账号池与配额同步**  | 兼容原版 `cmdc-pak` AES-256-GCM 加密账号池，支持浏览器一键 OAuth 登录与多账号切换；支持 5 分钟周期同步、窗口到期补刷及 `402/429` 超限即时强制刷新。      |

---

## 桌面端功能

基于 Go 与 [`github.com/egoist/mygo`](https://github.com/egoist/mygo) 构建的原生桌面窗口，支持关闭时最小化到系统托盘，内置 5 个功能页：

| 页面        | 主要功能                                                                                                                                                                                             |
|:--------- |:------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| **概览与设置** | 一键启停代理并复制接入地址；切换 **24 小时 / 7 天** 查看请求数、Token 吞吐、缓存命中率与已放行模型数；内置固定 **30 天日历热力图** 与 **Token 消耗折线面积图**；可配置监听地址、端口（默认 `127.0.0.1:11459`）、启动自动开代理（默认关闭）、关闭最小化到托盘（默认开启）及 Command Code CLI 版本号（支持自动探测）。 |
| **数据统计**  | 基于本地持久化 `usage_events.jsonl`，提供 Token 全景构成与趋势柱状图、缓存命中率趋势、模型与项目工作目录拆解、高消耗请求 Top 10 及请求健康摘要（不记录也不区分账号）。                                                                                            |
| **模型配置**  | 采用白名单放行机制，未放行模型返回 `400 model_not_allowed`；支持拉取官网 Go 订阅模型目录缓存（`models_cache.json`），在多选浮窗中搜索并批量添加、批量放行/禁用、批量删除，或一键回退至上一次保存的配置（`models_previous.json`）。                                             |
| **账号与配额** | 浏览器一键 OAuth 回调登录与多账号切换；三列仪表板直观展示**月度额度、5 小时窗口与周窗口**剩余百分比、美元余量及重置倒计时，后台静默刷新不闪烁。                                                                                                                   |
| **运行日志**  | 统一时间线展示网关启停、配置操作、配额同步与每次请求的耗时、状态码、字节数、处理阶段及上游报错（不记录 API Key 与消息正文）；支持按类别与异常筛选，按天切分、单文件满 `20 MiB` 自动分片，自动保留最近 14 天。                                                                               |

---

## 快速上手

### 1. 源码运行与测试

环境要求：**Go 1.27.4**（见 [`go.mod`](go.mod)），主要面向 Windows 桌面环境。

```powershell
# 启动原生桌面端
go run .

# 运行全部单元测试
go test ./...
```

### 2. 登录账号并启动代理

1. 启动程序后，进入 **账号与配额** 页通过浏览器登录至少一个 Command Code 账号（若本机已有 `%AppData%\cmdc-pak` 账号池，会自动加载）。
2. 在 **概览与设置** 页点击 **启动代理**（默认打开程序后代理保持停止，也可在该页开启「启动时自动开启代理」）。

### 3. 接入 AI 客户端

在任意支持 OpenAI 接口的客户端中填入以下参数：

| 配置项          | 填写值                                                                                |
|:------------ |:---------------------------------------------------------------------------------- |
| **Base URL** | `http://127.0.0.1:11459/v1`                                                        |
| **API Key**  | 任意非空字符串（例如 `sk-local`）                                                             |
| **可选透传参数**   | HTTP Header 或 Query 传入 `x-cwd` / `cwd`（工作目录）与 `x-session-id` / `session_id`（会话 ID） |

快速连通性测试：

```powershell
curl http://127.0.0.1:11459/v1/models -H "Authorization: Bearer sk-local"
```

#### 默认内置放行模型

首次启动默认内置并放行以下 3 款核心模型，更多模型可在 **模型配置** 页从官网目录拉取后按需添加：

| 模型 ID                             | 显示名称                       | 上下文窗口     | 最低订阅档位          |
|:--------------------------------- |:-------------------------- | ---------:|:--------------- |
| `deepseek/deepseek-v4.1-flash`    | DeepSeek V4.1 Flash 1017   | 1,000,000 | `individual-go` |
| `xiaomi/mimo-v2.6-flash`          | MiMo V2.6 Flash            | 1,048,576 | `individual-go` |
| `meta/muse-spark-1.3-contributor` | Muse Spark 1.3 Contributor | 1,048,576 | `individual-go` |

---

## 打包与发布

仓库根目录提供 [`build.ps1`](build.ps1)，用于构建独立便携版与 Windows 安装程序，完整说明见 [docs/打包与发布.md](docs/打包与发布.md)。

**构建依赖**：**Go 1.27.4+**、**windres**（MinGW-w64，用于嵌入图标资源）、**makensis**（NSIS 3.x，仅构建安装包时需要）。

```powershell
# 同时构建便携版与 Windows 安装包（默认）
.\build.ps1

# 仅构建便携版 -> build\portable\cmdc-proxy.exe
.\build.ps1 -Target portable

# 仅构建安装包 -> build\setup\cmdc-proxy-setup-1.0.0.exe
.\build.ps1 -Target setup -Version 1.0.0
```

| 产物形态    | 输出路径                                    | 日志默认目录                           | 说明                                                             |
|:------- |:--------------------------------------- |:-------------------------------- |:-------------------------------------------------------------- |
| **便携版** | `build\portable\cmdc-proxy.exe`         | `<exe目录>\logs`（不可写时回退系统目录）       | 绿色单文件，双击即用                                                     |
| **安装版** | `build\setup\cmdc-proxy-setup-<版本>.exe` | `%LocalAppData%\cmdc-proxy\logs` | 安装至 `%LocalAppData%\Programs\cmdc-proxy`，无需管理员权限；卸载时询问是否保留账号数据 |

---

## 数据路径与环境变量

| 类别            | 默认路径                             | 覆盖用环境变量               | 说明                                                                                             |
|:------------- |:-------------------------------- |:--------------------- |:---------------------------------------------------------------------------------------------- |
| **配置与账号目录**   | `%AppData%\cmdc-pak`             | `CMDC_PAK_CONFIG_DIR` | 存放 `proxy_gui_config.json`、`models_*.json`、`usage_events.jsonl` 及加密账号池 `commandcode_accounts\` |
| **日志目录（安装版）** | `%LocalAppData%\cmdc-proxy\logs` | `CMDC_PROXY_LOG_DIR`  | 按天与 `20 MiB` 分片的 JSONL 运行日志                                                                    |
| **日志目录（便携版）** | `<exe目录>\logs`                   | `CMDC_PROXY_LOG_DIR`  | 在 exe 同级目录旁放置空文件 `.portable` 可强制启用便携模式                                                         |

---

## 仓库结构

<details>
<summary>点击展开查看完整目录树</summary>

```text
cmdc-proxy/
├── main.go                     # 程序入口，启动桌面应用
├── build.ps1                   # 便携版与 NSIS 安装包构建脚本
├── build/
│   ├── icon/                   # Windows 图标与资源脚本 (.ico / .rc)
│   └── installer/              # NSIS 安装器脚本 (cmdc-proxy.nsi)
├── design/icon/                # 托盘与软件图标设计生成工具及定稿资产
├── docs/
│   └── 打包与发布.md            # 构建产物、改名约定与安装包验证记录
└── internal/
    ├── config/                 # 网关配置读写与配置/日志目录解析
    ├── accounts/               # AES-256-GCM 加密账号池管理与机器指纹密钥派生
    ├── models/                 # 模型白名单、双配置轮转与官网 Go 目录缓存
    ├── cc/                     # Command Code 上游请求、本地 OAuth 回调与配额查询
    ├── stats/                  # 请求事件 JSONL 存储与多维度图表聚合
    ├── logging/                # 按天分片与 14 天清理的结构化 JSONL 日志存储
    ├── proxy/                  # OpenAI 协议适配、请求校验与本地 HTTP 服务
    └── app/                    # MyGo 原生桌面界面、系统托盘与后台定时同步
```

</details>

---

## 注意事项与已知限制

> [!WARNING]
> **无客户端鉴权（请勿直接暴露到公网）**：网关默认仅监听 `127.0.0.1`，不校验客户端传入的 API Key。若将监听地址改为局域网 IP 或 `0.0.0.0`，同一网络下的其他设备均可直接调用接口并消耗账号额度。

- **账号文件不可跨设备迁移**：账号凭据使用 AES-256-GCM 加密，密钥绑定当前设备指纹（优先通过 `wmic csproduct get UUID` 获取，失败时回退至主机名与用户名组合）。复制到其他电脑或重装系统后无法解密旧数据，需重新登录。
- **上游接口稳定性**：网关对接的 `/alpha/generate`、`/alpha/billing/*` 等为 Command Code 非公开客户端接口，若上游变更字段结构，需同步更新协议转换与配额解析逻辑。
- **不写入开机自启**：`AutoStartProxy` 仅控制「打开软件后是否自动启动代理监听」，软件不会向 Windows 注册表写入开机启动项。
