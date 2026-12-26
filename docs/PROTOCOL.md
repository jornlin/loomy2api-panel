# 逆向协议参考（Loomy / 讯飞）

本文档描述本项目所依赖的上游协议形态，供互操作与学习使用。
内容来自对官方 Loomy 桌面客户端（Electron，**基准版本 `2.0.0`**）行为的观察与公开参考实现，
**与讯飞无任何关联**。

> 版本基准历史：`0.9.38`（2026-10 逆向）→ `2.0.0`（2026-12-12 核验）。
> 从 0.9.38 到 2.0.0 的逐字段比对、差异清单与迁移决策见
> [`CLIENT-2.0-MIGRATION.md`](./CLIENT-2.0-MIGRATION.md)。概要：账号签名、请求信封、
> 鉴权头、归属头、积分端点全部**未变**；2.0.0 去掉了 `loomy-version` 请求头、
> 新增三个可选身份头，模型目录新增 `GET /desktop/models`。

> 本仓库只描述**协议结构**（端点、鉴权形状、请求/响应字段）。
> 客户端内置的签名常量在 `internal/config` 里作为可覆盖的默认值存在，
> 可在 `config.json` 的 `access_key_id` / `access_key_secret` 中替换为你自己客户端的值。

---

## 1. 组件与端点

| 组件 | Base URL | 用途 |
|---|---|---|
| 模型网关 | `https://loomyad.xunfei.cn/api/v1` | OpenAI 兼容模型访问（`/chat/completions`、`/desktop/models`（2.0，首选）、`/models`（旧，回退）、`/embeddings`、`/images/generations`、`/search/tencent`、`/points/records`） |
| 账号服务 | `https://account.xfinfr.com` | 登录、签发 session、用户信息 |
| 交易服务 | `https://trade.xfinfr.com` | 支付（本项目不用） |
| Nexus 网关 | `wss://dispatch-nexus.xfinfr.com/ws/loomy` | 远控长连（本项目不用） |
| 官网 / 微信回调 | `https://loomy.xunfei.cn` | 微信扫码回调域 |

## 2. 鉴权模型

模型网关用 **登录态本身** 作为 Bearer token，不发放独立 API key：

```
Authorization: Bearer <session>
token: <session>                      # 双写，上游两种拼写都接受（0.9 端点必带；2.0 端点默认不发）
traceparent: 00-<32 hex>-<16 hex>-01  # 必需；缺失会让上游挂死到超时
loomy-version: 2.0.0                  # 仅做存在性检查；2.0.0 客户端已不发此头（legacy_headers=true 才发）
Content-Type: application/json
```

可选的归属头（影响服务端积分记账）：`ChatId`、`MsgId`、`TurnId`、
`X-Loomy-Request-Purpose`（取值如 `chat.message`、`chat.title`、`kb.embed`、
`image.generate`、`search.web` 等）。

- **双写 `Authorization` 与 `token`**：客户端 provider 配置里是 `useSessionAuth: true`，
  网关两种拼写都认，所以本项目两个都发。
  实测（2026-12-26）：0.9 时代的 `points/*`、`onboarding/*`、`/models` 端点**只认 `token` 头**
  （只发 `Authorization: Bearer` 会回 `{"code":"100002","desc":"缺少 token"}`）；
  2.0 端点（`chat/completions`、`desktop/models`、workspace `points-summary`）只认 Bearer。
  本项目：`legacy_headers=false`（默认）时仍对 0.9 端点单独补 `token` 头，2.0 端点保持只发 Bearer。
- **`traceparent` 不能省**：实测缺失时请求会挂到超时而不是快速报错，
  这是最容易踩的坑。本项目每个请求都重新生成。

### 2.1 2.0.0 身份头（2026-12-12 客户端源码核对，实测旧新契约均 200）

2.0.0 客户端不再发送 `loomy-version`，改为声明“我是谁”：

