# Loomy 客户端 2.0.0 迁移：完整检查清单

> 审视视角：从原始需求出发，逐项对照“客户端的真实行为 / 仓库现状 / 迁移后状态 / 验证证据”。
> 代码基线：`372e760`（`feat/loomy-client-2.0`）；客户端：`Loomy.app` 2.0.0。
> 证据类型：**[源]** 客户端源码取证 · **[测]** 单测 · **[探]** 上游真实账号探针 · **[E2E]** 容器端到端。

---

## A. 需求层：逐项对照（原话 → 落实 → 证据）

| # | 需求原话 | 具体要求 | 落实 | 证据 |
|---|---|---|---|---|
| A1 | “接口参数…都有变化” | 核对每个请求的字段与结构 | 签名 9 行、信封 6 字段、鉴权头、归属头全部逐项比对，**均未变化** | 报告 §1.1–§1.5；[源] `caccount-transport.js#accountHeaders/base()` |
| A2 | “客户端标识” | 核对客户端自报身份 | 2.0 去掉 `loomy-version`，新增 `X-Loomy-Client` / `X-Loomy-Kernel` / `X-Loomy-Device-ID`；已迁移 | [源] `client-identity.js`、`core-fetch.js`；[探] 带/不带头均 200 |
| A3 | “请求参数” | 参数与协议未变 | `openai-chat` 默认协议、`reasoning_efforts` 等字段一致 | 报告 §1.5 |
| A4 | “接口地址” | 核对所有 Base URL 与路径 | 三个域名均不变；模型目录新增 `/desktop/models` | [探] 旧新端均 200；[E2E] 日志 `来源 /desktop/models（2.0.0）` |
| A5 | “必要能力同步” | 2.0 新增的必需能力 | 已迁移身份头 + 新目录端点；未迁移的均已归因（见 C 组） | 报告 §1.6 |
| A6 | “保持两边最新一致” | 仓库文档与客户端对齐 | `PROTOCOL.md` 版本基准改为 2.0.0，字段表补 §2.1 | 文档 diff |
| A7 | “完整业务闭环” | 登录→目录→对话→计费 | 真实账号跑通目录与对话，计费正确扣减 | [E2E] `points_consumed: 1` |
| A8 | “自测验收通过” | 自动化 + 实机 | 全量单测 + 端到端 + 回退分支 + 头部对照 | 见 D 组 |
| A9 | “满足全部交付” | 提交、推送、文档齐全 | 2 个提交、支已推送 | 见 E 组 |

---

## B. 迁移正确性（已实施）

| # | 检查项 | 状态 | 证据 |
|---|---|---|---|
| B1 | `DefaultLoomyVersion` = 2.0.0 | ✅ | [测] `TestClientIdentityDefaults` |
| B2 | `X-Loomy-Client` 默认 `loomy-desktop/2.0.0` | ✅ | [测] 同上 + `TestHeadersIdentityCompat` |
| B3 | Kernel / Device 头默认不发 | ✅ | [测] `TestHeadersIdentityCompat` |
| B4 | 身份头不挤占鉴权头（Authorization / token / traceparent） | ✅ | [测] `TestHeadersIdentityCompat` |
| B5 | 非法身份值清空不发送 | ✅ | [测] `TestNormalizeIdentityRejectsIllegal` |
| B6 | 目录优先 `/desktop/models` | ✅ | [测] `TestModelsPrefersDesktop`；[E2E] 来源日志 |
| B7 | 新端点失败回退 `/models` | ✅ | [测] `TestModelsFallbackToLegacy`；[E2E] 代理注入 404 → `回退 /models` |
| B8 | 两端都失败时错误含两个状态码 | ✅ | [测] `TestModelsBothFail` |
| B9 | 签名与 2.0 客户端逐字一致 | ✅ | [测] `TestSignerGolden2`（向量由客户端原函数实算） |
| B10 | 路径转义口径一致（`%20`、`!'()*` → 大写 hex） | ✅ | [测] `TestSignerGolden2` |
| B11 | 环境变量可覆盖三项身份头 | ✅ | `LOOMY_CLIENT_IDENTITY` / `LOOMY_KERNEL_IDENTITY` / `LOOMY_DEVICE_IDENTITY` |
| B12 | `config.example.json` 同步 | ✅ | JSON 解析通过 |

---

## C. 2.0 新增能力：迁移决策与理由

