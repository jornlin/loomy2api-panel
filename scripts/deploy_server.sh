#!/usr/bin/env bash
# 一键把当前 main 部署到服务端并验证（服务端经 ssh 别名访问，默认 wb）。
#
# 用法：
#   scripts/deploy_server.sh              # 本地测试 → 确认已推送 → 服务端拉取重建 → 健康检查
#   scripts/deploy_server.sh --push       # 若本地领先 origin/main，先 git push 再部署
#   scripts/deploy_server.sh --no-test    # 跳过本地 go test
#   scripts/deploy_server.sh --no-build   # 服务端只拉代码，不重建镜像/重启容器
#   scripts/deploy_server.sh --dry-run    # 只打印步骤，不改任何东西
#   scripts/deploy_server.sh --help
#
# 环境变量（默认值对应 10.0.1.36 的 Mac mini + OrbStack 部署）：
#   LOOMY_DEPLOY_HOST   ssh 别名（默认 wb；需在 ~/.ssh/config 里配好 Host wb）
#   LOOMY_DEPLOY_DIR    服务端仓库目录（默认 ~/apps/loomy2api-panel）
#   LOOMY_CONTAINER     容器名（默认 loomy2api-panel）
#   LOOMY_HEALTH_WAIT   等容器 healthy 的最长秒数（默认 120）
#
# 部署链路（服务端不能 push GitHub，只能 pull）：
#   1. 本地提交并 push 到 origin/main（本脚本 --push 可代劳）
#   2. ssh 到服务端：先 stash 掉服务端未提交的本地改动（只在服务端改过的文件），
#      git pull --ff-only，再 stash pop 恢复
#   3. export PATH=$HOME/.orbstack/bin:$PATH（服务端 docker 在 OrbStack 里，
#      非登录 shell 不加 PATH 会 docker: command not found）
#   4. docker compose up -d --build（自动套用 docker-compose.override.yml 的 Dockerfile.local）
#   5. 等容器 healthy + curl 127.0.0.1:17890/healthz = 200
set -euo pipefail

HOST="${LOOMY_DEPLOY_HOST:-wb}"
CONTAINER="${LOOMY_CONTAINER:-loomy2api-panel}"
HEALTH_WAIT="${LOOMY_HEALTH_WAIT:-120}"
PUSH=0
TEST=1
BUILD=1
DRY_RUN=0

usage() { sed -n '2,22p' "$0" | sed 's/^# \{0,1\}//'; }

for arg in "$@"; do
  case "$arg" in
    --push) PUSH=1 ;;
    --no-test) TEST=0 ;;
    --no-build) BUILD=0 ;;
    --dry-run) DRY_RUN=1 ;;
    -h|--help) usage; exit 0 ;;
    *) echo "未知参数：$arg（--help 看用法）" >&2; exit 2 ;;
  esac
done

say()  { printf '\033[36m==>\033[0m %s\n' "$*"; }
warn() { printf '\033[33m[warn]\033[0m %s\n' "$*"; }
die()  { printf '\033[31m[error]\033[0m %s\n' "$*" >&2; exit 1; }
run()  { if [ "$DRY_RUN" = 1 ]; then printf '[dry-run] %s\n' "$*"; else "$@"; fi; }

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

# ── 1. 本地检查 ────────────────────────────────────────────────────────────
say "本地仓库：$ROOT"
if [ "$DRY_RUN" = 0 ]; then
  [ -z "$(git status --porcelain)" ] || die "工作区有未提交改动，先提交再部署"
fi
branch="$(git rev-parse --abbrev-ref HEAD)"
[ "$branch" = "main" ] || warn "当前分支是 $branch（不是 main）"

if [ "$TEST" = 1 ]; then
  say "跑本地测试 go test ./..."
  run go test ./...
fi

# 本机可能连不上 github（git fetch 会卡到超时）：给 fetch 加 20s 上限，失败就跳过比对。
# macOS 没有 timeout(1)，用 perl alarm 兜底。
if command -v timeout >/dev/null 2>&1; then
  timeout 20 git fetch -q origin main 2>/dev/null || true
else
  ( perl -e 'alarm 20; exec @ARGV' git fetch -q origin main ) 2>/dev/null || true