| 头 | 客户端行为 | 本项目默认 | 配置项 |
|---|---|---|---|
| `X-Loomy-Client` | 每个核心请求都带 `loomy-desktop/<版本>` | `loomy-desktop/2.0.2`（对齐当前桌面端） | `x_loomy_client` / `LOOMY_CLIENT_IDENTITY` |
| `X-Loomy-Kernel` | 仅官方模型代理带，值形如 `pi/1.4.0` | 空（不发） | `x_loomy_kernel` / `LOOMY_KERNEL_IDENTITY` |
| `X-Loomy-Device-ID` | 绑定设备时带，`^[A-Za-z0-9][A-Za-z0-9._~-]{0,63}$` | 空（不发） | `x_loomy_device_id` / `LOOMY_DEVICE_IDENTITY` |
| `X-Loomy-Device-Token` `X-Loomy-Risk-Authorized` | 设备证据缓存命中时随执行请求带；缺失**不阻塞** | 不发送 | — |
| `X-Loomy-Billing-Idempotency-Key` | 仅 `kb.audio` / `kb.vision` 计费接口 | 不发送 | — |

客户端在转发给非官方服务商时会剥离 `X-Loomy-Client` / `X-Loomy-Kernel`，
以及 `x-loomy-device-token`、`x-loomy-risk-authorized`、`x-loomy-operation-key`。
本项目只在直接打官方网关的请求上发送这些头，且任一项为空即不发，行为与 1.x 一致。

### 登录态生命周期

- 有效期 **14 天**（客户端登录时显式申请 `expire=1209600`）；
- **没有 refresh token**，过期只能重新登录；
- 因为密码登录可全自动，所以「存手机号 + 密码」是无人值守的前提。

## 3. 账号服务签名

请求头 `Authorization` 的形态是 `account <accessKeyId>:<signature>`，
签名算法为 **HMAC-SHA1**。

`stringToSign` 固定 **9 行**（无 `x-*` 头时最后两行为空串，但**不能省略**）：

```
METHOD                                   # 大写，如 POST
ESCAPED_PATH                             # 逐段 RFC3986，额外转义 !'()*
ESCAPED_QUERY                            # 无 query 时为空串
Content-MD5                              # base64(md5(body))，无 body 时为空串
Content-Type                             # application/json
Date                                     # 如 Sat, 26 Sep 2026 12:00:00 GMT
Nonce                                    # 一个 UUID
SignedHeaders                            # 排序后的 x-* 小写名，用 ; 连接
CanonicalizedHeaders                     # 排序的 "k:v\n" 拼接，去掉末尾换行
```

```
signature     = base64(HMAC-SHA1(accessKeySecret, stringToSign))
Authorization = "account <accessKeyId>:<signature>"
```

实现见 `internal/account/signer.go`，单测 `signer_test.go` 覆盖了行数、转义、
自定义头规范化与签名稳定性。

## 4. 登录流程

### 4.1 密码登录（全自动）

```
POST /login/account/getPuKey   → { pukey: <base64 DER 公钥>, rcode: <服务端 nonce> }
POST /login/account/byPwd      → { session, userid, phone }
   body: { loginid, password: RSA_PKCS1v15(pukey, 明文密码), rcode, type: 1, expire: 1209600 }
```

关键点：**`rcode` 是服务端下发的 nonce，不是验证码**，所以密码登录完全可自动化，
不需要人工看图或输码。

公钥是 DER 编码（PKIX `SubjectPublicKeyInfo`）；本项目同时兼容裸 PKCS#1，
并容忍 base64 缺失 padding（Node 的 `Buffer.from` 容忍，Go 的标准库不容忍）。

### 4.2 短信登录（需人工读一次码）

```
POST /login/phone/sendMsgCode  → { msgid }
POST /login/phone/checkCode    → { session }
```

### 4.3 其他

```
POST /userinfo/query/baseInfo   # 校验登录态是否仍有效
POST /login/account/logout
```

### 4.4 请求信封

账号服务的每个请求体都是同一个信封：

```json
{
  "base": {
    "appid": "GM3LOOMY",
    "modelid": "Web",
    "version": "1.0.0",
    "devid": "web",
    "ua": "Loomy|Desktop|Electron|macOS",
    "traceid": "<每请求新生成的 32 hex>"
  },
  "param": { "...": "各端点自己的参数" }
}
```

