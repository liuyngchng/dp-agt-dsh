#!/usr/bin/env bash
# AI 数字员工 (dsh) — host 网络模式部署脚本（控制面 / runner 直接监听宿主机端口）
#
# 与 build/deploy.sh（llm_net 网桥模式）的差异：
#   - 使用 --network host，容器与宿主机共享网络栈，端口无需 -p 映射；
#     容器内监听哪个端口，宿主机就直接监听哪个端口。
#   - 不创建、也不依赖 llm_net 网桥。
#   - 控制面通过宿主机 IP/主机名访问 runner（data/cfg.yml 的
#     runner.addresses 请填宿主机 IP，例如 https://192.168.1.11:31001）。
#
# 说明：
#   - host 模式仅在 Linux 上生效，Docker Desktop (Windows/macOS) 不支持。
#   - host 模式下 extra_hosts 遥测域名屏蔽不生效（容器复用宿主 /etc/hosts），
#     请保持 data/cfg.yml 中 llm.disable_nonessential_traffic: true。
#   - 端口：控制面端口由 data/cfg.yml 的 server.port 决定（默认 30001）；
#     runner 端口由环境变量 RUNNER_PORT 决定（默认 31001）。
#
# 用法:
#   ./build/deploy-host.sh up control              # 在本机启动控制面（host 网络）
#   ./build/deploy-host.sh up runner               # 在本机启动 runner（host 网络）
#   ./build/deploy-host.sh down control            # 停止控制面
#   ./build/deploy-host.sh down runner             # 停止 runner
#   ./build/deploy-host.sh restart [control|runner] # 重启
#   ./build/deploy-host.sh logs [control|runner]   # 查看日志
#   ./build/deploy-host.sh ps [control|runner]     # 查看容器状态
#   ./build/deploy-host.sh gen-token               # 生成 RUNNER_TOKEN（复用 deploy.sh）
#
# 环境变量（均可被同名环境变量覆盖）:
#   IMAGE_TAG   镜像版本（默认 0.1.0）
#   RUNNER_PORT runner 监听端口（默认 31001）
#   RUNNER_MAX_CONCURRENT  单 runner 最大并发（默认 5）
#   RUNNER_CONTAINER_NAME  runner 容器名（默认取部署目录名）
set -euo pipefail

# 定位项目根目录（本脚本位于 build/ 下）。用 BASH_SOURCE 而非 $0，
# 避免「用相对路径从项目外调用脚本」时 dirname 解析错位。
PROJ_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$PROJ_ROOT"

# 与 deploy.sh 一致：runner 容器名默认取部署目录名，让 control / runner1 / runner2 各自独立。
COMPOSE_PROJECT_NAME="${COMPOSE_PROJECT_NAME:-$(basename "$PWD")}"
IMAGE_NAME="${IMAGE_NAME:-dp-agt-dsh}"

ENV_FILE="data/.runner-env"

# ── 工具函数 ────────────────────────────────────────────────────
msg()  { printf '\n\033[1;32m[deploy-host]\033[0m %s\n' "$*"; }
warn() { printf '\n\033[1;33m[deploy-host]\033[0m %s\n' "$*"; }
die()  { printf '\n\033[1;31m[deploy-host]\033[0m %s\n' "$*" >&2; exit 1; }

pkg_version() {
  echo "${IMAGE_TAG:-${VERSION:-0.1.0}}"
}

load_env() {
  if [ -f "$ENV_FILE" ]; then
    # shellcheck disable=SC1090
    set -a; . "$ENV_FILE"; set +a
  fi
}

require_token() {
  if [ -z "${RUNNER_TOKEN:-}" ]; then
    die "RUNNER_TOKEN 未设置。请先执行 ./build/deploy-host.sh gen-token 生成，或手动 export RUNNER_TOKEN=xxx"
  fi
}

require_image() {
  local tag
  tag=$(pkg_version)
  if ! docker image inspect "$IMAGE_NAME:$tag" >/dev/null 2>&1; then
    die "镜像 $IMAGE_NAME:$tag 不存在。请执行 ./build/build.sh 构建镜像，或将镜像推送到本机 registry。"
  fi
}