fi
local_head="$(git rev-parse HEAD)"
remote_head="$(git rev-parse origin/main 2>/dev/null || echo '')"
if [ "$local_head" != "$remote_head" ]; then
  if [ "$PUSH" = 1 ]; then
    say "本地领先 origin/main，先 git push origin main"
    run git push origin main
  elif [ "$DRY_RUN" = 1 ]; then
    warn "本地 HEAD 与 origin/main 不一致（dry-run 继续）"
  else
    die "本地 HEAD($(git rev-parse --short HEAD)) 与 origin/main($(git rev-parse --short "${remote_head:-HEAD}" 2>/dev/null || echo '?')) 不一致；先 push，或加 --push"
  fi
fi
say "本地 HEAD：$(git log --oneline -1)"

# ── 2. ssh 连通性 ──────────────────────────────────────────────────────────
say "检查 ssh $HOST 连通性"
run ssh -o BatchMode=yes -o ConnectTimeout=5 "$HOST" true || die "ssh $HOST 连不上（检查 ~/.ssh/config 的 Host $HOST）"

# ── 3. 服务端：stash → pull → pop → 构建 → 健康检查 ─────────────────────────
say "服务端拉取并部署（$HOST）"
# 注意：ssh 会把参数用空格拼成一条命令交给远端 shell，空参数会被吃掉——
# 所以空目录用 "-" 占位，参数值不要带空格。
ssh "$HOST" bash -s -- "${LOOMY_DEPLOY_DIR:--}" "$CONTAINER" "$BUILD" "$HEALTH_WAIT" "$DRY_RUN" <<'REMOTE'
set -euo pipefail
DIR="$1"
[ "$DIR" = "-" ] && DIR="$HOME/apps/loomy2api-panel"
CONTAINER="$2"
BUILD="$3"
HEALTH_WAIT="$4"
DRY_RUN="$5"

say()  { printf '\033[36m==>\033[0m %s\n' "$*"; }
warn() { printf '\033[33m[warn]\033[0m %s\n' "$*"; }
die()  { printf '\033[31m[error]\033[0m %s\n' "$*" >&2; exit 1; }
run()  { if [ "$DRY_RUN" = 1 ]; then printf '[dry-run] %s\n' "$*"; else "$@"; fi; }

cd "$DIR" || die "服务端仓库目录不存在：$DIR"
say "服务端仓库：$DIR（当前 $(git log --oneline -1)）"

# 服务端常有未提交的本地改动（例如 claim-state），pull 前先 stash，pull 后恢复。
STASHED=0
STASH_MSG="deploy-autostash-$(date +%Y%m%d-%H%M%S)"
if [ -n "$(git status --porcelain)" ]; then
  warn "服务端有未提交的本地改动，先 stash（$STASH_MSG）"
  git status --short | sed 's/^/    /'
  run git stash push -u -m "$STASH_MSG"
  STASHED=1
fi

say "git pull --ff-only"
run git pull --ff-only

if [ "$STASHED" = 1 ]; then
  say "恢复服务端本地改动（git stash pop）"
  if ! run git stash pop; then
    die "stash pop 有冲突：服务端改动仍保存在 stash（git stash list 查看），请手工合并后再重建"
  fi
fi
say "服务端 HEAD：$(git log --oneline -1)"

if [ "$BUILD" = 0 ]; then
  say "--no-build：跳过重建"
  exit 0
fi

# OrbStack 的 docker 在 $HOME/.orbstack/bin，非登录 shell 必须显式加 PATH。
export PATH="$HOME/.orbstack/bin:$PATH"
command -v docker >/dev/null 2>&1 || die "服务端找不到 docker（$HOME/.orbstack/bin 不存在？）"

say "docker compose up -d --build"
run docker compose up -d --build

say "等待容器 healthy（最长 ${HEALTH_WAIT}s）"
deadline=$(( $(date +%s) + HEALTH_WAIT ))
status=""
while [ "$(date +%s)" -lt "$deadline" ]; do
  status="$(docker inspect -f '{{.State.Health.Status}}' "$CONTAINER" 2>/dev/null || echo missing)"
  [ "$status" = "healthy" ] && break
  sleep 1
done
[ "$status" = "healthy" ] || die "容器未在 ${HEALTH_WAIT}s 内 healthy（当前：$status）"

code="$(curl -s -m 5 -o /dev/null -w '%{http_code}' http://127.0.0.1:17890/healthz || true)"
[ "$code" = "200" ] || die "健康检查失败：/healthz 返回 $code"
say "服务端就绪：容器 $status，/healthz 200"
REMOTE
