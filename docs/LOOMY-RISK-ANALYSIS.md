# Loomy 上游 429 与「非官方客户端」风控机制深度研究报告

> 日期：2026-12-25
> 数据来源：生产网关 `usage.jsonl`（2026-11-23 ~ 2026-12-25，179,645 条请求，38,778 次上游 429 尝试）、本机 Loomy 2.0.2 客户端 `app.asar` 与 `loomy-native.node` 静态分析、GitHub 社区 issue/PR 调查、控制变量实测探测。
> 目的：判断 429「模型服务当前繁忙」是否与「账号被风控」有关，以及是否存在可规避/可修复的空间。

---

## 0. 结论摘要（先看这段）

1. **当前大量 429 不是「账号被风控」**。全部 38,778 次上游 429 报文都是同一形态：
   `{"message":"模型服务当前繁忙，请稍候","type":"rate_limit_error","code":429,"metadata":{"provider_name":"iflytek-spark-loomy-2"}}`
   `provider_name` 指向上游推理集群，不是账号级错误。
2. **实测证明 429 与账号、模型、客户端版本、请求头都无关**：同一波繁忙内 9~15 个不同账号、`auto`/`imodel/` 不同模型名、1.x 旧身份头、Claude Code 2.1.201/2.1.357 全部立即 429；波峰结束后同一批账号（包括同一账号 6 并发 + 不同账号 10 并发，共 19 个并发请求）全部 200。
3. **但是「非官方调用被风控」确实存在，且是另一套独立机制，已有多个社区实证**：
   - Loomy 2.0.2 原生执行类请求（`chat/completions` 等）会携带 **`X-Loomy-Device-Token` + `X-Loomy-Risk-Authorized: true`**（隐藏浏览器窗口里腾讯风控 SDK 产出的设备证据，带过期续期），并带有 **`traceparent` 原生签名**（`loomy-native.node` 的 `mark`）；
   - 第三方客户端/插件/网关都拿不到这两项；社区已有反馈：缺少设备证据 + 使用本机真实 `device-id` 的组合，可能被风控降级（模型被路由到 `spark-x2.6-low`）甚至账号被限制、原生客户端也无法请求；
   - 另一类风控是**行为维度**：积分查询频率过高（每天几百次）被判定危险用户；2026-11 出现过 `100002` 批量会话失效（同一出口 IP + 设备指纹下的自动化会话被系统性作废）。
4. **因此两类问题必须分开看**：
   - **429 繁忙**：上游集群容量问题，与是否使用非官方客户端无关（我们的数据和实测都指向时段性拥塞，夜间明显缓解，白天恢复 11%~19%）。修复方向是错峰与时间预算（已在上一轮改动完成），无法靠伪造客户端头消除。
     > 澄清措辞：多试几次（重试预算）**不能**提高上游对同一波拥塞的放行率，它的作用是让请求跨过几十秒的瞬时抖动；而 `busyGate` 错峰能减少「同一秒并发补打把 429 放大」的副作用。不要期待拉高重试次数显著降低上游 429 总量。
   - **风控**：与请求形态/设备证据/行为频率有关，风险来自长期、高频、缺少原生设备凭证的调用。应该做的是**降低暴露面、控制频率、不要伪造拿不到的凭证**，而不是试图「绕过检测」（伪造 `X-Loomy-Risk-Authorized` 反而有明确负面证据）。
5. 报告写作时网关仍会发一些「非原生」信号；**已对齐**：2.0 端点不再发 `token`/`loomy-version`（`legacy_headers=false`；0.9 的 `points/*`/`onboarding/*`/`/models` 仍要补 `token` 头）、`X-Loomy-Client` 默认 `loomy-desktop/2.0.2`、`X-Loomy-Request-Purpose`/`ChatId`/`MsgId`/`TurnId` 默认补；仍无法提供 `X-Loomy-Device-Token` / `X-Loomy-Risk-Authorized` / 签名 `traceparent`（不伪造，见 C 组）。

---

## 1. 429「模型服务当前繁忙」到底是什么

### 1.1 数据口径