# control 依赖 data/cfg.yml，缺失则报错。
require_cfg() {
  [ -f "data/cfg.yml" ] || die "缺少 data/cfg.yml：control 启动必须依赖该文件（llm.base_url、runner.addresses 等）。请参照 data/cfg.yml.template 创建。"
}

runner_container_name() {
  echo "${RUNNER_CONTAINER_NAME:-$COMPOSE_PROJECT_NAME}"
}

container_name_for() {
  local role="$1"
  case "$role" in
    control) echo "dp-agt-dsh-control" ;;
    runner)  runner_container_name ;;
    *)       die "未知角色: '$role'。可选: control | runner" ;;
  esac
}

# 控制面端口：从 data/cfg.yml 的 server.port 读取（默认 30001）。
control_port() {
  awk '/^server:/{in_server=1; next} /^[a-zA-Z_]+:/{in_server=0} in_server && $1=="port:"{print $2; exit}' \
    "$PROJ_ROOT/data/cfg.yml" 2>/dev/null || true
}

# 预创建 bind mount 源目录（owner 为 HOST_UID:HOST_GID）。
ensure_bind_dirs() {
  local role="$1"
  local dirs=("${PROJ_ROOT}/data")
  if [ "$role" = "runner" ]; then
    dirs=("${PROJ_ROOT}/data/logs" "${PROJ_ROOT}/data/runner-home" "${PROJ_ROOT}/data/memory")
  fi
  local d
  for d in "${dirs[@]}"; do
    mkdir -p "$d"
    chown -R "${HOST_UID}:${HOST_GID}" "$d" 2>/dev/null || true
  done
}

# 移除同名旧容器。control 使用固定 container_name（单点），直接重建；
# runner 有运行态，名字冲突应交由 docker run 报错，故仅处理 control。
remove_stale_container() {
  local role="$1"
  [ "$role" = "control" ] || return 0
  local cname
  cname=$(container_name_for "$role")
  if docker ps -aq -f "name=^/${cname}$" | grep -q .; then
    warn "检测到同名旧容器 $cname，先停止并移除（单点 control 直接重建）"
    docker rm -f "$cname" >/dev/null
  fi
}

# 增量发布目录检查：web/ 从宿主机挂载，必须预先存在（git 自带）。
require_overlay_dirs() {
  local role="$1"
  [ "$role" = "control" ] || return 0  # runner 不挂 web
  local src="${PROJ_ROOT}/web"
  if [[ ! -d "$src" ]] || [[ -z "$(ls -A "$src" 2>/dev/null)" ]]; then
    die "增量发布目录缺失或为空：$src（容器内 /app/web）
  注：web/ 由 git 仓库自带或 delivery.sh 交付，故意不自动初始化以避免误用旧版本内容。"
  fi
  chown -R "${HOST_UID}:${HOST_GID}" "$src" 2>/dev/null || true
}

# ── 子命令 ──────────────────────────────────────────────────────
cmd_gen_token() {
  exec "$PROJ_ROOT/build/deploy.sh" gen-token
}

common_env() {
  export HOST_UID="${HOST_UID:-$(id -u)}"
  export HOST_GID="${HOST_GID:-$(id -g)}"
  # 避免 root 部署时 bind mount 属主为 root、容器内非 root 用户写不进去。
  if [ "$HOST_UID" = "0" ] || [ "$HOST_GID" = "0" ]; then
    warn "检测到以 root 部署，容器用户回退为 1000:1000（避免 bind mount 属主错乱）"
    HOST_UID=1000
    HOST_GID=1000
  fi
  export IMAGE_TAG="${IMAGE_TAG:-$(pkg_version)}"
  export RUNNER_PORT="${RUNNER_PORT:-31001}"
  export RUNNER_MAX_CONCURRENT="${RUNNER_MAX_CONCURRENT:-5}"
}

# ── 遥测域名屏蔽（host 模式无法用 extra_hosts，需写宿主机 /etc/hosts） ──
BLOCK_BEGIN="# ==== dp-agt-dsh telemetry block BEGIN (do not edit) ===="
BLOCK_END="# ==== dp-agt-dsh telemetry block END ===="

TELEMETRY_HOSTS=(
  api.anthropic.com
  api-staging.anthropic.com
  anthropic.com
  claude.ai
  claude.com
  platform.claude.com
  api.datadoghq.com
  browser-intake-us5-datadoghq.com
  mcp.amplitude.com
  mcp.intercom.com
  mcp.sentry.dev
  telemetry.googleapis.com
)

