# Loomy 客户端 2.0.0 规格迁移：逐字段核对报告

> 核对对象：本机已安装的官方客户端 `Loomy.app` 2.0.0（`com.loomy.desktop`，Electron，`loomy-desktop-v2`）
> 对比基线：loomy2api-panel `2e01c49`（按 0.9.38 逆向）
> 生成方式：静态解包 `Resources/app` + 用真实账号对上游做契约探针（2026-12-12）
> 修订：2026-12-16 补充 2.0 每日积分 workspace 端点（`auth/points-summary` / `points/daily-check-in`）
> 结论：**旧通道整体兼容，2.0 新增能力需补齐；有三处需要修正。**

---

## 0. 结论摘要

| 类别 | 项 | 判定 |
|---|---|---|
| 账号服务 | 9 行 `stringToSign` HMAC-SHA1 | **不变** ✅ |
| 账号服务 | `appid=GM3LOOMY` / `modelid=Web` / `devid=web` / `ua` / `version=1.0.0` | **不变**（已从 2.0.0 代码取证，非推测） |
| 账号服务 | Base URL `account.xfinfr.com` | **不变**，实测签名通过、`getPuKey` 返回 200 |
| 模型网关 | Base `loomyad.xunfei.cn/api/v1` | **不变** |
| 模型网关 | `Authorization: Bearer` + `token` 双写 + `traceparent` | **不变** |
| 模型网关 | 归属头 `ChatId/MsgId/TurnId/X-Loomy-Request-Purpose` | **不变** |
| 模型网关 | `loomy-version` 头 | **2.0 已移除**；网关仍接受（探针 OLD=200），保留向后兼容 |
| 模型网关 | 新增 `X-Loomy-Client: loomy-desktop/2.0.0` | **新增**，仓库未声明 |
| 模型网关 | 新增 `X-Loomy-Kernel`（如 `pi/1.4.0`） | **新增**，仓库未声明 |
| 模型网关 | 新增 `X-Loomy-Device-Token` + `X-Loomy-Risk-Authorized` | **新增**（可选，缺失不阻塞，作者原话） |
| 模型网关 | 新增 `X-Loomy-Device-ID` | **新增**（格式 `^[A-Za-z0-9][A-Za-z0-9._~-]{0,63}$`） |
| 模型网关 | 新增 `X-Loomy-Billing-Idempotency-Key` | **新增**（kb.audio / kb.vision 用） |
| 模型网关 | `/desktop/models` | **新增端点**，仓库仍在用 `/models` ⚠️ |
| 积分 | `GET /points/records` | **不变**（探针旧新契约均 200） |
| 积分 | `points/activation`、`points/first-login` 等 | 2.0 代码中已无 → 旧能力，实测仍在 |
| 积分 | `GET /api/workspace/auth/points-summary`、`POST /api/workspace/points/daily-check-in` | **2.0 新增（2026-12-16 修订）**：2.0 的每日积分走 workspace 域，`daily` 初始 0、须 `daily-check-in` 领取；已接入 `upstream.WorkspaceSummary` / `DailyCheckIn`（见 `PROTOCOL.md` §5.3） |
| 版本 | `/api/v1/version/check` | **不变**，实测 `version=0.9.38` 返回“有更新，需升到 2.0.0” |

**需要修正的三处**：
1. `PROTOCOL.md` / `config.go` 注释与默认值把基准钉死在 0.9.38 → 更新为 2.0.0，并把 `loomy-version` 默认值对齐新客户端。
2. 模型目录请求应优先使用 2.0 客户端的 `/desktop/models`，保留 `/models` 作为回退（实测两者 200，但 `/models` 在 2.0.0 客户端中已不再被调用）。
3. 请求头应补齐 2.0 的身份头（`X-Loomy-Client` / `X-Loomy-Kernel` / 设备头），并做成可配置，便于后续服务端做设备级风控时平滑跟随。

---

## 1. 逐字段比对

### 1.1 账号服务签名（`internal/account/signer.go`）