- 数据窗口：2026-11-23 ~ 2026-12-25 13:30（`usage.jsonl`，含每次请求的 `trail` 尝试轨迹）。
- 2026-12-20 16:00 起网关记录 `attempts`/`trail`，所以下面重试相关分析主要用 `12-20 16:00 ~ 12-25` 的 18,386 条带轨迹记录。
- 该窗口内共 38,778 次上游 429 尝试，**100% 都是 `provider_name=iflytek-spark-loomy-2` 的 `busy` 类型**，无非繁忙 429、无 401/100002、无风控相关错误字符串。

### 1.2 429 形态特征

| 特征 | 数值 |
|---|---|
| 报文 | `模型服务当前繁忙，请稍候` / `rate_limit_error` / `code 429` / `provider_name: iflytek-spark-loomy-2` |
| 返回耗时 | p50 305ms、p90 668ms、p99 4.4s；<500ms 占 32,290/38,778（83%） |
| 对比成功请求首字 | 200 首帧 TTFB p50 4.4s、p90 14.6s |
| 是否有 `Retry-After` | 无 |
| 按天/时段 | 10:00–23:00 的尝试中 80%–88% 是 429；02:00–05:00 只有 19%–49% |

- 429 是「推理开始前的前置闸门」：几百毫秒就返回，快于任何模型推理；和账号积分无关（未扣费、积分余额正常）。
- 安静时段（夜间）成功率高，说明是**时段性容量/负载问题**，不是固定账号封锁。

### 1.3 关键对照实验（本机控制变量，2026-12-25 14:00 前后）

| 实验 | 结果 |
|---|---|
| 繁忙窗口内 3s 间隔单发（6 个不同账号） | 2 个 200，第 3 个起全 429（即使间隔 3s） |
| 繁忙窗口内 12 个不同账号并发 | 12/12 全部 429 |
| 繁忙窗口内同账号 6 并发 / 5 并发 / 3 并发 | 全 429 |
| 健康窗口（找到 1 个 200 后立即发）19 并发 = 不同账号 10 + 同账号 6 + 同账号 3 | **19/19 全部 200** |
| 繁忙窗口内 `auto` / `imodel/...` / `qwen3.8-flash` / 旧版 1.x 身份头 | 全部 429 |
| 同一账号 429 后等 10–50s 重测 | 约 50s 后恢复 200 |

**结论**：429 是上游集群的全局拥塞，换账号、换模型名、换客户端头、降低单账号并发都无效；唯一的变量是**时间**——等上游负载回落（可能是几十秒也可能几十分钟）。

### 1.4 繁忙波峰持续时间

按 120s 间隔聚合 429 尝试，184 个 ≥20 次的波峰合计 36,370 次（占 94%），中位持续 3.9 分钟、p90 17.5 分钟、最长 179 分钟（12-22 00:36~03:35 连打 9,900 次仍绝大多数 429 的极端时段）。说明上游容量偶发性大（尤其凌晨/白天峰值），不是稳定阈值。

---

## 2. 是不是「非官方客户端被风控」导致 429？

### 2.1 从数据看：不是

1. 429 报文里 `provider_name=iflytek-spark-loomy-2`：这是上游推理集群（Spark/Loomy-2）的名字，不是风控/账号类错误码。风控类表现（`100002` 登录失效、`403 账号已停止提供服务`、模型被静默降级到 `spark-x2.6-low`）在我们的 38,778 次 429 中**一次都没出现**，历史 179,645 条里也没有 401/100002/风控相关错误。
2. 同窗口内非 Claude 的小请求、不同身份头的请求、官方 2.0.0 身份头的请求全部同时 429；如果是「被识别为非官方」，不同客户端/账号应有差异，而不是整波全灭。
3. 繁忙波峰内我们停止重试后，账号次日/数小时后照常 200；夜间批量任务（上千请求）几乎无 429。风控通常是对账号持续生效，不会按小时恢复。

### 2.2 为什么日志/面板看着「很多 429」

- 同一波繁忙里每个请求最多换号 15 次（之前 9 次），每次尝试都可能 429：12-22 9,677 个请求产生 27,013 次尝试、18,315 次上游 429；日志/请求记录里大量 429 是**中间尝试**，不是最终结果；
- 12-20 16:00 后 `chatOnce` 每次中间尝试都打一行「上游返回，换号重试」，日志被放大（上一轮已改为最终失败一行汇总）；
- 最终 429 占比：12-22 10.9%、12-24 9.6%、12-25 到 13:30 6.6%；非繁忙时段最终失败 <1%。