ensure_telemetry_hosts() {
  [ -f /etc/hosts ] || { warn "/etc/hosts 不存在，跳过遥测域名屏蔽"; return 0; }

  if grep -qF "$BLOCK_BEGIN" /etc/hosts 2>/dev/null; then
    msg "宿主机 /etc/hosts 已存在遥测屏蔽块，跳过"
    return 0
  fi

  local tmpfile
  tmpfile="$(mktemp)"
  {
    echo "$BLOCK_BEGIN"
    for d in "${TELEMETRY_HOSTS[@]}"; do
      echo "127.0.0.1 $d"
      echo "::1       $d"
    done
    echo "$BLOCK_END"
  } > "$tmpfile"

  if [ "$(id -u)" -eq 0 ]; then
    msg "当前为 root 用户，直接写入宿主机 /etc/hosts（遥测域名屏蔽，共 ${#TELEMETRY_HOSTS[@]} 个域名）"
    local backup="/etc/hosts.bak.$(date +%Y%m%d%H%M%S)"
    cp -a /etc/hosts "$backup"
    cat "$tmpfile" >> /etc/hosts
  else
    warn "host 模式容器复用宿主机 /etc/hosts，--add-host/extra_hosts 不可用。"
    warn "为屏蔽遥测域名（与网桥模式一致），需向宿主机 /etc/hosts 写入 ${#TELEMETRY_HOSTS[@]} 个域名指向 127.0.0.1/::1。"
    if [ -t 0 ]; then
      read -r -p "  是否用 sudo 写入宿主机 /etc/hosts？[y/N]: " ANS
    else
      ANS="${ANS:-N}"
    fi
    case "${ANS:-}" in
      y|Y|yes|YES)
        sudo -v || { warn "sudo 验证失败，跳过 /etc/hosts 写入"; rm -f "$tmpfile"; return 0; }
        local backup="/etc/hosts.bak.$(date +%Y%m%d%H%M%S)"
        sudo cp -a /etc/hosts "$backup"
        sudo tee -a /etc/hosts < "$tmpfile" > /dev/null
        ;;
      *)
        warn "已跳过宿主机 /etc/hosts 写入（遥测域名屏蔽不生效，仅靠应用层开关 llm.disable_nonessential_traffic）"
        rm -f "$tmpfile"
        return 0
        ;;
    esac
  fi
  rm -f "$tmpfile"
  msg "已写入宿主机 /etc/hosts（备份: $backup）"
}

