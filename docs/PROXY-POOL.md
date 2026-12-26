# 短效代理池（proxy_pool）

> 迁移自同级仓库 `xiaohuanxiong2api-panel` 的 `internal/proxy` 模块，日期 2026-12-26。
> 目标：按账号分散出口 IP，打断「多账号共用单一出口 IP」的风控聚类；**不解决** 429「模型服务当前繁忙」（那是 provider 全局拥塞，见 `LOOMY-RISK-ANALYSIS.md`）。
> 模型：**IP 并发槽位池**——每个 IP 有 `ip_capacity_concurrency`（默认 15）个并发槽位，任何账号的请求都可占任意槽位，请求结束归还；IP 在 TTL 生命周期内始终可用。

## 架构

```
config.proxy_pool ──▶ cmd/server（构造 provider + proxy.Pool + proxyAdapter）
                          │
        ┌─────────────────┼──────────────────┬───────────────────────────┐
        ▼                 ▼                  ▼                           ▼
  upstream.Client    server.withAuth    server.record()         panel /panel/api/proxy/*
  clientFor(session) 并发采样 Begin/End  按实际出口补 token       status / balance / events / release
        │
        ├─ 账号级 Account.Proxy（最高优先，不占池槽位）
        ├─ proxy.Pool.Acquire(uid)（并发槽位池，选最少占用的活跃 IP）
        └─ 直连 c.HTTP（全局 config.proxy 为 transport.Proxy 兜底）
```

- `internal/proxy`：供应商无关的代理池（`Provider` 接口 + `Pool` + 快代理适配），纯标准库。
- `internal/upstream/proxy.go`：`ProxyRouter` 接口（`Acquire`/`Release`/`FallbackAllowed`/`Record*`/`AddTokens`）、`clientFor` 返回 `(client, lease)`、每出口独立连接池、结果记账。
- 账号的 session 经 `SetAccountResolver(p.UIDForSession)` 解析成账号名（uid），仅用于账号级手填出口（`Account.Proxy`）与动态占用账号展示。

## 运行逻辑

- **并发槽位池**：`Acquire(uid)` 在 active 且 `InFlight < Capacity` 的 IP 里选 `InFlight` 最小者（平手按轮询起点 `pickSeq` 依次选），`InFlight++` 并返回 `(ip, release)`；`release` 幂等（`sync.Once`），请求结束（流式在 body `Close`）归还槽位。**不按账号固定绑定**。
- **优先走 IP（有 IP 有空位一定走 IP）**：`neededIPs = ceil(inflight / ip_capacity_concurrency)`（有在飞请求时至少 1 个），受 `max_ips` 封顶；不再有「低峰直连」阶段——有请求即按并发取 IP，有活跃 IP 且有空闲槽位时 `Acquire` 必返回 IP。`inflight` 由 `withAuth` 只对网关端点（chat/responses/messages/embeddings/images/search）计数；token 只做面板统计，不作判据。
- **热路径扩容**：`BeginRequest`（只要有在飞请求）、`Acquire` 无空闲槽位时，异步 `ensureCapacity`（1s 节流 + `ensureMu` 串行，防供应商限频）；后台每 10s tick 兜底。
- **到期以实测为准（先验活再决定）**：`ExpiresAt` 优先用快代理 `getdpsvalidtime` 返回的剩余秒数（`now + 剩余秒`），拿不到时才用 `ttl_seconds` 兜底。到期 `reapExpired` 不直接摘除，先调 `Provider.CheckAlive`（不支持时 `probe_url` 本地探测）：
  - 实测仍可用 → 用 `getdpsvalidtime` 刷新 `ExpiresAt`（拿不到剩余时间则顺延 60s 再确认），继续使用；
  - 实测不可用 → 标 `expired` 并记录 `expire` 事件；
  - 验活接口失败（无法确认）→ 顺延 60s 重试，累计超过 10 分钟宽限才按到期处理（避免供应商抖动时丢掉仍可用的 IP）。
  重启加载的已过期 active 同样交给 `reapExpired` 确认，不在 `load` 时直接标 `expired`。
- **主动验活（自测）**：每 `check_interval_seconds` 调 `Provider.CheckAlive`（接口失败跳过本轮，不整池误摘；供应商确认失效 → `invalid`）；Provider 不支持时走 `probe_url` 本地探测。每次验活更新 `last_check_at` / `last_check_ok`（面板「自测」列）；也可通过面板「立即自测」/ 每行「自测」按钮调 `CheckNow(addr)` 立刻执行。
- **失败/风控只统计不摘除**：`RecordFailure`/`RecordRisk` 只累加计数；**IP 在 TTL 生命周期内始终可用**。退出只有三种：TTL 到期（`expired`）、供应商验活确认失效（`invalid`）、人工释放（`released`）。
- **人工释放仅限确实不可用的 IP**：`ReleaseIP(addr)`/`ReleaseAll()` 只接受 `invalid` / `expired` 状态；活跃且健康的 IP 在生命周期内始终可用，不允许释放（接口返回 409）。`RecordFailure` 记 `last_error`（面板展示），`RecordSuccess` 或验活通过即清空。
- **持久化**：`proxy.json`（活跃 IP + 统计 + 代理鉴权 `username/password`（重启后仍可用；面板 Snapshot 不回显）；重启后 `InFlight` 清零；旧 `suspicious` 状态加载为 `active`；旧文件缺鉴权时从 Provider 补齐）、`proxy-events.jsonl`（`acquire/expire/invalid/release` 事件，保留最近 64 条历史）。
- **状态**：无可用 IP/槽位时是否回退直连由 `FallbackAllowed` 决定：`enabled=false` 始终允许；`fallback_direct=false` 不允许；`fallback_direct=true` 时仅当直连并发（`inflight - 已占 IP 槽位`）< `direct_max_concurrency` 才允许（`0` = 不直连）——避免过多本地 IP 并发暴露触发风控。不允许时返回 `ErrNoProxyExit`：server 返回 503、不罚账号、不换号重试。