### 2.3 但「风控」是真实存在的另一个问题（不是当前 429 的原因）

社区与逆向证据显示 Loomy 平台在 2.0.x 引入了**设备证据 + 风险授权**机制，第三方调用长期不受支持：

- `magpie-community/plugins#2779`（2026-12-20）：用户对照 Loomy 2.0.2 原生客户端，发现插件聊天请求缺 `X-Loomy-Device-Token` / `X-Loomy-Risk-Authorized` / `chatid` / `msgid`；随后该账号在原生客户端里的响应变成降级形态（SSE id 样式变化、英文推理→中文推理），换新账号恢复正常。
- 同一 issue 的第三方复核（2026-12-20/23）：
  - 原生对 `POST chat/completions|responses|messages|images/...` 等执行类请求注入 `X-Loomy-Device-Token` + `X-Loomy-Risk-Authorized: true`，并**主动删掉调用方自带的同名头**，防止伪造；
  - 原生 `traceparent` 带 8 位 hex 的 `mark` 签名（`loomy-native.node` 的 `mark`/`hasMark`），第三方为纯随机；
  - 有用户在用插件 0.1.23 与本机 `~/.loomy/device-id` 绑定设备后，账号被风控，**原生客户端自己也请求不了**（单例，因果未证实，但时间吻合）。
  - 插件作者回复：不会伪造 `X-Loomy-Device-Token` / `X-Loomy-Risk-Authorized`；0.1.25 已改回每账号独立设备 ID，不再读本机 `~/.loomy/device-id`。
- `Johorion/magpie-loomy-auth#2`（2026-12-21）：官方技术人员反馈某账号「**每天几百次积分查询**，被识别为危险用户、已风控」；原因是 Magpie 定时额度刷新（3 分钟一次）+ 个人模式每轮冷读 2 个 GET（`/user/identity` + `/points/balance`）≈ 960 GET/天。把刷新调到 30 分钟降 10 倍可避开。
- `Cvencent/client2api#244`（2026-11-09）：同一操作员指纹/IP 下，lobsterai 账号被 ban（403「勿通过第三方反向代理」）、Loomy 出现 6 例 `100002` 登录失效、autoclaw 指纹族系失效——跨平台同向，说明厂商在**系统性收紧消费级平台的自动化/非官方会话**。
- `magpie-community/plugins#2273`（2026-12-10）：请求已下线的第三方模型 id 时不报错，改用 Spark 回答（200），第三方模型被静默替换为 `spark-x2.6-low`；官方客户端只展示实时目录。
- `Gyl1219/magpie-providers-hub#37`、`iJetLi/dsh-providers-hub#249`：429 被当成普通限流记账号 rest 会让整条渠道几十分钟不可用（与本网关之前的行为类似，已修）。

**总结**：风控的触发条件更像「**设备/会话证据缺失 + 行为异常（高频、脚本化、多账号同机/同设备标识）**」，并且目前证据等级是「社区单例，因果未证实」，但方向明确。我们不应当抱侥幸心理认为「换个头就能绕过」，而应把它当长期合规/稳定性约束处理。

---

## 3. 原生 Loomy 2.0.2 客户端实际发了什么（静态分析）

本机 `Loomy.app` 版本 `2.0.2`（`package.json` 确认），解包 `app.asar`（`/tmp/loomy_asar/out/electron/`）得到以下事实（非推测，均来自混淆代码的字符串/调用结构）：

### 3.1 核心请求（`createCoreFetch`，chunk-MYPSKMC3.js）

对带 `Authorization: Bearer <session>` 的官方请求：