| 字段 | 0.9.38 (仓库) | 2.0.0 (客户端源码) | 结论 |
|---|---|---|---|
| 算法 | HMAC-SHA1 | `createHmac('sha1', accessKeySecret)` | 一致 |
| 编码 | base64 | `.digest('base64')` | 一致 |
| stringToSign 行数 | 9 行 | 固定 9 行数组 join | 一致 |
| 方法 | `METHOD` | `'POST'`（固定） | 一致 |
| 路径 | 逐段 RFC3986 + `!'()*` | 逐段 encodeURIComponent + `!'()*` 大写 hex | 一致 |
| query | 排序拼接 | 空串（客户端不传 query） | 一致（兼容） |
| Content-MD5 | base64(md5(body)) | `createHash('md5').update(body).digest('base64')` | 一致 |
| Content-Type | `application/json` | 固定 | 一致 |
| Date | RFC1123 GMT | `toUTCString()` | 一致 |
| Nonce | UUID | `randomUUID()` | 一致 |
| SignedHeaders / Canonicalized | 空串 ×2 | `'' , ''` | 一致 |
| Authorization 形态 | `account <ak>:<sig>` | 同 | 一致 |
| 附带头 | Date/Nonce/Content-Type/Content-MD5 | 同上 + `Accept: application/json` | 一致（仓库缺 Accept，不影响签名） |

**独立运算校验**：在 Node 中用 2.0.0 的同名函数 `accountHeaders()` 重新计算，取一组固定输入与 Go 实现的结果比对（见 `internal/account/signer_test.go` 新增的 `TestSignerGolden`）。

### 1.2 账号请求信封（`internal/account/account.go`、`caccount-transport.js#base()`）

| 字段 | 仓库 | 2.0.0 | 结论 |
|---|---|---|---|
| `appid` | `GM3LOOMY` | `config.appId`（由 native client 注入） | 需确认取值，见 1.2 注 |
| `modelid` | `Web` | `'Web'` | 一致 |
| `version` | `1.0.0` | 构造参数默认 `'1.0.0'`；交易 client 用 `0.1.0` | 一致 |
| `devid` | `web` | `'web'` | 一致 |
| `ua` | `Loomy\|Desktop\|Electron\|macOS` | 模板按平台生成，darwin→`macOS` | 一致 |
| `traceid` | 32 hex | `randomUUID().replaceAll('-','')` | 一致 |
| 外层结构 | `{base, param}` | `{base, ...{param}}` | 一致 |

> 注：smart trade client 使用 `appid: config.appId` + `x-caccount-session` 头，表示 2.0 的账号服务仍以 `appid` 区分应用；模型侧账号信封未变更，实测签名通过。

### 1.3 模型网关请求头（`internal/upstream/client.go#Headers`）

| 头 | 仓库 | 2.0.0 客户端 | 网关实测 | 行动 |
|---|---|---|---|---|
| `Accept` | ✅ | ✅ | — | 保持 |
| `Content-Type` | ✅ | ✅ | — | 保持 |
| `Authorization: Bearer` | ✅ | ✅ | 200 | 保持 |
| `token` | ✅ | ✅（native 业务层） | 200 | 保持 |
| `traceparent` | ✅ | ✅ | 200 | 保持（缺失会挂死） |
| `loomy-version` | ✅ 默认 0.9.38 | ❌ 已移除 | 仍接受 | 保留，默认改为 2.0.0 口径（见 §2.2） |
| `X-Loomy-Client` | ❌ | ✅ `loomy-desktop/<ver>` | 未验证影响 | **新增**，默认 `loomy-desktop/2.0.0`，可配 |
| `X-Loomy-Kernel` | ❌ | ✅ `pi/1.4.0` 等 | 未验证影响 | **新增**，可配（默认空） |
| `X-Loomy-Device-ID` | ❌ | ✅ | 未验证影响 | **新增**，可配（默认空） |
| `X-Loomy-Device-Token` | ❌ | ✅（证据缓存命中时） | 缺失不阻塞 | 可选，暂不默认发送 |
| `X-Loomy-Risk-Authorized` | ❌ | ✅（随 token） | 同上 | 可选，暂不默认发送 |
| `X-Loomy-Billing-Idempotency-Key` | ❌ | ✅（kb.audio/kb.vision） | — | 仅媒体类接口用，本次不迁移 |
| `ChatId` / `MsgId` / `TurnId` | ✅ | ✅ | 200 | 保持 |
| `X-Loomy-Request-Purpose` | ✅ | ✅ | 200 | 保持 |
| 反欺诈：客户端会剥离 | — | `x-loomy-device-token`、`x-loomy-risk-authorized`、`x-loomy-operation-key` | — | 记录到文档 |

### 1.4 端点