| # | 能力 | 是否迁移 | 理由 |
|---|---|---|---|
| C1 | `X-Loomy-Device-Token` / `X-Loomy-Risk-Authorized` | ❌ | 客户端源码明确：证据缺失**不阻塞**请求；获取需腾讯 SDK 与用户授权交互，自动化风险高 |
| C2 | `X-Loomy-Billing-Idempotency-Key` | ❌ | 仅 `kb.audio` / `kb.vision` 媒体计费接口使用，网关不代理这两类 |
| C3 | 官网登录（`authProtocol: workspace`） | ❌ | 2.0 **客户端自身**的登录路径；网关账号池走账号密码通道，不受影响 |
| C4 | `/api/v1/version/check` | 📄 仅记录 | 新版检查接口，网关不需要主动检查版本 |
| C5 | `/desktop/models` 的 `reasoning_enabled` / `reasoning_catalog_version` | ✅ 兼容 | 现有解析器忽略未知顶层字段，不报错；模型级 `reasoning_efforts` 已解析 |
| C6 | 图像/视频/语音/athena 端点 | ❌ | 不在本网关能力范围 |
| C7 | 客户端剥离 `x-loomy-operation-key` 等 | 📄 已记录 | 写入 `PROTOCOL.md` §2.1 |

---

## D. 隐患层：审视中发现的问题

### D1. 已发现并修复

| # | 隐患 | 严重度 | 现象 | 修复 | 验证 |
|---|---|---|---|---|---|
| D1-1 | `x_loomy_*` / `loomy_version` 未列入 `restartKeys` | **中** | 面板改值后提示“已保存”，但上游客户端装配期已固定，实际不生效 | 加入 `restartKeys` | [测] `TestIdentityKeysRequireRestart` |
| D1-2 | 面板「Loomy 版本号」占位符仍为 `0.9.38`，无 `[重启]` 标记 | 低 | 误导操作者 | 改为 `2.0.0` + `[重启]` | 文档 diff |
| D1-3 | 模型能力说明写“实时查询上游 `/models`” | 低 | 与实现（优先新端点）不符 | 改为新端点描述 | 文档 diff |
| D1-4 | 「账号 AppID」为装配期字段但缺 `[重启]` 标记（既有问题） | 低 | 改后不生效且无提示 | 补标记 | 文档 diff |

### D2. 已确认无问题

| # | 检查项 | 结论 |
|---|---|---|
| D2-1 | 面板“空值不提交”策略 | 新字段不在前端白名单 `CFG_MAP`，不会因空值清空；默认值由后端 `Defaults()` 保证 |
| D2-2 | `account_appid` 是否被下游使用 | 已确认只传给 `account.NewClient`，属装配期字段，标记正确 |
| D2-3 | 身份头是否传输到非官方上游 | `Headers()` 只服务官方网关；客户端本身对非官方服务商剥离这些头 |
| D2-4 | 旧配置升级后行为 | 已有部署的 `config.json` 无新键 → `normalize` 补默认；旧版本号保留不报错 |
| D2-5 | 上游客户端是否运行期重建 | `main` 只装配一次；已通过重启项修复对齐 |

### D3. 需要你决策（不在本次擅自处理）

| # | 事项 | 现状（2026-12-16） | 建议 |
|---|---|---|---|
| D3-1 | 部署目录 `docker-compose.yml` 含**明文**面板密码与网关密钥，且未提交 | ✅ 已解决：密钥已抽到 `.env`（`.gitignore` 忽略），compose 只引用变量 | 已泄露的密钥仍建议轮换 |
| D3-2 | 生产 17890 仍跑 11-27 旧镜像 | ✅ 已解决：已重建上线（当前含 2.0 每日积分接入） | 无 |
| D3-3 | 分支是否合并回 `main` | ✅ 已解决：`feat/loomy-client-2.0` 已合并进 `main` | 无 |
| D3-4 | 账号池是否跟随 2.0 官网登录 | ⏳ 仍开放：目前走账号密码半官方通道 | 如平台收紧，需评估官网登录方案 |
| D3-5 | 2.0 每日积分接口接入 | ✅ 已解决（2026-12-16）：`Quota()` 改用 `points-summary` + 自动 `daily-check-in`，详见 `docs/PROTOCOL.md` §5.3 | 无 |