| 头 | 原生行为 | 说明 |
|---|---|---|
| `Authorization: Bearer <session>` | 始终有 | 网关密钥即 session（注意原生**不发** `token:` 头，也**不发** `loomy-version`） |
| `X-Loomy-Client` | `loomy-desktop/<appVersion>`，若原生 mark 不可用则 `loomy-desktop/<version>-unmarked` | appVersion 来自 `app.getVersion()`；2.0.2 启动时 `hasMark(2.0.2)` 决定 |
| `X-Loomy-Kernel` | 部分请求（官方模型代理/harness）带，形如 `pi/1.4.0`（社区抓包；代码中头名存在，值由内置 kernel 注入） | 本网关默认为空 |
| `X-Loomy-Device-ID` | 有 `deviceId/loomyId/loomy_id` 时发，值是 `~/.loomy/device-id`（`desktop-<uuid>`）或安装归因 id | 本网关默认不发；账号文件里没有桌面 device-id |
| `X-Loomy-Device-Token` | **POST 且路径匹配 `chat/completions|responses|messages|images/...|search/tencent|...` 时由 `DeviceEvidenceService.headers()` 注入** | 来自 `/api/workspace/device-evidence/{requests,result,complete}` 流程，绑定 userId/generation，带到期续期 |
| `X-Loomy-Risk-Authorized: true` | 与 Device-Token 成对出现 | 缺 token 时不发 |
| `X-Loomy-Request-Purpose` | 官方请求按用途带（`chat.message`/`chat.title`/`kb.vision`/`image_generate` 等） | 本网关只透传客户端给的 `request_purpose`，不填默认 |
| `ChatId` / `MsgId` / `TurnId` | 每条请求带（会话/消息/run 的 UUID） | 本网关取决于客户端请求体有无，Claude Code 通常不带 |
| `traceparent` | `00-<32hex traceId>-<4位随机><8位 mark>-01` | mark 由 `loomy-native.node` 的 `mark(minute, method, path, bodyHash, random4, sha256(session))` 生成；**本机 `loomy-native.node` 运行时 `hasMark('2.0.2')===false`**（`mark` 导出存在但 `hasMark` 返回 false，说明需要签名环境/证书条件才启用） |
| `X-Loomy-Request-Id` | 代码中存在（部分请求），本网关不发送 | |

`createCoreFetch` 期间还会做三件事，对第三方网关至关重要：

1. **删除伪造头**：`for (let O of eI) g.delete(O)`，`eI=["x-loomy-device-token","x-loomy-risk-authorized","x-loomy-operation-key"]`——原生客户端自己会删掉调用方传来的风控头，再填入自有凭证。也就是说**服务端完全可以合法地假设：凡是带 `X-Loomy-Risk-Authorized` 但没有有效 `X-Loomy-Device-Token` 的请求 = 伪造**。
2. **只在路径命中执行类正则时注入设备证据**：`gU=/^(?:chat\/completions|responses|messages|models\/[^/]+:(?:streamGenerateContent|generateContent)|images\/(?:generations|edits)|videos|search\/tencent|free\/(?:pet\/(?:comment|reward)|assistant\/completion)|athena\/chat\/completions|conversations\/[^/]+\/title\/generate)$/`。
3. **traceparent 签名**：如果 `mark.hasMark(version)` 为真，会对请求体做 sha256 摘要，然后用 `/api/v1` 路径 + 方法 + 摘要 + session 哈希算出 8 位 mark，写入 traceparent 的 parent-id 后半段。**校验发生在服务端**（社区分析推断）；本机 `hasMark` false 说明普通用户 2.0.2 可能也不带签名（取决于平台原生模块与证书状态），因此「缺签名」不一定是强判据，但设备证据是真·必带。

### 3.2 设备证据（`DeviceEvidenceService`，详见上面解包代码）

- 背景窗口 / 隐藏浏览器窗口加载腾讯风控 SDK（JS 来源域名 `browsertdidticket.m.qq.com`、`gatherer.m.qq.com`），向 `https://<workspace>/api/workspace/device-evidence/{requests,result,complete}` 走「code_verifier(PKCE S256) + requestId + launch_ticket」流程；
- 服务端返回的 `deviceToken` 有效期最长 1680s（28 分钟），客户端在到期前按 `3~6 分钟 + 抖动` 静默续期；
- 请求带 `X-Loomy-Device-Token: <deviceToken>` 与 `X-Loomy-Risk-Authorized: true`，并在本地校验 `remainingMs`、`consentVersion`（当前 `tencent-h5-20261125-v2`）、`sdkVersion` 白名单（`2.10.0-...`、`2.5.2-...`）——也就是说**表单/版本/时间窗口/consentVersion 全部由服务端下发并校验**，离线伪造几乎不可能通过；
- 设备证据拒绝（403 `DEVICE_EVIDENCE_CONSENT_REQUIRED` 等）会触发同意流程/退避；429 也会按 `Retry-After` 退避；
- 结论：设备证据是**账号维度 + 设备维度绑定**的，并且**只能由官方客户端在带证书/前端环境下获取**。第三方网关没有合法途径获取它。