| 端点 | 仓库 | 2.0.0 客户端 | 探针结果 | 行动 |
|---|---|---|---|---|
| `GET /api/v1/models` | ✅ | ❌ 不再调用 | 200 | 降为回退 |
| `GET /api/v1/desktop/models` | ❌ | ✅ `NativeOfficialModelClient` | 200（返回 reasoning_efforts / default_reasoning_effort） | **新增为首选** |
| `POST /api/v1/chat/completions` | ✅ | ✅ | 200 | 保持 |
| `GET /api/v1/points/records` | ✅ | ✅ | 200 | 保持 |
| `POST /api/v1/points/activation` | ✅ | ✅ | 见 1.6 | 保持 |
| `POST /api/v1/points/first-login` | ✅ | ✅ | 见 1.6 | 保持 |
| `POST /api/v1/search/tencent` | ✅ | ✅ | — | 保持 |
| `GET /api/v1/version/check` | — | ✅ | 200 | 新增约定，文档化 |
| `POST /api/v1/images/generations` | — | ✅ | — | 本次不迁移 |

### 1.5 协议与字段（请求体）

| 能力 | 仓库 | 2.0.0 | 结论 |
|---|---|---|---|
| 默认协议 | openai_chat | `openai-chat` | 一致 |
| 协议集合 | chat | `openai-chat / openai-responses / anthropic-messages / google-generative-ai` | 多协议属于面板已支持范畴，不涉及本次变更 |
| reasoning | `reasoning_efforts` / `default_reasoning_effort` | `/desktop/models` 显式返回 | 目录解析需兼容 |
| 图像模型 | `type=image` | 额外 `imageApi=official-images`、`X-Loomy-Request-Purpose: image_generate/image_edit` | 已知，不迁移 |

### 1.6 未覆盖能力（记录暂不迁移）

- 设备证据获取：`/auth/desktop/device-evidence` + 腾讯 SDK，需要用户交互与浏览器隐藏窗口，自动化风险高，且缺失不算失败。
- 官网登录（workspace）：2.0 新增 `authProtocol=workspace`，是**客户端自身登录**路径；网关用账号+密码走旧通道，不受影响。但需在文档中标注“官网登录为 2.0 新增，不属于账号池通道”。
- 多媒体计费幂等键、视频/语音接口。

---

## 2. 迁移方案

### 2.1 配置层（`internal/config`）
- 注释与版本基准从 `0.9.38` → `2.0.0`
- `DefaultLoomyVersion` 保留但默认改为 `2.0.0`（客户端已不发此头，网关仍接受；保留是为了兼容旧部署）
- 新增可配置项：
  - `x_loomy_client`（默认 `loomy-desktop/2.0.0`）
  - `x_loomy_kernel`（默认空）
  - `x_loomy_device_id`（默认空，格式校验）

### 2.2 请求头（`internal/upstream/client.go#Headers`）
- 新增上述 2.0 头，仅在非空时发送
- `Headers` 保持向后兼容，单测覆盖“旧头不变 / 新头可配 / 空值不发送”

### 2.3 模型目录（`internal/upstream/client.go`）
- `ListModels` 先请求 `/desktop/models`，非 200 或结构不符时回退 `/models`
- 解析逻辑复用现有（两个端点字段同源）
- 记录：2.0.0 对话模型目录响应含 `reasoning_enabled` / `reasoning_catalog_version`

### 2.4 文档（`docs/PROTOCOL.md`）
- 顶部版本基准改为 `2.0.0`，附本报告链接
- 新增 §2.1 身份头、§1 端点表更新、§7 版本检查
- 标注 `loomy-version` 的迁移建议（网关已不接受时再移除）

### 2.5 兼容策略
- 所有新字段为空 → 行为与改动前完全一致（零回归）
- `/desktop/models` 失败 → 自动回退 `/models`
- 旧配置仍可运行

---

## 3. 验收标准

| # | 验收项 | 方式 |
|---|---|---|
| 1 | 全部单测通过 | `go test ./...` |
| 2 | 签名与 2.0.0 算法一致 | 固定向量的金标准测试 |
| 3 | 头：默认仅发送旧头；配置后发送 2.0 头 | `TestHeadersCompatibility` |
| 4 | 目录：`/desktop/models` 优先，失败回退 | `TestListModelsDesktopFirst` |
| 5 | 用真实账号连通 | 容器中 `models` + `chat/completions` 探针 |
| 6 | 网关面板启动正常 | 构建镜像 → 启动 → `/healthz` |
| 7 | 端到端对话 | 通过网关调用 `/v1/chat/completions` |
| 8 | 文档同步 | `PROTOCOL.md` 版本基准与字段表 |