## 记账口径（loomy 版）

| 信号 | 动作 |
|---|---|
| 传输错误 / HTTP 5xx | `RecordFailure`（只统计） |
| HTTP 401（登录态失效，如 100002）/ HTTP 403（账号封禁） | `RecordRisk`（只统计） |
| HTTP 200 业务错误信封（改判 502 后） | 按最终 502 记 `RecordFailure`（不记成成功） |
| 2xx | `RecordSuccess`（`Requests++` 一次）；token 由 `record()` 按本次实际出口 `NoteProxySuccessAddr` → `AddTokens` 另记，不重复计请求 |
| 429「模型服务当前繁忙」/ 4xx 请求错误 | **不记账**（429 是 provider 全局拥塞，非出口问题） |
| 调用方取消（`context.Canceled`，请求记录里的 499） | **不记账**（客户端超时/断开，非出口故障） |

- 本次实际出口地址由 `upstream.Do` 通过 `WithProxyAddr(ctx, &trace.proxyAddr)` 写入，并落到 `usage.Record.Proxy`（`usage.jsonl` 可看每请求出口）。
- 模型回落不再记 IP（账号/模型问题）。

## 配置（`config.json` → `proxy_pool`）

键名用 `proxy_pool`（不是源仓库的 `proxy`），避免与旧字符串字段 `proxy` 冲突。默认 `enabled=false`，关闭时行为与直连完全一致。
每个字段亦可用环境变量覆盖：`LOOMY_PROXY_POOL_ENABLED` / `_PROVIDER` / `_SECRET_ID` / `_SECRET_KEY` / `_USERNAME` / `_PASSWORD` / `_MAX_IPS` / `_DIRECT_MAX` / `_IP_CAPACITY` / `_TTL_SECONDS` / `_FALLBACK_DIRECT`。

| 键 | 默认 | 说明 |
|---|---|---|
| `enabled` | `false` | 开关 |
| `provider` | `kuaidaili` | `kuaidaili`（快代理私密代理）\| `none`；**改动需重启** |
| `secret_id` / `secret_key` | `""` | 快代理 API 凭据（面板回显脱敏） |
| `order_id` | `""` | 老版 orderid 接口才需要 |
| `username` / `password` | `""` | 代理鉴权；留空自动从快代理获取 |
| `direct_max_concurrency` | `10` | 直连兜底并发上限：无可用 IP/槽位时最多允许该并发数直连（`0` = 不直连） |
| `ip_capacity_concurrency` | `15` | 单个 IP 的并发槽位数（任何账号可占任意槽位） |
| `max_ips` | `8` | 同时在线 IP 上限（0 = 不限） |
| `ttl_seconds` | `7200` | 单 IP 预期寿命兜底（真实剩余有效期以供应商 `getdpsvalidtime` 为准） |
| `check_interval_seconds` | `60` | 主动验活间隔（0 = 关闭） |
| `probe_url` | `""` | 本地验活地址（供应商无验活接口时兜底） |
| `fallback_direct` | `true` | 无可用 IP/槽位时回退直连（受 `direct_max_concurrency` 限制）；`false` = 返回 503 |

- `Public()` 脱敏 `secret_key`/`password` 为 `…（已设置）`；保存时 `saveConfig` 把 patch 与当前 `proxy_pool` 合并（避免部分字段 patch 冲掉其它字段）并还原占位符，空数值跳过不覆盖。
- `accounts_per_ip` 已废弃（旧配置键在保存时剥离，不再生效）。
- 面板设置弹层：取值时数值框留空跳过不提交；文本空串照常提交（可清空凭据）；`fallback_direct` 缺键默认 `true`。

## 面板