### 3.3 原生请求的其他差异（我们的网关 vs 原生）

| 项 | 原生 2.0.2 | 本网关当前 |
|---|---|---|
| `Authorization` | 只 Bearer | Bearer + `token` 双写（1.x 兼容） |
| `loomy-version` | 2.0.x 已不发 | 发 `loomy-version: 2.0.0`（1.x 遗留） |
| `Content-Type` | `application/json` | `application/json`（一致） |
| `X-Loomy-Client` | `loomy-desktop/2.0.2`（或 `-unmarked`） | 固定 `loomy-desktop/2.0.0` |
| `X-Loomy-Device-ID` | `~/.loomy/device-id`（同一台机器固定） | 账号文件 `identity` 只有 `campus_device_id`（`loomy-campus-<uuid>`，每号随机）与 `devid=web`，网关默认不发送 `X-Loomy-Device-ID` |
| `X-Loomy-Kernel` | 部分请求带 `pi/1.4.0` | 默认空 |
| `X-Loomy-Device-Token` / `Risk-Authorized` | 所有执行类 POST 带 | 不发 |
| `traceparent` | 可带 mark 签名（条件启用） | 纯随机 |
| `ChatId`/`MsgId`/`TurnId` | 原生一定有 | 透传客户端值（多数客户端不带） |
| 请求体 | 带 `stream_options:{include_usage:true}`、`store:false` 等小字段差异 | 取决于客户端 |

> 注意：**本网关把一个真实账号的 session 放在同一个出口 IP/同一台服务器上、247 个账号并发轮询**。这是风控视角下最强的信号之一（多账号 + 无设备证据 + 高频自动化）。社区 `client2api#244` 的记录里，同一出口 IP + 设备指纹被三个厂商同周批量作废会话，说明这不是 Loomy 独有的偏好。

---

## 4. 「被风控」的风险到底有多大：分场景评估

| 场景 | 风险等级 | 依据 |
|---|---|---|
| 高频自动化调用（247 账号池，白天 80%+ 时段被 429 后仍不停重试） | **最高** | 社区 `client2api#244`（6 天 6 例 100002）、`2779`（被降级/原生客户端失效）；行为上符合「无设备凭证 + 高频 + 多账号同出口」 |
| 积分查询频繁（每号每天几百次） | 高 | `Johorion/magpie-loomy-auth#2` 官方技术人员明确反馈「每天几百次积分查询 → 危险用户 → 已风控」 |
| 使用本机真实 `~/.loomy/device-id` 但不带 Device-Token | 高 | `2779` 第三方复核：无凭证流量和原生客户端共用同一 device-id，风控会一起拦，原生客户端也请求不了（0.1.25 已回退） |
| 使用官方客户端正常登录 + 正常对话 | 低 | 官方路径 |
| 本网关当前形态（每号独立 `campus_device_id`、无 Device-Token、不发本机 device-id） | 中（未被证实已触发，但长期暴露） | 我们的 24 万条记录里**尚未发现** 401/100002/模型降级风控；但样本仅 1 个账号池、1 天半重启后的数据 |

重要区分：
- **被 429 打满 ≠ 被风控**：429 是容量/拥塞，风控是协议层/行为层拒绝。当前大量 429 不会因为「伪装更像原生客户端」就消失（对照实验已证明头/模型/账号都无效）。
- **被风控的真实表现**与 429 不同：`100002` 登录失效、`403 账号已停止提供服务`、模型被静默换成 `spark-x2.6-low`（200 但内容是别的模型，网关的 `strict_model_match` 已经在挡并换号）、原生客户端也无法请求、积分/签到接口异常。
- 我们的号池当前 247 号里没有账号被 401/100002 清空；状态快照里 `failures` 中位数 830（含大量 429 计数）只是统计值，不代表风控。上一轮已把「繁忙 429 不计失败」落地，避免这些数字被风控/面板误读。

---

## 5. 可优化清单（按「能改变什么」排序）

### A. 直接降低 429 暴露 / 提高可用性（不涉及协议伪装，已做+建议继续）