**`devid` 必须是固定常量 `web`**。所有官方客户端（含 Windows 版）都发这个值，
自创格式（如 `web-<hex>`）在全部真实流量里都是异常信号。设备维度区分由
promotions 侧的 `campus_device_id` 承担（客户端每台机器一个），本项目按账号保持独立。

## 5. 模型网关

### 5.1 请求

```http
POST {base}/chat/completions
body: { model, messages, temperature, max_tokens, stream,
        enable_thinking, chat_template_kwargs: { enable_thinking } }
```

- 模型标识形态为 `provider/model`，如 `imodel/spark-x`。
- 推理模型会在 `message.reasoning_content` 里给思考链；
  可用 `enable_thinking: false`、`chat_template_kwargs.enable_thinking`
  或消息前缀 `/no_think` 抑制。

### 5.2 响应

- 非流式：`choices[].message.reasoning_content` + `content`；
  `usage` 含 `completion_tokens_details.reasoning_tokens`（思考 token）、
  `points_consumed`（本次扣的积分）、`prompt_tokens_details.cached_tokens`。
- 流式：标准 OpenAI SSE（`data: {...}`），末尾 `data: [DONE]`。

### 5.2.1 模型目录（`GET /desktop/models` 首选，`GET /models` 回退）

2.0.0 客户端改用 `GET /desktop/models`（`NativeOfficialModelClient`）；旧 `/models`
仍在线（2026-12-12 探针两者均 200，字段同源）。本项目先打新端点，非 200 或目录为空
时回退旧端点。两者都返回 `{"object":"list","data":[...]}`；新端点额外给出
`reasoning_efforts` 与 `default_reasoning_effort`，顶层另有
`reasoning_enabled`、`reasoning_catalog_version`。

以下结构沿用 2026-10-21 抓包核对（`GET /models`）：

真实响应结构（13 个模型实测）：

```json
{"reasoning_enabled": true, "object": "list", "data": [{
  "id": "DeepSeek-V4.1-Flash",
  "name": "DeepSeek V4.1 Flash(x2.0)",
  "type": "chat", "protocol": "openai_chat",
  "context_length": 1048576, "max_output_tokens": 384000,
  "is_default_model": true, "default_reasoning_effort": "low",
  "reasoning_efforts": ["none","low","medium","high","xhigh"],
  "capabilities": {"reasoning": true, "vision": true, "function_calling": true,
                   "streaming": true, "system_message": true,
                   "input_modalities": ["text","image"], "output_modalities": ["text"]}
}]}
```

几条必须注意的口径：

1. **没有 `multiplier` 字段**。倍率写在 `name` 的括号里：`(x2.0)`、`（x4.0）`
   全角括号也出现过。网关用 `[（(]\s*[xX×]\s*([0-9.]+)\s*[）)]` 解析，缺失则留空。
2. **「限时免费」同样只在 `name` 里**：`Spark-X2.6-preview(限时免费)(x0.0)`。
   判定条件是「名称含 限时免费/限免」或「解析出的倍率为 0」。网关据此置
   `is_free`，面板在倍率列渲染「限免」标签、统计限免数，并对 `/v1/models`
   额外输出 `is_free` / `multiplier: 0`（OpenAI 兼容客户端可忽略）。
3. `capabilities` 是**对象**（布尔键 + `input_modalities` 数组），不是数组；
   `type=chat|image` 决定是否图像模型；`auto` 是路由型模型，无倍率。
4. **认不出的模型名不会报错，而是静默回落默认模型**（2026-10-21 实测）：
   `{"model":"no-such-model-xyz"}` 返回 **HTTP 200**，而响应体里的 `model` 变成
   `DeepSeek-V4.1-Flash` —— 客户端拿到一个"成功"的错答案，积分按默认模型扣。
   这与「未知请求字段静默忽略」是同一套上游行为。**网关因此必须自己做目录校验**
   （`strict_model_check`，默认开）：不在 `/models` 里的模型直接 404，不打上游；
   响应 `model` 与请求不一致时另记一条告警，作为第二道证据。