- 视图「代理池」：状态头 + 策略 chips + 4 项 KPI（活跃 IP / 槽位占用 / 当前并发 / 请求·失败）+ IP 表（状态：可用 / 待自测 / 自测失败 / 已失效 / 已到期 / 已释放；自测列：通过 / 失败 / 未测 + 最近验活时间；TTL 进度条 + `in_flight/capacity` 并发占用 + 当前占用账号 + 操作）+ 生命周期事件表；「代理设置」弹层含字段与容量换算器。
  - 活跃 IP 行：`自测` 按钮（立即对该 IP 验活）；仅自测失败的行出现 `释放` 按钮。
  - 最近不可用（`snapshot.recent`：已失效 / 已到期，不含已释放）也列出并标注状态，可 `释放`。
  - 表头按钮：`立即自测`（全部活跃 IP 验活）、`释放不可用`（释放全部 `invalid`/`expired` IP，健康活跃 IP 不受影响）。
  - 状态与自测悬停可看最近错误（`last_error`）。
- 接口（均走 `withAuth`）：
  - `GET /panel/api/proxy/status` → `{ok, enabled, snapshot}`（`snapshot` 含 `ips` 活跃 IP、`recent` 最近不可用 IP、`load`、`stats`；`proxyPool==nil` 时 `enabled=false`，`provider≠kuaidaili` 时 `message` 说明需重启）
  - `POST /panel/api/proxy/balance` → 供应商余额/剩余提取量（失败也回 snapshot + error）
  - `GET /panel/api/proxy/events?lines=200` → `proxy-events.jsonl` 尾部
  - `POST /panel/api/proxy/check` → 立即自测：`{"addr":"..."}` 或 `{"all":true}` / 空 body（全部活跃 IP）
  - `POST /panel/api/proxy/release` → 人工释放：`{"addr":"..."}` 或 `{"all":true}`；仅允许不可用（`invalid`/`expired`）IP，健康活跃 IP 或无可释放 IP 时返回 409
- 配置走 `POST /panel/api/config`，只提交 `proxy_pool` 段；provider 变更返回 `restart_required: ["proxy_pool.provider"]`。

## 文件

| 文件 | 内容 |
|---|---|
| `internal/proxy/{types,pool,provider_kuaidaili,proxy_test}.go` | 代理池与快代理适配（并发槽位池 `Acquire`/`Release`/`ReleaseIP`/`ReleaseAll`；失败/风控只统计） |
| `internal/upstream/proxy.go` | `ProxyRouter`（Acquire/FallbackAllowed/Record*/AddTokens）、`clientFor`→lease、`proxyHTTP`、`EvictProxyClient`、`recordExit`、`NoteProxySuccessAddr`、`IsNoProxyExit`、`WithProxyAddr` |
| `internal/upstream/client.go` | `Do`/`WorkspaceSummary`/`DailyCheckIn` 走 `clientFor` + lease 释放（流式 body Close 归还槽位）；全局 `proxy` 设到 `transport.Proxy` |
| `internal/account/account.go` | 全局 `proxy` 设到 `transport.Proxy`；`SetProxyLookup` + `CallWithProxy`（登录链路按账号出口） |
| `internal/server/handler.go` | `ProxyLoadReporter`、`withAuth` 采样 + `WithProxyAddr`、6 处 `Upstream.Do` 的 `IsNoProxyExit` → 503、`record()` 按 `r.Proxy` 补 token |
| `internal/server/retry.go` | `attemptTrace.tokens`（`addTokens`/`totalTokens`）、`proxyAddr` |
| `internal/panel/proxy.go` | 5 个代理接口（含 check / release）+ `ProxyConfigOf`（main 复用）+ `proxyPoolToMap` |
| `internal/panel/{panel.go,index.html,app.js}` | 面板字段、路由、热应用、脱敏还原、第 8 视图与设置弹层 |
| `cmd/server/main.go` | 构造 provider/pool/adapter、注入 resolver/lookup/onRetire/h.SetProxyPool/pl.SetProxyPool/accClient.SetProxyLookup、typed-nil 防护 |
| `internal/config/config.go` | `ProxyPoolConfig`、`DefaultProxyPool`、normalize、`Public` 脱敏、`Save` 重启识别、环境变量 |
| `internal/pool/pool.go` | `UIDForSession(session)` |
| `internal/usage/ledger.go` | `Record.Proxy`（本次实际出口地址） |

## 风险与注意

- **槽位泄漏**：流式响应必须在 body `Close` 时归还槽位（`Do` 已包装 `releaseBody`，`release` 用 `sync.Once` 幂等）。
- **无 IP 兜底**：取 IP 期间 / 无空闲槽位时，`fallback_direct=true` 下直连并发不超过 `direct_max_concurrency`，超过或 `fallback_direct=false` 返回 503（不暴露本地 IP）；`max_ips` 封顶后多余并发同样按此处理。
- **代理质量**：先小规模（`max_ips=2`、`fallback_direct=true`）试跑，观察 `proxy-events.jsonl` 的 `invalid` 比例。
- **带宽**：loomy 峰值 ~18.3M tok/min，单 IP 2 Mbps ≈ 3.7M tok/min，`max_ips=8` 有冗余；不够时下调 `ip_capacity_concurrency` 让 IP 数翻倍。
- **429 不记账**：切勿把 provider 全局繁忙当风控摘 IP（会打光整池）。
- 全局 `config.proxy` 是直连时的兜底出口；账号级 `Account.Proxy` 与代理池优先于它。