| 项 | 现状 | 建议 |
|---|---|---|
| 重试风暴 | `busy_retries=12` + `busyGate` 同模型错峰 + 递增退避阶梯（`busy_ladder`，15s→…→12h）+ 半开探测；全池退避时请求等待最早恢复 | 保持；业务低峰（夜间）可更积极，白天峰值用 `busy_retry_budget_ms=20s` 兜底；同一请求内已打过的号会被排除（`tried`） |
| 账号失败污染 | 已改为 provider 全局繁忙/上游 5xx 不计账号（不罚号、不熔断、不解绑粘性） | 保持 |
| 429 客户端退避 | 已补 `Retry-After: 2` | 注意 Claude Code 等 SDK 对 429 有自带退避；真正兜底还是网关端 |
| **流量削峰** | 已做「全池级 busy 降速闸」（`poolgate.go`：按模型 60s 窗口统计不健康占比（429+5xx/传输 ÷ 429+5xx+200），偏高半速、很高最低速+平滑放行；窗口样本不足 `min_samples` 时只要出现 429/上游故障即按最低速） | 已落地；按 `/metrics` 的 `loomy2api_pool_busy_ratio` 观察后调阈值 |
| **重试时间窗与客户端超时** | `timeout_seconds=3600` 但客户端常见 60s 超时，重试+排队可能超过 60s | 已加 `busy_retry_budget_ms=20s`；可统计「429 期间客户端 499 比例」再决定是否收紧重试 |
| 积分/额度查询频率 | 本网关 `quota_refresh_minutes=30`（247 号 × 2 次/30min ≈ 12 次/分钟）健康 | 不要再缩短；`daily-check-in` 每日一次；避免面板打开时全量刷新 |

### B. 协议层面：能与原生对齐的（低成本、无风险）

| 项 | 建议 |
|---|---|
| `X-Loomy-Client` | ✅ 已做：默认对齐 `loomy-desktop/2.0.2`（可配）。**注意**：不要写 `loomy-desktop/2.0.0` 假装旧版，版本号和 `loomy-version` 组合在风控里可能被当作不一致。 |
| `loomy-version` | 原生 2.0.x 不再发送该头。✅ 已做：默认不发（`legacy_headers=false` 时只发 Authorization Bearer）；保留开关可回退。 |
| `token` 双写 | 原生只发 `Authorization: Bearer`；`token` 是 1.x 遗留。✅ 已做：默认不发（`legacy_headers` 保留开关）。⚠️ 例外：0.9 端点（`points/*`、`onboarding/*`、`/models`）上游只认 `token` 头，仍单独补（见 `PROTOCOL.md`）。 |
| `X-Loomy-Request-Purpose` | ✅ 已做：默认给 `/v1/chat/completions` 补 `chat.message`（`headerExtras`）。 |
| `ChatId`/`MsgId`/`TurnId` | ✅ 已做：`headerExtras` 默认补；由会话键派生稳定 `ChatId`，每请求生成 `MsgId`/`TurnId`。 |
| 请求体小差异 | 原生 `stream:true` 时带 `stream_options:{include_usage:true}`、`store:false`；网关可评估是否需要补上（现网关已内部强制 stream 取数；`include_usage` 对 usage 统计有利）。 |

### C. 明确**不要做**的（会放大风险或违反对方风控设计）

1. **不要伪造 `X-Loomy-Device-Token` / `X-Loomy-Risk-Authorized`**：原生客户端自己会删除这两个头后再注入；服务端拿着腾讯 SDK 签发的设备凭证做校验，伪造头反而形成「声明已通过风控但无可验凭证」的强特征，社区已有降级/封号案例；插件作者也明确拒绝伪造。
2. **不要写本机真实 `~/.loomy/device-id`**：无 Device-Token 的流量和原生客户端共用同一 device-id 时，一旦该设备被风控，原生客户端也一起失效（`magpie#2779` 实证方向）。网关继续用每号独立的设备标识（当前 `campus_device_id` 已每号独立，可再新增一个每号固定的 `X-Loomy-Device-ID` 伪 UUID，但不要用本机真实 device-id）。
3. **不要尝试逆向/破解 `loomy-native.node` 的 `mark` 签名或腾讯 SDK**：既是明显的「绕过检测」对抗，也会触犯平台条款；`hasMark` 当前在本机为 false，说明官方并未把 mark 当成唯一门槛，伪造它可能比不发更糟。
4. **不要用官方客户端账号在多个第三方之间轮换同一 device-id**：这会关联风控。