5. **图像模型（`type=image`）只服务 `/images/generations`**：对 `/chat/completions`
   上游统一回 `404 该模型暂未开放，请切换其他模型`（与「模型名写错」不可区分）。
   网关因此把它们从对话路径上摘掉——`/v1/models` 对这类条目输出
   `endpoint: "/v1/images/generations"` 与 `supports_chat: false`，三个对话端点
   （`chat_completions` / `responses` / `messages`）在本地直接 400 指路，不打上游。
   而**上游 404 本身也不再罚账号**：它记进模型级失效台账（见下），请求直接 404、
   不打上游，30 天 TTL 自愈。

6. **404 ≠ 账号故障**：`该模型暂未开放` 这类 404 只说明这个**模型**不可用，换号、
   等冷却都不会好。旧实现按 `FaultNotFound` 罚账号 60 秒，一个打错模型名的请求就能
   把池里所有号依次冻掉。现在改为：记模型台账 + 从 `/v1/models` 隐藏 + 不重试不罚号。

### 5.3 额度与积分

> **2026-12-16 口径修正（重要）**：每日积分有**两套视图**，不是同一份数据的同一写法：
> - **2.0 口径（权威）**：`GET {workspace_base}/api/workspace/auth/points-summary`
>   返回 `permanent / daily / dailyCheckIn{status,amount,businessDate,resetsAt}`；
>   当日 `daily` 初始为 0，**必须 `POST {workspace_base}/api/workspace/points/daily-check-in {businessDate}` 才变 5000**
>   （幂等：已领返回 `status: claimed`）。
> - **0.9 口径（旧视图）**：`points/records.dailyBalance` / `points/first-login` 的 `dailyBalance`
>   是同一额度的旧读法，**未领时照样报 5000**，它不看 2.0 的领取状态。
>
> ⚠️ 网关曾只按 0.9 的 5000 放流量，上游却按 2.0 的 `daily`（未领=0）扣费 → 请求静默改扣
> `permanent`（`consumeSource=permanent`，状态码仍 200）。所以**每日额度必须以 2.0 的
> `points-summary.daily` 为准**，并在 `dailyCheckIn.status == available` 时自动调
> `daily-check-in` 领取；`Quota.Daily` 用 2.0 覆盖，`Quota.DailyQuota` 取 `dailyCheckIn.amount`。
> 2.0 服务不可用时才回退 0.9 旧口径（`Quota.Workspace=false`）。

```
availableBalance = permanent（长期积分）+ daily（每日赠送剩余）
```

模型有倍率（`x0.1` … `x12.0`），决定一次请求扣多少积分；`spark-x` 在 `x0.1` 最便宜。

#### 5.3.1 真实响应结构（2026-10-21 抓包核对）

两个端点的职责不同，**必须都打**：

```
GET  {base}/points/records?record_type=all&pageNo=1&pageSize=100
POST {base}/points/first-login          # body: {}
```

`points/records` 只回三个余额字段：

```json
{
  "code": "000000", "desc": "成功", "trace_id": "…",
  "data": {
    "balance": 5000, "dailyBalance": 5000, "availableBalance": 10000,
    "pageNo": 1, "pageSize": 1, "total": 1,
    "list": [{
      "ledgerId": "pl_b55bd6d28242485f8382e9bcbd52934e",
      "modelName": "", "direction": "credit", "description": "注册奖励",
      "createdAt": 1792389369, "pointsActual": 5000, "consumeSource": "",
      "balanceBefore": 5000, "balanceAfter": 10000, "dailyCycleDate": "2026-10-19"
    }]
  }
}
```

`dailyQuota` / `dailyConsumed` / `permanentBalance` **只有 `first-login` 才返回**：

```json
{
  "code": "000000", "desc": "成功",
  "data": {
    "alreadyProcessed": true,
    "currentBalance": 10000, "permanentBalance": 5000, "dailyBalance": 5000,
    "dailyQuota": 5000, "dailyConsumed": 0, "dailyCycleDate": "2026-10-21",
    "registerReward": 0, "inviteeReward": 0, "inviterReward": 0,
    "invitationCodes": [{"inviteCode": "FWF6D5", "usedCount": 0, "maxUses": 1000, "status": "active"}]
  }
}
```

