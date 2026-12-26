<p align="center">
  <h1>Loomy2API Panel</h1>
</p>

<p align="center">
  <b>把讯飞 Loomy 账号变成 OpenAI / Anthropic 兼容 API 的多账号网关 · 附 Web 管理面板</b><br>
  账号池轮转 · 熔断与冷却 · 会话粘性 · 流式 / 非流式 · 零第三方依赖 · 单二进制
</p>

<p align="center">
  <img alt="Go" src="https://img.shields.io/badge/Go-1.26.10-00ADD8?logo=go&logoColor=white&style=flat-square">
  <img alt="API" src="https://img.shields.io/badge/API-OpenAI%20%7C%20Anthropic-412991?style=flat-square">
  <img alt="Deploy" src="https://img.shields.io/badge/Deploy-Single_Binary%20%7C%20Docker-2496ED?style=flat-square">
  <img alt="License" src="https://img.shields.io/badge/License-MIT-green?style=flat-square">
</p>

---

> 上游服务为讯飞 Loomy（`loomyad.xunfei.cn`），**非官方、未获授权**；仓库不含任何账号、token 或密钥。
> 上游随时可能收紧导致通道不可用；因使用非官方客户端导致的账号风控 / 封禁，由使用者自行承担。

## 本仓库（fork）

这是一个**自用 fork**，在上游基础上做了协议对齐、限流退避、模型守卫、面板增强与短效代理池等改动，日常在本机 Docker 里跑（改动清单见下）。

| 项 | 值 |
|---|---|
| 上游仓库（`upstream`） | `git@github.com:misakano7545/loomy2api-panel.git` |
| Fork（`origin`） | `git@github.com:jornlin/loomy2api-panel.git` |
| 分叉基线 | `609d437`（上游 `main`，2026-11 初） |
| 默认模型 | `deepseek-v4.1-flash-1214`（DeepSeek V4.1 Flash） |

### 上游参数与同步

本 fork 只读跟随上游，**所有改动都以独立分支 + PR 的形式提交**（`jornlin` 对上游仓库没有写权限）：

```bash
# 首次：如果本地只有一个 remote
git remote add upstream git@github.com:misakano7545/loomy2api-panel.git

# 跟随上游
git fetch upstream
git checkout main && git merge upstream/main
git push origin main
```

> 上游「血统」说明见本文件末尾；上游 README 里关于维护者个人状况的段落与本 fork 无关，已移除。

## 本仓相对上游的改动

在上游基础上做了以下改动（详见 [docs/FORK.md](docs/FORK.md)）：

| 类型 | 一句话 |
|---|---|
| fix(server) | 图片标记改写从「按模型名通配」收紧为显式白名单（prompt_tokens 109,418 → 361） |
| fix(bridge) | `/v1/responses` 与 `/v1/messages` 不再把图片降级成文本 |
| perf(panel) | 长列表统一分页、表头排序、积分构成页并发 + 缓存；`credit_history` 58s → 0.03s |
| fix(pool) | 登录态判据：本地 14 天到期不作判据，401 先复核再判死；每日赠送额度优先 + 尾巴保护 |
| feat(panel) | 邀请码能力（总览 / 扫描 / 绑定预演 / 兑换码 / 新号首登归因）；账号池单号测活 |
| feat(server) | 模型一致性守卫：回包 model 被上游偷换就丢弃/换号/记账 |
| feat(pool) | 上游繁忙 429 改为「账号×模型」级递增退避阶梯 + 全池繁忙动态降速闸（`poolgate.go`） |
| feat(protocol) | 请求头对齐 Loomy 2.0.2 原生（默认不发 `token`/`loomy-version`）；每日积分接入 2.0 `points-summary` + `daily-check-in` 自动领取 |
| feat(proxy) | 短效代理池（`proxy_pool`）：IP 并发槽位池（每 IP 15 个并发槽位，任何账号可占任意槽位）；账号级 `Account.Proxy` 与全局 `proxy` 兜底。见 [docs/PROXY-POOL.md](docs/PROXY-POOL.md) |

全部改动均有回归测试，`go build ./...` / `go vet ./...` / `go test ./...` 通过。

## 项目简介