### D. 降低「被判定为危险用户」的行为信号（强烈建议）

1. **控频 / 控并发**：
   - 非交互的批量任务（MCP/定时/后台 agent）白天 10:00–23:00 是上游 429 高发区，建议把重试/并发都降下来：例如单号在途 ≤1（已默认）、全池并发上限随 429 比率动态降速、夜间再释放。
   - 面板/脚本不要对 `/points/balance`、`/user/identity`、`/onboarding` 高频轮询；当前 30 分钟刷新可降到 60 分钟（247 号 × 2 次/小时 ≈ 8 次/分钟，远低于社区被风控的 960 次/天）。
2. **分散出口 IP**：247 个账号从同一出口 IP 高并发访问是最显眼的关联信号；网关已落地**短效代理池**（`config.proxy_pool`，IP 并发槽位池：每 IP 15 个并发槽位、任何账号可占任意槽位，见 `docs/PROXY-POOL.md`），另有账号级 `Account.Proxy` 与全局 `config.proxy` 兜底。注意 proxy 质量（不要把账号池和主机共享 IP 用来访问）。
3. **每号一设备身份**：保持每号独立 `campus_device_id` + 可选的每号固定伪 `X-Loomy-Device-ID`（不读本机真机 id）；避免多个号共用同一设备指纹。
4. **避免「伪装官方」和「全自动批量」同时出现**：若请求头看起来像 2.0.2 原生但行为是每 0.2 秒数百次脚本、无真实对话节奏，反而更易被标记；保留合理节奏（请求间隔、失败退避、随机抖动）。
5. **积分查询/签到**：只在必要时刷新额度，`points-summary`/`daily-check-in` 一天一次即可；不要为每个账号高频轮询 `/points/*`。
6. **监控风控征兆**：在 `usage` 记录中增加/关注 `401`、`100002`、`403`、`served_model != model`（已有 `X-Loomy-Model-Mismatch` 与 `strict_model_match` 拦截）、`no_provider_error`；一旦出现立即停用该账号并人工复核，不要自动重登/继续打。

### E. 可选：官方客户端本地桥接（风险最低，但工程量大）

社区（`magpie#2779` 讨论）提到「只能靠本地客户端组件来发包」的方向：既然设备证据只能由官方客户端生成，理论上可以让一台机器上的 Loomy 客户端正常登录并保持设备证据（`X-Loomy-Device-Token` 有 28 分钟有效期、静默续期），再由本地代理复用与客户端同一进程/设备的请求通道。但这需要：
- 运行官方 Loomy 客户端并走它的实际网络栈（不能只抄头，还要有 SDK 产出的 token）；
- 只能 1 个账号/1 台设备，无法 247 号池化；
- 属于对官方客户端的控制和逆向利用，合规风险高，且平台一升级条款/加固就可能失效。
**不推荐作为主力方案**；更现实的思路是「多账号池 + 控频 + 不伪装 + 接受部分上限」，上游订正/官方 OpenAPI/企业通道才是稳定路线。

---

## 6. 本网关当前状态与建议的落地顺序