> `dailyCycleDate` 与 `list[].dailyCycleDate` 是两个不同的日期：
> 前者是当前每日额度所属日（今日），后者是该笔流水发生时所属日。

#### 5.3.2 额度口径（2026-12-16 修订）

- **每日赠送要靠 2.0 `daily-check-in` 领取**：`points-summary.daily` 初始为 0，
  调 `POST points/daily-check-in {businessDate}` 才变 5000（幂等，`status: claimed`）。
- **`points/first-login` 仍是 0.9 的旧口径**：它返回 `dailyBalance: 5000` / `dailyQuota` /
  `dailyConsumed` / `dailyCycleDate` / `invitationCodes`，**未领 2.0 时也照样报 5000**，
  不能用来判断「今天有没有每日额度」。它还有用：邀请码、新号首登归因、日消耗口径。
- **扣费顺序：先扣每日赠送，再扣普通长期积分**（`permanentBalance`）；用 2.0 口径判断每日有没有余量，否则会静默烧永久。

因此本项目把额度拆成三块展示（**以 2.0 口径为准**）：

| 字段 | 来源 | 语义 |
|---|---|---|
| `balance` / `permanent` | 2.0 points-summary.permanent（= records.balance，同值） | 长期积分余额 |
| `dailyBalance` / `daily` | 2.0 points-summary.daily | 每日赠送剩余（未领 = 0） |
| `availableBalance` | 2.0：permanent + daily | 可用总额 |
| `dailyQuota` | 2.0 dailyCheckIn.amount（= 5000） | 每日赠送上限 |
| `dailyConsumed` | dailyQuota − daily | 当日已消耗 |
| `dailyCycleDate` | 2.0 dailyCheckIn.businessDate（= first-login.dailyCycleDate） | 每日额度所属日 |

实现见 `internal/upstream.Quota`；单测 `TestQuotaDailyFromFirstLogin`（0.9 侧）与
`workspace_test.go`（2.0 侧，覆盖/领取失败/降级）共同守着这条链路。
`Account.DailyUsableToday()` 用 `workspace_verified` 判定：2.0 daily=0 不算可用（不能把
未领的号当「有每日」放流量），2.0 不可用时才回退 0.9 旧口径。

**签到（领取每日积分）的网关侧适配**：2.0 客户端有**独立**的签到接口（0.9 没有）：

```
GET  {workspace_base}/api/workspace/auth/points-summary
POST {workspace_base}/api/workspace/points/daily-check-in   body {"businessDate":"YYYY-MM-DD"}
```

2.0 客户端在 UI 点「立即领取」发的是后者；`points/first-login` 只刷新 0.9 的额度口径，
**不会**让 2.0 的 `daily` 从 0 变 5000。网关封装为 `upstream.WorkspaceSummary` /
`upstream.DailyCheckIn` / `upstream.ensureWorkspaceDaily`（`Quota()` 与 `Checkin()` 都会调，
`status == available` 时自动领取，幂等），面板提供：

| 端点 | 行为 |
|---|---|
| `POST /panel/api/accounts/{name}/checkin` | 单号签到：先 0.9 `first-login`，再 2.0 `daily-check-in`（幂等） |
| `POST /panel/api/checkin_all` | 全池签到（跳过禁用与登录态失效账号） |
| 登录成功（单号登录 / 新增带密码账号） | 自动链式签到 + 刷额度 |
| 定时额度刷新（quota_refresh_minutes） | `Quota()` 顺带 `points-summary` + 跨日自动 `daily-check-in` 领取 |
| 跨日（`untilNextDay`） | 全量刷新一轮，每号自动 `daily-check-in` |

单测 `TestQuotaWorkspaceDailyOverridesLegacy`（2.0 覆盖 0.9）、
`TestQuotaWorkspaceUnclaimedDailyIsZero`（领取失败保持 0）、
`TestQuotaWorkspaceFailureFallsBackToLegacy`（2.0 不可用降级）、
`TestDailyUsableTodayWorkspaceVerified`（`daily=0` 不算可用）。

#### 5.3.3 两个已踩过的坑

