<div align="center">
  <h1>AirGate OpenAI</h1>

  <p><strong>OpenAI / ChatGPT 原生网关插件</strong></p>

  <p>
    <a href="https://github.com/DevilGenius/airgate-openai/releases"><img src="https://img.shields.io/github/v/release/DevilGenius/airgate-openai?style=flat-square" alt="release" /></a>
    <a href="https://github.com/DevilGenius/airgate-openai/actions/workflows/ci.yml"><img src="https://img.shields.io/github/actions/workflow/status/DevilGenius/airgate-openai/ci.yml?branch=master&style=flat-square&label=CI" alt="ci" /></a>
    <a href="https://github.com/DevilGenius/airgate-openai/blob/master/LICENSE"><img src="https://img.shields.io/github/license/DevilGenius/airgate-openai?style=flat-square" alt="license" /></a>
    <img src="https://img.shields.io/badge/Go-1.25-00ADD8?style=flat-square&logo=go" alt="go" />
    <img src="https://img.shields.io/badge/React-19-61DAFB?style=flat-square&logo=react" alt="react" />
  </p>
</div>

---

AirGate OpenAI 不是又一个"OpenAI 转发服务"，而是 [airgate-core](https://github.com/DevilGenius/airgate-core) 的旗舰网关插件，也是 [airgate-sdk](https://github.com/DevilGenius/airgate-sdk) 的官方参考实现。它在一个 gRPC 子进程里同时承载：

- **OpenAI Responses / Chat Completions API** 转发（Codex 核心端点）
- **ChatGPT OAuth 浏览器授权账号** 接入（PKCE + WebSocket 桥接）
- **Images API** 生成与编辑

插件可以独立发版和装卸。标准协议之间的转换由 AirGate Core 的 `internal/bridge` 统一处理，不在插件内注册其他平台的入口。

## ✨ 核心特性

- **🔌 双账号类型** — `apikey`（任何 Responses 兼容服务）与 `oauth`（浏览器登录 ChatGPT，自动刷新 token），插件按账号类型选择上游协议
- **🌐 双协议入口** — 同一个 `/v1/responses` 同时支持 HTTP/SSE 与 WebSocket；OAuth 账号走 WebSocket 上行，再以 SSE 写回客户端
- **🧠 上下文裁剪** — 历史消息超窗时按规则截断，避免上游 400
- **🪄 系统提示词预设** — 内置 default / simple / nsfw / cc 四套 Codex 提示词，按账号选择
- **💼 账号前端 Widget** — 自带创建/编辑账号表单（OAuth 引导面板、字段提示、状态展示），由 core 自动嵌入管理后台
- **📦 一键发版** — git tag 触发 release workflow，矩阵构建 4 个平台（linux/darwin × amd64/arm64），自动注入版本号、上传 sha256

## 🧩 接入位置

```text
客户端 → Core 鉴权、路由、选择凭证 → Bridge 准备目标原生请求
       → SDK 执行契约 → OpenAI 插件 Execute → OpenAI / ChatGPT
客户端 ← Core 提交响应、结算 ← Bridge 响应投影 ← 原生响应和独立计量
```

`Describe()` 声明原生执行能力：API Key 支持 Chat、Responses 和 Images，OAuth 支持 Responses。`Execute()` 只执行所选线路的一次上游请求，不做跨平台模型猜测或切换线路。OAuth 的 WS/SSE、原生输出聚合和凭证处理留在插件。

## 🚦 路由

以下是 `metadata.go` 中的插件路由声明，不是 Core 发布的线路目录。

| 方法 | 路径 | 说明 |
|------|------|------|
| POST | `/v1/responses` | Responses API（Codex 核心端点）|
| POST | `/v1/chat/completions` | Chat Completions API |
| GET  | `/v1/models` | 模型列表 |
| POST | `/v1/images/generations` | Images API（文生图） |
| POST | `/v1/images/edits` | Images API（图生图 / 编辑） |
| WS   | `/v1/responses` | Responses API（WebSocket）|

另外提供不带 `/v1` 前缀的别名路由（`POST /responses`、`POST /chat/completions`、`GET /models`、`WS /responses` 等），方便客户端直接填站点根地址。

### 上下文压缩

压缩统一使用 Responses 原生协议：`POST /v1/responses`（或 `/responses`），
设置 `stream: true`、`store: false`，在完整 `input` 的末尾追加一个
`{"type":"compaction_trigger"}`。模型使用原始名称，例如 `gpt-5.6-sol`。

```json
{
  "model": "gpt-5.6-sol",
  "stream": true,
  "store": false,
  "input": [
    {"role": "user", "content": "保留这段会话的重要信息。"},
    {"type": "compaction_trigger"}
  ]
}
```

网关为压缩请求补齐 `x-codex-beta-features: remote_compaction_v2`，OAuth
WebSocket 会话也会协商此能力。客户端收集 `response.output_item.done` 中的
`compaction` 项并等待 `response.completed`；将返回的完整输出窗口连同新用户消息
作为下一轮 `input`，原样保留 `encrypted_content`。收到 HTTP 200 本身不表示压缩完成。

在原生执行接口 `Execute` 中，压缩和普通生成请求共用上下文超限判断。上游在生成前明确拒绝请求时，插件返回 `ContextExceeded`，由现有路由和尝试预算决定是否继续。插件不自行换模型，也不额外重发。单纯的 HTTP 413、输出达到 `max_output_tokens`、已经产生输出或用量，都不会触发该回退信号。

不再注册独立 `/responses/compact` 端点，也不再识别 `-openai-compact` 模型后缀。

## 请求与响应限制

- 生成请求体、非流式响应正文和单个流式事件上限均为 **112 MiB**。图片等内联媒体按 Base64 编码后的大小计入正文。
- 流式累计接收和发送上限默认为各 **384 MiB**。可通过插件配置 `stream_response_limit_mib` 调整为 112–4096 MiB；未设置或无效时使用默认值。该配置不改变正文上限。

## 🔑 账号类型

| Key | 标签 | 凭证字段 | 适用场景 |
|---|---|---|---|
| `apikey` | API Key | `api_key` + `base_url`（可选）| 所有提供 Responses 标准接口的服务 |
| `oauth`  | OAuth 登录 | `access_token` / `refresh_token` / `chatgpt_account_id`（授权后自动填充）| 浏览器登录 ChatGPT 个人账号 |

账号字段定义同样从 `metadata.go` 派生，通过 `Info()` 上报给 core，前端表单 Widget 自动渲染。

## 🛠 技术栈

| 层 | 技术 |
|---|---|
| 后端 | Go 1.27.3 · gRPC · gjson/sjson（零 struct）· gorilla/websocket |
| 前端 | React 19 · Vite · TypeScript（账号表单 Widget） |
| 插件协议 | hashicorp/go-plugin (gRPC) |
| 上游协议 | OpenAI Responses / Chat Completions · ChatGPT WebSocket |
| 发布 | GitHub Actions · 矩阵构建 4 平台二进制 · GitHub Release |

## 🚀 安装与开发

### 方式 1：安装到 core（推荐）

打开 core 管理后台 → **插件管理** → 三种方式任选：

```text
1. 插件市场 → 点击「安装」               （从 GitHub Release 自动拉取，匹配当前架构）
2. 上传安装 → 拖入二进制文件              （适合内部环境 / 自建二进制）
3. GitHub 安装 → 输入 DevilGenius/airgate-openai
```

market 会**定时从 GitHub API 同步**最新 release（默认 6h，使用 ETag 不消耗 API 配额），新 tag push 后通常几分钟内即可在市场看到。

### 方式 2：源码运行（开发）

需要 Go 1.27.3+、Node 22+，以及兄弟目录 [`airgate-sdk`](https://github.com/DevilGenius/airgate-sdk) 与 [`airgate-core`](https://github.com/DevilGenius/airgate-core)：

```bash
git clone https://github.com/DevilGenius/airgate-sdk.git
git clone https://github.com/DevilGenius/airgate-core.git
git clone https://github.com/DevilGenius/airgate-openai.git
cd airgate-openai

make install        # 装 web 依赖与 Go 模块
make build          # 完整构建：web/dist → backend/webdist → bin/gateway-openai
make manifest       # 重新生成 plugin.yaml
make ci             # 与 CI 完全一致的本地检查（lint + test + vet + build）
```

把本插件以 dev 模式挂到 core，热重载不重启 core：

```yaml
# airgate-core/backend/config.yaml
plugins:
  dev:
    - name: gateway-openai
      path: /absolute/path/to/airgate-openai/backend
```

然后 `cd airgate-core/backend && go run ./cmd/server`，core 会通过 `go run .` 启动本插件，握手 gRPC，依次调用 `Init → Start → RegisterRoutes`。

### 方式 3：不依赖 core 的端到端调试

```bash
cd backend && go run ./cmd/devserver   # 启动本地 devserver（模拟 core）
cd backend && go run ./cmd/chat        # 启动交互式测试客户端（SSE / WS 双协议）
```

更多命令见 `make help`。

## 🏗 项目结构

```text
airgate-openai/
├── backend/                              # Go 后端（插件主体）
│   ├── main.go                           # gRPC 插件入口
│   ├── cmd/
│   │   ├── chat/                         # 交互式测试客户端（SSE / WS 双协议）
│   │   ├── devserver/                    # 开发服务器（模拟 core）
│   │   └── genmanifest/                  # plugin.yaml 生成器
│   └── internal/
│       ├── gateway/                      # 网关核心逻辑
│       │   ├── gateway.go                # GatewayPlugin 接口实现
│       │   ├── metadata.go               # 插件元信息（运行时单源）
│       │   ├── execution.go              # 原生执行能力声明及 API Key 执行
│       │   ├── execution_oauth.go        # Codex OAuth 原生传输
│       │   ├── execution_usage.go        # 原生用量解析
│       │   ├── execution.go              # Describe / Execute 单次执行
│       │   ├── request.go                # 请求检测、URL 构建、预处理
│       │   ├── stream.go                 # SSE 流式响应处理
│       │   ├── ws.go / ws_handler.go     # WebSocket 连接与事件解析
│       │   ├── transport_pool.go         # HTTP transport 复用池
│       │   ├── headers.go                # 认证头、白名单、Codex 标识
│       │   ├── oauth.go / oauth_handler.go # OAuth 授权流程（PKCE）
│       │   └── assets.go                 # WebAssetsProvider，embed webdist
│       ├── model/registry.go             # 集中模型规格定义（含单价）
│       └── resources/                    # 嵌入资源（系统提示词预设）
├── web/                                  # 前端（账号表单 Widget）
│   └── src/components/AccountForm.tsx
├── .github/workflows/
│   ├── ci.yml                            # push/PR 触发，复用 make ci
│   └── release.yml                       # v* tag 触发，矩阵构建 4 平台二进制
├── plugin.yaml                           # genmanifest 自动生成
└── Makefile
```

## 🔧 设计要点

- **`metadata.go` 是运行时真相**，`plugin.yaml` 仅为分发产物（`make manifest` 重生）。账号表单、路由、模型列表、依赖声明全部从 `metadata.go` 派生
- **计量与协议分离**：按实际原生响应提取用量，不根据客户端看到的转换结果计费。
- **transport 复用**：HTTP transport 由 `transport_pool` 按 base_url 分桶，避免每次都新建连接
- **版本单一来源**：`PluginVersion` 是 `var`，发版时由 `-ldflags` 在编译期注入 git tag —— git tag = release 版本 = 已安装 tab 显示的版本，永不偏离

## 📦 发版

正式发版**只需要打 git tag，不要手工改版本号字段**：

```bash
git tag v0.2.0
git push origin v0.2.0
```

[release.yml](.github/workflows/release.yml) 会自动：

1. 矩阵构建 4 个平台二进制（linux/darwin × amd64/arm64）
2. 通过 `-ldflags "-X .../gateway.PluginVersion=${version}"` 把 git tag（去掉 `v` 前缀）注入到二进制
3. 上传到 GitHub Release，资产命名 `gateway-openai-{os}-{arch}`，附带 `.sha256`
4. airgate-core 插件市场会通过 GitHub API 自动同步新版本

## 🤝 贡献 / 反馈

- Bug / Feature: [Issues](https://github.com/DevilGenius/airgate-openai/issues)
- 主仓库: [airgate-core](https://github.com/DevilGenius/airgate-core)
- 插件 SDK: [airgate-sdk](https://github.com/DevilGenius/airgate-sdk)

## 📜 License

MIT — 详见 [LICENSE](LICENSE)。