| 优先级 | 动作 | 工作量 | 风险 |
|---|---|---|---|
| P0 | busyGate 错峰、busy_retries=12、`busy_retry_budget_ms=20s`、繁忙不罚账号（只做「账号×模型」级递增退避阶梯）、最终失败一行日志、429 响应 `Retry-After: 2` | ✅ 已完成 | 低 |
| P0 | 上游繁忙 429「账号×模型」级**递增退避阶梯**（`busy_ladder`，默认开）：15s→30s→1m→3m→5m→10m→15m→30m→1h→3h→6h→12h，成功清零；到期半开探测（同号同模型只放 1 并发）；全池退避时请求等待最早恢复（`NextBusyRecovery`） | ✅ 已完成 | 低 |
| P1 | 全池级 busy 动态降速闸（`poolgate.go`：按模型 60s 窗口统计「上游不健康」占比 = 429 繁忙 + 5xx/传输故障 ÷ (429+5xx+200成功)，skip 样本不计入；健康不限并发；偏高半速；很高最低速 + 平滑放行；`/metrics` 暴露 `loomy2api_pool_busy_ratio` 等；面板保存配置热同步） | ✅ 已完成 | 低 |
| P1 | 配置对齐原生：`X-Loomy-Client` 默认 2.0.2；新增 `legacy_headers`（默认 false，不再发 `token` / `loomy-version`）；`headerExtras` 默认补 `X-Loomy-Request-Purpose: chat.message`、`ChatId`/`MsgId`/`TurnId`；不发送本机真实 device-id | ✅ 已完成 | 低（可回滚） |
| P2 | 出口 IP 分散：短效代理池（`proxy_pool`，并发槽位池 + 账号级 `Account.Proxy` + 全局 `proxy` 兜底，见 `docs/PROXY-POOL.md`） | ✅ 已完成（默认 `enabled=false`，开启后优先走 IP、无 IP 时受限直连） | 中（代理质量） |
| P2 | 额度查询降频（默认保持 30 分钟，可调到 60）；发现 401/100002/模型降级自动停号 | 待按部署环境配置 | 中 |
| P3 | 关于「官方客户端本地桥接」只做研究，不建议上线 | — | 高 |

---

## 7. 参考来源

- 本仓库 `data/usage.jsonl`（生产，2026-11-23~12-25）与 `data/state.json`；本地 `Loomy.app` 2.0.2 `app.asar` 解包（`electron/chunk-MYPSKMC3.js` 等）；`loomy-native.node`（`hasMark('2.0.2')` 运行时为 false）。
- GitHub:
  - [magpie-community/plugins#2779](https://github.com/magpie-community/plugins/issues/2779) — 缺少 Device-Token/Risk-Authorized 导致降级/风控迹象 + 2.0.2 原生头对照
  - [Johorion/magpie-loomy-auth#2](https://github.com/Johorion/magpie-loomy-auth/issues/2) — 积分查询频率被官方风控（每天几百次）
  - [Cvencent/client2api#244](https://github.com/Cvencent/client2api/issues/244) — 跨平台批量失效 100002 / 同一出口 IP + 指纹
  - [Gyl1219/magpie-providers-hub#37](https://github.com/Gyl1219/magpie-providers-hub/pull/37) — 429 不应记账号 rest
  - [iJetLi/dsh-providers-hub#249](https://github.com/iJetLi/dsh-providers-hub/issues/249) — 429 真实恢复窗口约 2 分钟、provider_name 取证
  - [magpie-community/plugins#2273](https://github.com/magpie-community/plugins/issues/2273) — 已下线模型被 Spark 冒名回答（200）
  - [magpie-community/plugins#2083](https://github.com/magpie-community/plugins/issues/2083) — `provider_name: iflytek-spark-loomy-2` 的 400 报文
  - [dsh-router-loomy](https://www.npmjs.com/package/dsh-router-loomy) — 单账号并发约 5 的早期实测（非全局容量结论，仅作参考）
- 本仓库历史文档：`docs/PROTOCOL.md`、`docs/CLIENT-2.0-MIGRATION.md`、`docs/FORK.md`。

---

## 8. 诚实边界（避免过度依赖本报告的地方）

- 「重试能提高成功率」的复核：12-20~25 共 36,341 次重试尝试里仅 3,931 次成功（约 10.8%）；波峰内换号/重试几乎全 429，重试收益主要是覆盖波峰结束的瞬时窗口，不应把「提高 busy_retries」当主修复，主修复是错峰 + 时间预算 + 降频。
- 风控因果目前没有「故意触发 + 对照」实验（也不能做，会害自己账号）；社区案例多为单例/玩家报告，只能说明方向与风险大小量级，不能量化。
- 本机 2.0.2 `loomy-native.node` 的 `hasMark('2.0.2')` 返回 false，说明 mark 签名可能在特定构建/证书环境才启用；「缺 mark 签名」是否被上游扣分，无法从服务端侧观测验证。
- 我们的 247 号池在 12-23 重启后尚未出现 401/100002/降级，说明目前主要矛盾还是 429（容量），风控仍是「需要防、但尚未爆发」的状态。
- 任何「伪造/逆向风控凭证」的做法本报告明确不推荐：既违反平台条款，也会被更严厉地标记。
