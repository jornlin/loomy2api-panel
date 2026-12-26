# 短效代理池（proxy_pool）

> 迁移自同级仓库 `xiaohuanxiong2api-panel` 的 `internal/proxy` 模块，日期 2026-12-26。
> 目标：按账号分散出口 IP，打断「多账号共用单一出口 IP」的风控聚类；**不解决** 429「模型服务当前繁忙」（那是 provider 全局拥塞，见 `LOOMY-RISK-ANALYSIS.md`）。

## 架构

```
config.proxy_pool ──▶ cmd/server（构造 provider + proxy.Pool + proxyAdapter）
                          │
        ┌─────────────────┼──────────────────┬───────────────────────────┐
        ▼                 ▼                  ▼                           ▼
  upstream.Client    server.withAuth    server.record()         panel /panel/api/proxy/*
  clientFor(session) 并发采样 Begin/End  成功补 token            status / balance / events
        │
        ├─ 账号级 Account.Proxy（最高优先）
        ├─ proxy.Pool.PickForAccount(uid)（代理池，按账号固定分组）
        └─ 直连 c.HTTP（全局 config.proxy 为 transport.Proxy 兜底）
```

- `internal/proxy`：供应商无关的代理池（`Provider` 接口 + `Pool` + 快代理适配），纯标准库。
- `internal/upstream/proxy.go`：`ProxyRouter` 接口、`clientFor(session)` 选出口、每出口独立连接池、结果记账。
- 一个账号的 session 经 `SetAccountResolver(p.UIDForSession)` 解析成账号名（uid），用于账号—IP 固定分组；解析不出走池的兜底分组。

## 运行逻辑

- **按需弹性（只看并发）**：`neededIPs = ceil((inflight - direct_max_concurrency) / ip_capacity_concurrency)`，受 `max_ips` 封顶。`inflight` 由 `withAuth` 只对网关端点（chat/responses/messages/embeddings/images/search）计数；token 只做面板统计，不作判据。
- **热路径扩容**：`BeginRequest` 在并发跨阈值时异步 `ensureCapacity`（1s 节流 + `ensureMu` 串行，防供应商限频）；后台每 10s tick 兜底。
- **TTL 用满不提前释放**：到期 `reapExpired` 标 `expired`，按需补新；低峰仍有活跃 IP 时继续复用（不浪费已买的）。
- **主动验活**：每 `check_interval_seconds` 调 `Provider.CheckAlive`（接口失败跳过本轮，不整池误摘）；Provider 不支持时走 `probe_url` 本地探测。
- **被动摘除**：连续 3 次 `RecordFailure` → `suspicious`；`RecordRisk` → 立即 `suspicious`。出口摘除/到期回调 `SetOnRetire` → `EvictProxyClient` 回收 upstream 该出口的连接池。
- **账号—IP 固定分组**：`accounts_per_ip > 0` 时组号 = `FNV1a(uid) % max_ips`，组号 → 活跃 IP 按 `gid % len(active)` 取模（活跃 IP 数不变则同组同 IP，扩缩容时整组切换）。空 uid 不写绑定。
- **持久化**：`proxy.json`（活跃 IP + 统计，`state_file` 同目录）、`proxy-events.jsonl`（`acquire/expire/invalid/suspicious/risk` 事件，保留最近 64 条历史）。
- **状态**：`FallbackDirect=false` 且无可用 IP → `ErrNoProxyExit`：server 返回 503、不罚账号、不换号重试。

## 记账口径（loomy 版）

| 信号 | 动作 |
|---|---|
| 传输错误 / HTTP 5xx | `RecordFailure` |
| HTTP 401（登录态失效，如 100002）/ HTTP 403（账号封禁） | `RecordRisk` |
| 模型回落（`modelGuard` 命中、非全局回落） | `RecordRisk`（`NoteProxyRisk`） |
| HTTP 200 业务错误信封（改判 502 后） | 按最终 502 记 `RecordFailure`（不记成成功） |
| 2xx | `RecordSuccess`（`Requests++` 一次）；token 由 `NoteProxySuccessUID` → `AddTokens` 另记，不重复计请求 |
| 429「模型服务当前繁忙」/ 4xx 请求错误 | **不记账**（429 是 provider 全局拥塞，非出口问题） |

## 配置（`config.json` → `proxy_pool`）

键名用 `proxy_pool`（不是源仓库的 `proxy`），避免与旧字符串字段 `proxy` 冲突。默认 `enabled=false`，关闭时行为与直连完全一致。
每个字段亦可用环境变量覆盖：`LOOMY_PROXY_POOL_ENABLED` / `_PROVIDER` / `_SECRET_ID` / `_SECRET_KEY` / `_USERNAME` / `_PASSWORD` / `_MAX_IPS` / `_DIRECT_MAX` / `_IP_CAPACITY` / `_TTL_SECONDS` / `_ACCOUNTS_PER_IP` / `_FALLBACK_DIRECT`。