Loomy2API 是一个自托管的 **反向代理网关**，把讯飞 Loomy（`loomyad.xunfei.cn`）的账号
包装成统一的、兼容 OpenAI 与 Anthropic 双协议的 API 服务。

- 官方不提供 OpenAI 形态的开放 API。本项目通过**手机号 + 密码服务端登录**拿到登录态
  （`session`），并用它作为上游 Bearer token；
- 面向**个人多账号**场景：多号共享、单号故障自动换号、冷却 / 熔断防雪崩、会话粘性保证多轮不跳号；
- 对客户端暴露 `chat_completions`、`codex_responses` 与 `anthropic_messages`，
  模型名原样交给上游。

> ⚠️ 本项目是**非官方**网关，仅限本人授权账号、本机 / 私有环境自用。
> 使用者需自行遵守上游服务条款。详见[安全与合规](#安全与合规)。

协议细节见 **[docs/PROTOCOL.md](docs/PROTOCOL.md)**；代理池见 **[docs/PROXY-POOL.md](docs/PROXY-POOL.md)**；
429 / 风控研究与降速策略见 **[docs/LOOMY-RISK-ANALYSIS.md](docs/LOOMY-RISK-ANALYSIS.md)**；
2.0 客户端迁移记录见 **[docs/CLIENT-2.0-MIGRATION.md](docs/CLIENT-2.0-MIGRATION.md)** 与 **[docs/CLIENT-2.0-CHECKLIST.md](docs/CLIENT-2.0-CHECKLIST.md)**。

## 核心能力

| 能力 | 说明 |
|---|---|
| 🔑 **密码自动登录** | 存手机号 + 密码，网关自己走 RSA + HMAC-SHA1 签名登录，14 天登录态到期自动重登 |
| 📅 **每日积分自动领取** | 2.0 每日积分走 `GET {workspace_base}/api/workspace/auth/points-summary` + `POST .../points/daily-check-in`（幂等领 5000）；额度刷新 / 跨日 / 登录 / 面板签到都会自动领取。0.9 的 `points/first-login` 仍调（邀请码、新手任务、日消耗口径），但每日额度以 2.0 为准 |
| 🎁 **新手任务直领** | 上游 8 个新手任务合计 **10000 积分**，服务端不校验前置行为，网关纯 API 直领、零 token 消耗 |
| 🚫 **失效模型台账** | 上游对已下架模型回 404（与账号无关）→ 记成模型级台账、从目录隐藏、请求直接 404，**不罚账号**，30 天 TTL 自愈 + 面板可手动解除 |
| 🔒 **严格模型校验** | 上游对认不出的模型名不报错，而是静默用默认模型执行（`no-such-model-xyz` → 实际跑默认模型）。网关在目录层面直接 404，避免客户端拿到「成功」的错答案 |
| 🆓 **模型限免识别** | 上游没有结构化倍率字段，倍率与「限时免费」都写在展示名里 → 网关解析出限免标记，面板出「限免」标签与排序 |
| 🖼️ **图像模型分道** | `type=image` 的模型只能走 `/v1/images/generations`，网关在对话端点直接 400 指路，不让请求白烧上游、连带把账号打进 404 短冷却 |
| 🔄 **多账号池** | 余额加权 + 成本分层 + 加权随机选号，Top-5 短名单 + 防惊群；每日赠送额度优先花，长期积分垫后 |
| 🧭 **短效代理池** | IP 并发槽位池（每 IP 15 个并发槽位，任何账号可占任意槽位，请求结束归还；快代理私密代理，优先走 IP：有请求即按并发取 IP，有 IP 有空位一定走 IP）；IP 在 TTL 生命周期内始终可用（失败/风控只统计不摘除，仅到期/验活确认失效退出，人工释放只限确实不可用的 IP）；无可用 IP 时按直连兜底上限（`direct_max_concurrency`）受限回退直连，避免过多暴露本地 IP；面板标注每个 IP 状态（可用/待自测/自测失败/已失效/已到期）与自测（验活）结果，支持立即自测；账号级 `Account.Proxy` 与全局 `proxy` 兜底，详见 [docs/PROXY-POOL.md](docs/PROXY-POOL.md) |
| 🛡️ **熔断与冷却** | 429 软冷却指数退避、429「模型服务当前繁忙」按「账号×模型」级**递增退避阶梯**（15s→30s→1m→3m→5m→10m→15m→30m→1h→3h→6h→12h，成功清零，到期半开探测；不罚整号）、404 短冷却、额度耗尽硬冷却到次日 00:00、连败熔断（上游 5xx 为全局故障不罚号，计入降速闸）、单号在途租约 |
| 🧲 **会话粘性** | 同一会话尽量绑定同一账号，TTL 滚动续期，失败自动解绑 |
| ⚡ **双协议** | OpenAI `chat_completions` + `responses`，Anthropic `messages`（流式、工具调用、**图片输入**） |
| 🧠 **思考链透传** | 上游 `reasoning_content` → Anthropic `thinking` 块 / Responses `reasoning` 项，不静默丢弃 |
| 🕐 **长任务不掐断** | 非流式长请求内部转流式取数再聚合，绕开上游 ~60s 的 504 |
| 📊 **可观测** | 每请求一行表格日志（TTFB / token 速率）、`/status`、`/healthz`、`/metrics`、请求台账落盘 |
| 💾 **状态持久化** | 池状态原子落盘（含额度快照）；用量台账 JSONL 追加，重启不清零 |
| 🖥️ **Web 管理面板** | 内嵌单页（明暗主题），八个视图：账号池（签到/余额/暂停选号/解冻/模型锁池）、用量、积分构成、邀请码、模型档位、代理池、配置、日志；长列表统一分页 |
| 📦 **零依赖** | 全部标准库，`go build` 即可，无 cgo、无 npm、无外部构建步骤 |

## 快速开始

### 方式一：直接跑二进制

```bash
go build -o loo2api ./cmd/server
./loo2api -config config.json     # 首次自动生成 config.json，并在日志里打印随机 api_key
```

打开 `http://127.0.0.1:17890/panel/`，用日志里的 `api_key` 进入面板，
在「账号池 → 添加账号」填手机号与密码，保存即自动登录。

### 方式二：Docker

```bash
cp config.example.json config.json     # 按需改 listen / api_key（必做：compose 挂载的就是这份）
docker compose up -d --build           # auths/、data/、config.json 都挂出来
docker compose logs -f                 # 看首启生成的 api_key
```

面板：`http://127.0.0.1:17890/panel/`，输入 `api_key` 进入（与 `/v1` 同一把钥匙）。
个人服务端一键部署（本地测试 → 确认已推送 → ssh 拉取重建 → 健康检查）：`scripts/deploy_server.sh`（`--help` 看选项）。

> 国内机器拉不到 `docker.io` 时，用本机 `Dockerfile.local`：它把基础镜像与 apk 源都换成国内镜像
> （不入库，由 `docker-compose.override.yml` 自动启用；见服务端 `DEPLOY-NOTES.md`）。

### 客户端接入

```bash
# OpenAI 兼容客户端
export OPENAI_BASE_URL=http://127.0.0.1:17890/v1
export OPENAI_API_KEY=sk-loomy-xxxxxxxx

curl $OPENAI_BASE_URL/chat/completions \
  -H "Authorization: Bearer $OPENAI_API_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"model":"deepseek-v4.1-flash-1214","messages":[{"role":"user","content":"你好"}],"stream":true}'
```

```bash
# Claude Code 等 Anthropic 客户端
export ANTHROPIC_BASE_URL=http://127.0.0.1:17890
export ANTHROPIC_AUTH_TOKEN=sk-loomy-xxxxxxxx

curl $ANTHROPIC_BASE_URL/v1/messages \
  -H "x-api-key: $ANTHROPIC_AUTH_TOKEN" \
  -H 'anthropic-version: 2023-06-01' \
  -H 'Content-Type: application/json' \
  -d '{"model":"deepseek-v4.1-flash-1214","max_tokens":1024,"messages":[{"role":"user","content":"你好"}]}'
```

```bash
# Codex / Responses API
curl http://127.0.0.1:17890/v1/responses \
  -H "Authorization: Bearer $OPENAI_API_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"model":"deepseek-v4.1-flash-1214","input":"你好"}'
```

### 带图请求

三条协议都接受图片（data URI 或 http(s) URL），网关按协议翻译成上游的 `image_url`：

```bash
# OpenAI 形态
-d '{"model":"deepseek-v4.1-flash-1214","messages":[{"role":"user","content":[
      {"type":"text","text":"这张图里有什么"},
      {"type":"image_url","image_url":{"url":"data:image/png;base64,…"}}]}]}'

# Anthropic 形态
-d '{"model":"deepseek-v4.1-flash-1214","max_tokens":400,"messages":[{"role":"user","content":[
      {"type":"text","text":"这张图里有什么"},
      {"type":"image","source":{"type":"base64","media_type":"image/png","data":"…"}}]}]}'
```

## 端点一览

| 方法 | 路径 | 协议 | 说明 |
|---|---|---|---|
| POST | `/v1/chat/completions` | OpenAI | 主对话端点（也接受无 `/v1` 前缀） |
| POST | `/v1/responses` | OpenAI Responses | Codex 等客户端 |
| POST | `/v1/messages` | Anthropic | Claude Code 等（也接受 `/messages`） |
| GET | `/v1/models` | OpenAI | 模型目录（上游优先，失败回落内置表）；图像模型额外带 `endpoint` / `supports_chat=false` |
| POST | `/v1/embeddings` | OpenAI | 向量 |
| POST | `/v1/images/generations` | OpenAI | 生图 |
| POST | `/v1/search` | — | 内置联网检索通道 |
| GET | `/v1/points` | — | 全池额度 |
| GET | `/status` | — | 账号池状态（需鉴权） |
| GET | `/healthz` | — | 健康检查（有可用账号 200，否则 503） |
| GET | `/metrics` | Prometheus | 指标文本 |
| GET | `/panel/` | — | Web 管理面板 |
| POST | `/panel/api/accounts/{name}/checkin` | — | 单号签到（2.0 `daily-check-in` 幂等 + 0.9 `first-login`） |
| POST | `/panel/api/checkin_all` | — | 全量签到（跳过禁用/登录态失效） |
| POST | `/panel/api/onboarding_all` · `/accounts/{name}/onboarding` | — | 领新手任务（幂等） |
| GET | `/panel/api/dead_models` · `/dead_models/{model}/clear` | — | 失效模型台账与手动解除 |
| POST | `/panel/api/accounts/{name}/remark` | — | 账号备注（落盘 `auths/<账号>.json`） |
| POST | `/panel/api/accounts/{name}/pause` · `/resume` | — | 暂停选号（照常签到/刷额度）与恢复 |
| GET | `/panel/api/packages` | — | 积分构成（缓存 120s，`?force=1` 刷新） |
| GET | `/panel/api/credit_history` | — | 积分流水（跨账号按时间，缓存 60s） |
| POST | `/panel/api/sms/send` · `/panel/api/sms/login` | — | 短信验证码登录 |
| GET | `/panel/api/proxy/status` | — | 代理池运行快照（活跃 IP / 并发 / 统计；`enabled` 反映是否运行） |
| POST | `/panel/api/proxy/balance` | — | 立即刷新供应商余额 / 剩余提取量 |
| GET | `/panel/api/proxy/events?lines=200` | — | 代理 IP 生命周期日志尾部 |
| POST | `/panel/api/proxy/check` | — | 立即自测（验活）：`{"addr":"..."}` 或 `{"all":true}` / 空 body（全部活跃 IP） |
| POST | `/panel/api/proxy/release` | — | 人工释放不可用 IP（`{"addr":"..."}` 或 `{"all":true}`；仅 `invalid`/`expired`，健康活跃 IP 返回 409） |

鉴权同时接受 `Authorization: Bearer <key>` 与 `x-api-key: <key>`。

## 配置

配置是单个 `config.json`，首次启动自动生成（含随机 `api_key`）。
所有键也可用环境变量覆盖（`LOOMY_` 前缀，如 `LOOMY_LISTEN`、`LOOMY_API_KEYS`）。
完整注释版见 **[config.example.json](config.example.json)**。

| 键 | 默认 | 说明 |
|---|---|---|
| `listen` | `:17890` | 监听地址（改动需重启） |
| `api_keys` | `[]` | 网关密钥，空 = 不鉴权（**勿暴露公网**） |
| `auth_dir` | `./auths` | 账号凭证目录（改动需重启） |
| `state_file` | `./data/state.json` | 池状态文件（改动需重启） |
| `upstream` | `https://loomyad.xunfei.cn/api/v1` | 上游模型网关（改动需重启） |
| `workspace_base` | `https://loomy.xunfei.cn` | 2.0 积分/签到服务（与官网同源）：读 `auth/points-summary`、`POST points/daily-check-in` 领每日积分；空 = 用默认（改动需重启） |
| `default_model` | `deepseek-v4.1-flash-1214` | 未指定模型时用（当前上游目录里的 DeepSeek V4.1 Flash；旧值 `deepseek-v4-flash-0731` 已 404） |
| `image_tag_models` | `[]` | 需要把 data URI 图改写成 `<image_base64>` 标记的模型（**默认空 = 透传标准 image_url**，见上文改动 1） |
| `strategy` | `weighted` | `weighted` / `round_robin` / `balance` / `lru` |
| `pick_top_n` | `5` | 加权选号短名单大小 |
| `max_inflight_per_account` | `0` | 单号在途上限（0 = 不限） |
| `balance_floor` | `0` | 积分保底：低于此值停止接单（0 = 关闭） |
| `sticky_ttl_seconds` | `1800` | 会话粘性 TTL（0 = 关闭） |
| `soft_rate_base_seconds` | `600` | 429 软冷却基数 |
| `soft_rate_max_seconds` | `7200` | 软冷却封顶 |
| `busy_ladder` | `true` | 上游繁忙 429（模型服务当前繁忙）的「账号×模型」级**递增退避阶梯**：首次 15s，连续命中逐级升档 `15s→30s→1m→3m→5m→10m→15m→30m→1h→3h→6h→12h`，成功一次清零；同一退避窗口内重复命中不升档；到期后半开探测（同号同模型只放 1 个并发）。不罚整号、不罚其它模型。目的：换号重试不会在几秒内反复打回同一批被限流的号 |
| `breaker_threshold` | `5` | 连败多少次熔断（上游 5xx/繁忙 429 是全局故障，不计入账号连败） |
| `keepalive_min_tokens` | `1500` | 非流式长任务阈值（超此值内部转流式） |
| `keepalive_early_seconds` | `10` | 非流式请求等上游首帧超此秒数就先发 200 头+空白保活，防调用方 30/60s 超时断开（0 = 关闭） |
| `max_retries` | `2` | 普通错误（400/422 等）换号重试次数 |
| `busy_retries` | `12` | 上游繁忙 / 5xx / 429 额外换号次数（叠加在 `max_retries` 上）。429「模型服务当前繁忙」是上游 provider 全局拥塞，多试用于跨过几十秒繁忙窗口；同一模型的并发重试由共享闸门错峰 |
| `busy_retry_delay_ms` | `250` | 上游类错误换号前的基础退避（毫秒，±50% 抖动、按尝试递增，封顶 4×）；并发重试按同模型共享闸门错峰 |
| `busy_retry_budget_ms` | `20000` | 上游类错误重试的总时间预算（毫秒，从请求进入起算，超时不再继续重试；0 = 不限制）；避免错峰排队 + 多次重试拖进调用方 60s 超时 |
| `pool_busy_throttle` | `true` | 全池级上游繁忙动态降速闸：按模型滑动窗口统计「上游不健康」占比（429 繁忙 + 5xx/传输故障 ÷ 429+5xx+200 成功；模型回落、客户端取消、业务 400 不计入分母），偏高时自动降档并发（健康态不限并发；超过低阈值降到 4，超过高阈值降到 1 + 平滑放行），避免繁忙波峰里 247 个号并发补打放大拥塞 |
| `pool_busy_throttle_window_seconds` | `60` | 降速闸统计窗口（秒） |
| `pool_busy_throttle_min_samples` | `12` | 窗口内最少样本数：不足时样本里只要出现过 429/上游故障就按最低速（繁忙波峰往往每 60s 只有十几次尝试） |
| `pool_busy_throttle_low_ratio` / `high_ratio` | `0.25` / `0.60` | 上游不健康占比达到低阈值降半速、达到高阈值降最低速 |
| `pool_busy_throttle_max_concurrent` | `8` | 降档基准并发（半速上限 = 该值/2 = 4；0 = 关闭降速闸，健康态不限并发） |
| `pool_busy_throttle_min_concurrent` | `1` | 单模型最低并发上限 |
| `legacy_headers` | `false` | 是否对全部请求发 1.x 遗留头（`token` 双写 + `loomy-version`）。默认 false：对齐 2.0.x 原生（只发 Authorization Bearer；0.9 端点 `points/*`/`onboarding/*`/`/models` 仍单独补 `token` 头，上游只认它）；true 回退旧行为 |
| `x_loomy_client` | `loomy-desktop/2.0.2` | 对齐当前 Loomy 桌面客户端版本；空 = 不发。不要填本机 `~/.loomy` 的真实 device-id |
| `proxy` | `""` | 全局出口代理（旧字段，保留键兼容）；账号级 `proxy` 可单独覆盖 |
| `proxy_pool` | 见下 | 短效代理池（优先走 IP）：有请求即按并发取快代理私密代理 IP，有 IP 有空位一定走 IP；IP 并发槽位池（任何账号可占任意槽位），生命周期内始终可用；无可用 IP 时受限回退直连。详见 [docs/PROXY-POOL.md](docs/PROXY-POOL.md) |
| `proxy_pool.enabled` | `false` | 代理池开关；关闭时全部请求走原生直连 |
| `proxy_pool.provider` | `kuaidaili` | 供应商：`kuaidaili`（快代理私密代理）\| `none`；**改动需重启** |
| `proxy_pool.secret_id` / `secret_key` | `""` | 快代理 API 凭据（控制台 → API 安全）；面板回显脱敏 |
| `proxy_pool.order_id` | `""` | 快代理旧版 orderid 接口才需要；新版凭据接口留空 |
| `proxy_pool.username` / `password` | `""` | 代理鉴权用户名/密码；留空自动从快代理获取 |
| `proxy_pool.direct_max_concurrency` | `10` | 直连兜底并发上限：无可用 IP/槽位时最多允许该并发数直连（`0` = 不直连，超过返回 503）；有 IP 时始终优先走 IP |
| `proxy_pool.ip_capacity_concurrency` | `15` | 单个代理 IP 的并发槽位数（任何账号的请求都可占任意槽位） |
| `proxy_pool.max_ips` | `8` | 同时在线的最大 IP 数（0 = 不限） |
| `proxy_pool.ttl_seconds` | `7200` | 单个 IP 预期寿命兜底（真实剩余有效期以快代理 `getdpsvalidtime` 为准）；到期先验活确认，仍可用则刷新有效期继续用，不可用才标 `expired`；生命周期内不因失败/风控摘除 |
| `proxy_pool.check_interval_seconds` | `60` | 主动验活间隔（0 = 关闭） |
| `proxy_pool.probe_url` | `""` | 本地验活探测地址（供应商无验活接口时兜底）；空 = 不探测 |
| `proxy_pool.fallback_direct` | `true` | 无可用 IP/槽位（或代理未启用）时是否回退原生直连（受 `direct_max_concurrency` 限制）；`false` = 返回 503 |

代理池的每个字段也可用环境变量覆盖：`LOOMY_PROXY_POOL_ENABLED` / `_PROVIDER` /
`_SECRET_ID` / `_SECRET_KEY` / `_USERNAME` / `_PASSWORD` / `_MAX_IPS` / `_DIRECT_MAX` /
`_IP_CAPACITY` / `_TTL_SECONDS` / `_FALLBACK_DIRECT`。

面板里改配置会区分**热生效**与**需重启**：`listen` / `auth_dir` / `state_file` /
`upstream` / `account_base` / `workspace_base` / `proxy_pool.provider`
改动后需重启，其余立即生效。

## 架构

```
cmd/server/           入口：配置 → 账号池 → 上游客户端 → 网关 + 面板 → HTTP
internal/
  account/            账号服务客户端：HMAC-SHA1 签名、RSA 加密、登录
  upstream/           模型网关客户端（含必需头与 camelCase 坑；proxy.go 按账号选出口）
  proxy/              短效代理 IP 池：优先走 IP / 并发槽位池 / 到期验活 / 快代理适配
  pool/               账号池：选号 / 冷却 / 熔断 / 粘性 / 在途 / 持久化
  bridge/             Anthropic ↔ OpenAI、Responses ↔ OpenAI 翻译（图片保真见 chatcontent.go）
  server/             HTTP 网关：入站解析、换号重试、SSE 转发/聚合
  panel/              内嵌管理面板（go:embed）
  usage/              请求台账（环形缓冲 + JSONL）
  httpauth/           常量时间 Bearer 校验
  config/             配置加载 / 保存 / 脱敏
```

### 选号是怎么算的

```
weight = 余额占比 ×10  +  闲置补偿 ×1  +  成功率 ×3
```

取权重 Top-5 组成短名单，再在名单内做加权随机抽签。
只取最大值会让单号被打爆，纯随机又会让低权重号白拿流量，Top-N + 抽签兼顾两者。

**会话粘性用「最后一条 user 消息」派生会话键**——常见客户端每轮重发完整历史，
若用首条 user 派生，键永远不变，粘性会永久锁死同一账号，多账号池退化成单账号
（参考实现里实测请求分布 779:13）。取最后一条后，多轮对话每轮键都变，
粘性只对「同一条消息的重试」生效。

## 开发

```bash
go build ./...        # 构建
go vet ./...          # 静态检查
go test ./...         # 单测（含代理池 / 429 降速闸 / 模型一致性等回归）
gofmt -l .            # 格式检查（应无输出）
```

测试覆盖：签名与 RSA 往返、选号分布与排他、冷却退避与封顶、熔断、模型级冷却、
积分保底、粘性 TTL 与容量、错误分类、SSE 解析与聚合、Anthropic/Responses 双向翻译
（含工具调用、思考链与**图片块**）、图像模型在对话端点被本地 400 拦住且不打上游、
未知模型在目录层面 404 且不打上游、账号备注落盘与额度刷新后不丢、404 记模型台账不罚账号、
每日赠送额度优先分档、额度冷却终点为自然日 00:00、新手任务幂等、配置读写与脱敏、
鉴权、面板渲染与安全头、台账落盘与重启恢复。

## 安全与合规

- **凭证存储**：`auths/*.json` 以 0600 权限保存手机号与密码（**明文**）。这是
  「登录态 14 天到期后无人值守自动重登」的必要代价——上游没有 refresh token。
  请确保该目录不在备份 / 同步盘的共享范围内。
- **鉴权**：`api_keys` 为空时 `/v1/*` 与 `/panel/api/*` **完全不鉴权**，仅适合
  `127.0.0.1` 本机或可信内网。放到公网前必须设置 `api_keys`（面板登录与 `/v1/*` 用同一把）。
- **面板**：内嵌页带严格 CSP（`default-src 'none'`、无内联脚本）、`X-Frame-Options: DENY`、
  `Referrer-Policy: no-referrer`；配置视图与账号视图都不回显密钥或完整 session。
- **合规边界**：个人自用的协议互操作实现，**不得用于贩卖、共享他人账号、
  批量薅取免费额度或任何违反上游条款的用途**。

## 免责声明

本项目仅供学习和研究使用。使用者需遵守上游服务条款，自行承担使用风险
（包括账号封禁、条款违约等）。作者不对任何因使用本项目产生的直接或间接损失负责。

## 血统与致谢

- 上游仓库：[misakano7545/loomy2api-panel](https://github.com/misakano7545/loomy2api-panel)
  （面板骨架与配置口径与同族的 [workbuddy2api-panel](https://github.com/misakano7545/workbuddy2api-panel) 对齐）。
- 上游服务为讯飞 Loomy（`loomyad.xunfei.cn`），非官方、未获授权，**不是本项目的上游**。
- 本 fork 的改动见上文「本仓相对上游的改动」，以 PR 形式提交给上游。

## License

[MIT](LICENSE)