**坑一：上游只认 camelCase 的 `pageSize`**。传 `page_size` 会被静默忽略并回落默认 20 条，
不会报错——排查起来极其费时。本项目在 `internal/upstream` 用常量固定了拼写，
并有单测 `TestQuotaCamelCasePageSize` 守着。

**坑二：成功码是 `"000000"` 而不是 `"0"`**。上游 `HTTP 200` 的 body 里
`code: "000000"` 表示成功，`desc: "成功"`。早期的错误信封判定只认 `"0"` / `"200"`，
把每一个成功的积分响应都改判成 502，导致额度刷新永久失败——而 `points/records`
本身是好的，问题出在本地判定。单测 `TestErrEnvelopeSuccessCodes` 覆盖了各成功码形态。

#### 5.3.4 每日额度的重置时刻 = 自然日 00:00（2026-10-21 实测）

`dailyBalance` 按**自然日**重置（0 点后即可继续用），不是「撞墙时刻 + 24h」，也不是
本地 04:00。额度耗尽的硬冷却终点因此取次日 00:00（`pool.NextDailyReset`）——
按 04:00 会让 23:50 烧空额度的账号白等 4 小时。

⚠️ 这个口径不可从别家实现互抄：WorkBuddy 的每日周期是 04:00，两家结算周期不同。

#### 5.3.5 新手任务（`/onboarding/*`，合计 10000 积分）

```
GET  {base}/onboarding/tasks            → data.tasks{8 key: bool}, data.earned, data.total
POST {base}/onboarding/tasks/complete   body {"key":"..."} → data{alreadyCompleted, balance}
```

- **服务端不校验前置行为**（2026-10-21 实测）：直接 POST 即可拿分，不需要真的发对话 /
  生成 PPT / 安装技能 —— 完成条件全在客户端本地判定，服务端只做「幂等置位 + 加分」。
- 8 项与分值：`first_message` 500 / `pick_skill` 1000 / `generate_ppt` 1500 /
  `set_schedule` 1000 / `install_skill` 1500 / `configure_remote` 1000 /
  `create_soul` 1500 / `share_soul` 2000（合计 10000）。
- **幂等判据是响应体的 `alreadyCompleted`**，不是 HTTP 码、不是信封里的 `code`。
- 响应里的 `earned` 是**累计已领**而非本次增量，网关一律按本地表现算（官方客户端同做法）。
- 领取后 `balance` 会变，需要再打一次 `points/records` 才能拿到新的 `dailyBalance`。

### 5.4 长任务与非流式的 504

上游对「长时间无响应的**非流式**请求」约 60 秒就返回 504；而**同一模型的流式调用**
能跑几分钟。所以本项目对非流式长任务（`max_tokens >= keepalive_min_tokens`）
内部改用 `stream: true` 调上游，边收 SSE 边聚合，最后拼回非流式 JSON——
客户端完全无感，长任务不再被掐断。

## 6. 风险控制相关的观察

- 客户端身份字段（`devid` / `ua` / `modelid` / `version`）是**常量**，
  改这些不会降低风控判定，反而更显眼。
- 真正决定风险画像的是网络出口；本项目提供短效代理池 `proxy_pool`（IP 并发槽位池：每 IP 15 个并发槽位、任何账号可占任意槽位，见 `docs/PROXY-POOL.md`）、账号级 `proxy` 与全局 `proxy` 兜底。
- 请求归属头（`ChatId` / `MsgId` / `TurnId`）影响积分记账口径，建议透传。
- 2.0.0 新增的身份头（`X-Loomy-Client` 等）只是自报版本，换值不等于换设备；
  设备级风控仍看设备证据（`X-Loomy-Device-Token`）与网络出口。

## 7. 已知局限

- 没有 refresh token → 登录态到期只能重登，因此需要保存手机号 + 密码。
- `/v1/messages` 是本地翻译层（上游只有 OpenAI 形态），工具调用与思考链已覆盖，
  但 Anthropic 的一些细节（如 `cache_control` 断点）无法传递到上游。
- 模型目录以 `/desktop/models` 为准，失败回退 `/models`；两者都不可用时回落到内置表（`internal/config`）。

---

本项目仅供学习研究，使用者需自行遵守上游服务条款。