> 本清单是一次性迁移验收记录（代码基线 `372e760`），后续变更请看 git log 与 `PROTOCOL.md`。

---

## H. 2.0 每日积分接口（2026-12-16 补充）

| # | 项 | 状态 | 证据 |
|---|---|---|---|
| H1 | `GET {workspace_base}/api/workspace/auth/points-summary` 读 `daily/permanent/dailyCheckIn` | ✅ | `upstream.WorkspaceSummary`；`workspace_test.go` |
| H2 | `POST {workspace_base}/api/workspace/points/daily-check-in {businessDate}` 自动领取 | ✅ | `upstream.DailyCheckIn` / `ensureWorkspaceDaily`；`TestQuotaWorkspaceDailyOverridesLegacy` |
| H3 | `Quota.Daily` 以 2.0 为准（未领=0，不再按 0.9 的 5000 放流量） | ✅ | `TestQuotaWorkspaceUnclaimedDailyIsZero`；`TestDailyUsableTodayWorkspaceVerified` |
| H4 | 2.0 不可用优雅降级回 0.9 旧口径 | ✅ | `TestQuotaWorkspaceFailureFallsBackToLegacy` |
| H5 | `workspace_base` 可配（默认 `https://loomy.xunfei.cn`） | ✅ | `config.go` env `LOOMY_WORKSPACE_BASE` |
| H6 | 全池 247 号 `workspace_verified=true`、`perm_burned_today=0` | ✅ | 线上 `/panel/api/overview` |

---

## E. 交付物清单

| # | 项 | 状态 |
|---|---|---|
| E1 | 提交 `0f8cc72`：协议对齐、身份头、目录回退、测试、报告 | ✅ 已推送 |
| E2 | 提交 `372e760`：重启项修正、面板文案 | ✅ 已推送 |
| E3 | 远程分支 `feat/loomy-client-2.0` HEAD = `372e760` | ✅ 已核实（`git ls-remote`） |
| E4 | 文档：`CLIENT-2.0-MIGRATION.md`（逐字段）+ `PROTOCOL.md`（基准更新）+ 本清单 | ✅ |
| E5 | 测试：新增 `identity_test.go`×2、`TestSignerGolden2`、`TestModels*`、`TestHeadersIdentityCompat`、`TestIdentityKeysRequireRestart` | ✅ |
| E6 | 全量 `gofmt` / `go vet` / `go test ./...` 通过 | ✅ |
| E7 | 端到端：目录 + 对话 + 回退分支 + 头部对照 | ✅ |
| E8 | 临时容器 / 镜像 / 数据已清理，生产容器未受影响 | ✅ |

---

## G. 配置页优化（第二轮需求）

### G1. 配置项盘点：50 → 44 字段

| 字段 | 运行时消费 | 处置 |
|---|---|---|
| `identity_mode` | **0 处** | 下线（失效），从读取/保存链路剥离 |
| `sessions_from_client` | **0 处** | 下线（失效） |
| `log_client_info` | **0 处** | 下线（失效；来源记录始终开启） |
| `x_loomy_client` / `x_loomy_kernel` / `x_loomy_device_id` | 装配期 | **新增上表**（2.0 身份头） |

### G2. 版面重排

| 组 | 字段数 | 默认可见 |
|---|---|---|
| 服务与接入 | 5 | ✅ 首屏 |
| 账号池 | 9 | ✅ 首屏 |
| 稳定性与模型一致性 | 8 | ✅ 首屏 |
| 高级选项（上游与身份 / 签名 / 冷却 / 调度存储 / 日志） | 22 | ❌ 折叠 |

### G3. 验证

| 验证 | 结果 |
|---|---|
| 全量单测（含新加 3 个防漂移测试） | ✅ |
| 用线上真实 config.json 启动：失效键不报错、接口不下发 | ✅ |
| 回传旧键保存：文件里被清除，重启正常 | ✅ |
| 生产更新后：247 账号健康、`/desktop/models`、对话扣 1 分 | ✅ |

## F. 遗留观察（不影响交付）

- 本次探针消耗少量真实积分（对话约 7 次，每次 1 点）。
- `OPS`: 在 10.0.1.36 上 `git fetch origin` 因缺少 GitHub 密钥会失败；本次改用 GitHub 公开 API 与 `git ls-remote` 核实。
- 未覆盖能力如需迁移，建议单独立项（C1 / C3 风险最高）。