cmd_up() {
  local role="${1:-}"
  [ -z "$role" ] && die "用法: ./build/deploy-host.sh up <control|runner>"
  case "$role" in
    control|runner) ;;
    *) die "未知角色: '$role'。可选: control | runner" ;;
  esac
  load_env
  require_token
  require_image
  common_env

  ensure_bind_dirs "$role"
  ensure_telemetry_hosts
  require_overlay_dirs "$role"
  remove_stale_container "$role"

  local host_ip
  host_ip=$(ip -4 addr show scope global | grep -oP '(?<=inet\s)\d+(\.\d+){3}' | head -1 2>/dev/null || hostname -I 2>/dev/null | awk '{print $1}' || echo "localhost")

  msg "启动 $role (镜像 $IMAGE_NAME:$IMAGE_TAG, --network host)"

  if [ "$role" = "control" ]; then
    [ ! -f data/cfg.yml ] && require_cfg
    docker run -dit \
      --name "dp-agt-dsh-control" \
      --network host \
      --user "${HOST_UID}:${HOST_GID}" \
      --restart unless-stopped \
      -e DATA_DIR=/app/data \
      -e RUNNER_TOKEN="${RUNNER_TOKEN}" \
      -v "${PROJ_ROOT}/data:/app/data" \
      -v "${PROJ_ROOT}/web:/app/web" \
      "$IMAGE_NAME:${IMAGE_TAG}" \
      /app/dp-agt-dsh

    local cport
    cport="$(control_port)"
    cport="${cport:-30001}"
    echo "  控制面:    https://$host_ip:${cport}"
    echo "  健康检查:  https://$host_ip:${cport}/health"
    echo ""
    echo "  ⚠ 自签证书，浏览器请点\"高级\"→\"继续访问\""
    echo ""
    echo "  ⚠ host 模式下 runner.addresses 请填宿主机 IP（https://<runner宿主机IP>:<RUNNER_PORT>），"
    echo "    不要填容器名。"
    awk '/^runner:/,0' data/cfg.yml 2>/dev/null | grep -A10 'addresses:' || true
  else
    local rname
    rname=$(runner_container_name)
    docker run -dit \
      --name "$rname" \
      --network host \
      --user "${HOST_UID}:${HOST_GID}" \
      --restart unless-stopped \
      -e RUNTIME_DIR=/app/runtime \
      -e RUNNER_PORT="${RUNNER_PORT}" \
      -e RUNNER_MAX_CONCURRENT="${RUNNER_MAX_CONCURRENT}" \
      -e RUNNER_TOKEN="${RUNNER_TOKEN}" \
      -e RUNNER_USE_HTTPS="${RUNNER_USE_HTTPS:-1}" \
      -e MEMORY_DIR=/app/data/memory \
      -v "${PROJ_ROOT}/data/logs:/app/runtime/logs" \
      -v "${PROJ_ROOT}/data/runner-home:/app/runtime/dsh-home" \
      -v "${PROJ_ROOT}/data/memory:/app/data/memory" \
      "$IMAGE_NAME:${IMAGE_TAG}" \
      /app/runner

    local proto="https"
    [ "${RUNNER_USE_HTTPS:-1}" = "0" ] && proto="http"
    echo "  runner 容器名: $rname"
    echo "  runner:     $proto://$host_ip:${RUNNER_PORT}"
    echo "  /status:    $proto://$host_ip:${RUNNER_PORT}/status"
    echo "  并发上限:   $RUNNER_MAX_CONCURRENT"
    echo ""
    echo "  ⚠ host 模式下控制面 data/cfg.yml 的 runner.addresses 请填: $proto://$host_ip:${RUNNER_PORT}"
  fi
}

cmd_down() {
  local role="${1:-}"
  [ -z "$role" ] && die "用法: ./build/deploy-host.sh down <control|runner>"
  common_env
  local cname
  cname=$(container_name_for "$role")
  msg "停止并移除 $role 容器 ($cname)"
  docker stop "$cname" 2>/dev/null || true
  docker rm -f "$cname" 2>/dev/null || true
}

cmd_restart() {
  local role="${1:-}"
  [ -z "$role" ] && die "用法: ./build/deploy-host.sh restart <control|runner>"
  common_env
  local cname
  cname=$(container_name_for "$role")
  msg "重启 $role ($cname)"
  docker restart "$cname"
}

cmd_logs() {
  local role="${1:-}"
  [ -z "$role" ] && die "用法: ./build/deploy-host.sh logs <control|runner>"
  common_env
  local cname
  cname=$(container_name_for "$role")
  docker logs -f --tail=100 "$cname"
}

cmd_ps() {
  local role="${1:-}"
  if [ -z "$role" ]; then
    for r in control runner; do
      local cname
      cname=$(container_name_for "$r")
      echo "=== $r ($cname) ==="
      docker ps -a --filter "name=^/${cname}$" --format 'table {{.Names}}\t{{.Image}}\t{{.Status}}\t{{.Ports}}' 2>/dev/null \
        || echo "  (未运行)"
    done
  else
    local cname
    cname=$(container_name_for "$role")
    docker ps -a --filter "name=^/${cname}$" --format 'table {{.Names}}\t{{.Image}}\t{{.Status}}\t{{.Ports}}'
  fi
}

# ── 入口 ────────────────────────────────────────────────────────
cmd="${1:-}"
shift || true
case "$cmd" in
  up)        cmd_up "$@" ;;
  down)      cmd_down "$@" ;;
  restart)   cmd_restart "$@" ;;
  logs)      cmd_logs "$@" ;;
  ps|status) cmd_ps "$@" ;;
  gen-token) cmd_gen_token ;;
  -h|--help|help)
    awk 'NR==1{next} /^set -euo pipefail/{exit} {sub(/^# ?/, ""); print}' "$0"
    ;;
  *)
    echo "用法: $0 [up|down|restart|logs|ps] <control|runner>" >&2
    echo "      $0 gen-token" >&2
    exit 1
    ;;
esac