| 键 | 默认 | 说明 |
|---|---|---|
| `enabled` | `false` | 开关 |
| `provider` | `kuaidaili` | `kuaidaili`（快代理私密代理）\| `none`；**改动需重启** |
| `secret_id` / `secret_key` | `""` | 快代理 API 凭据（面板回显脱敏） |
| `order_id` | `""` | 老版 orderid 接口才需要 |
| `username` / `password` | `""` | 代理鉴权；留空自动从快代理获取 |
| `direct_max_concurrency` | `10` | 在飞并发 ≤ 此值全部直连 |
| `ip_capacity_concurrency` | `18` | 单个 IP 并发承载 |
| `max_ips` | `8` | 同时在线 IP 上限（0 = 不限） |
| `ttl_seconds` | `7200` | 单 IP 预期寿命（兜底） |
| `check_interval_seconds` | `60` | 主动验活间隔（0 = 关闭） |
| `probe_url` | `""` | 本地验活地址（供应商无验活接口时兜底） |
| `accounts_per_ip` | `40` | 账号—IP 固定分组（0 = 纯哈希） |
| `fallback_direct` | `true` | 无可用 IP 时回退直连；`false` = 返回 503 |

- `Public()` 脱敏 `secret_key`/`password` 为 `…（已设置）`；保存时 `saveConfig` 把 patch 与当前 `proxy_pool` 合并（避免部分字段 patch 冲掉其它字段）并还原占位符，空数值跳过不覆盖。
- 面板设置弹层：取值时数值框留空跳过不提交；文本空串照常提交（可清空凭据）；`fallback_direct` 缺键默认 `true`。

## 面板

- 视图「代理池」：状态头 + 策略 chips + 4 项 KPI + 活跃 IP 表（TTL 进度条）+ 生命周期事件表；「代理设置」弹层含 15 个字段与容量换算器。
- 接口（均走 `withAuth`）：
  - `GET /panel/api/proxy/status` → `{ok, enabled, snapshot}`（`proxyPool==nil` 时 `enabled=false`，`provider≠kuaidaili` 时 `message` 说明需重启）
  - `POST /panel/api/proxy/balance` → 供应商余额/剩余提取量（失败也回 snapshot + error）
  - `GET /panel/api/proxy/events?lines=200` → `proxy-events.jsonl` 尾部
- 配置走 `POST /panel/api/config`，只提交 `proxy_pool` 段；provider 变更返回 `restart_required: ["proxy_pool.provider"]`。

## 文件

| 文件 | 内容 |
|---|---|
| `internal/proxy/{types,pool,provider_kuaidaili,proxy_test}.go` | 代理池与快代理适配（源实现迁移 + `SetOnRetire` / `AddTokens` / 空 uid 不写绑定） |
| `internal/upstream/proxy.go` | `ProxyRouter`（PickForAccount/FallbackAllowed/Record*/AddTokens）、`clientFor`、`proxyHTTP`、`EvictProxyClient`、`recordExit`、`ProxyAddrForUID`、`NoteProxyRisk`、`NoteProxySuccessUID`、`IsNoProxyExit` |
| `internal/upstream/client.go` | `Do`/`WorkspaceSummary`/`DailyCheckIn` 走 `clientFor`，按最终状态 `recordExit`；全局 `proxy` 设到 `transport.Proxy` |
| `internal/account/account.go` | 全局 `proxy` 设到 `transport.Proxy`；`SetProxyLookup` + `CallWithProxy`（登录链路按账号出口） |
| `internal/server/handler.go` | `ProxyLoadReporter`、`withAuth` 采样、6 处 `Upstream.Do` 的 `IsNoProxyExit` → 503、`record()` 补 token |
| `internal/server/retry.go` | `attemptTrace.tokens`（`addTokens`/`totalTokens`） |
| `internal/server/modelcheck.go` | `modelGuard` 命中 → `NoteProxyRisk` |
| `internal/panel/proxy.go` | 3 个代理接口 + `ProxyConfigOf`（main 复用）+ `proxyPoolToMap` |
| `internal/panel/{panel.go,index.html,app.js}` | 面板字段、路由、热应用、脱敏还原、第 8 视图与设置弹层 |
| `cmd/server/main.go` | 构造 provider/pool/adapter、注入 resolver/lookup/onRetire/h.SetProxyPool/pl.SetProxyPool/accClient.SetProxyLookup、typed-nil 防护 |
| `internal/config/config.go` | `ProxyPoolConfig`、`DefaultProxyPool`、normalize、`Public` 脱敏、`Save` 重启识别、环境变量 |
| `internal/pool/pool.go` | `UIDForSession(session)` |

## 风险与注意

- **IP 跳变**：活跃 IP 数变化时按 `gid % len(active)` 映射会让部分账号换 IP（实测 12%–62%）；`accounts_per_ip` 分组保同组同步。
- **代理质量**：先小规模（`max_ips=2`、`fallback_direct=true`）试跑，观察 `proxy-events.jsonl` 的 `invalid/suspicious` 比例。
- **带宽**：loomy 峰值 ~18.3M tok/min，单 IP 2 Mbps ≈ 3.7M tok/min，`max_ips=8` 有冗余；不够时下调 `ip_capacity_concurrency` 让 IP 数翻倍。
- **429 不记账**：切勿把 provider 全局繁忙当风控摘 IP（会打光整池）。
- 全局 `config.proxy` 是直连时的兜底出口；账号级 `Account.Proxy` 与代理池优先于它。
- 未做：`usage.jsonl` 记录出口 IP（`usage.Record` 加 `proxy` 字段，属台账扩展，与代理池闭环无关）。
