#!/usr/bin/env bash
# AI 数字员工 (dsh) — 集群部署脚本（微服务模式，每服务一台机器）
#
# 用法:
#   ./build/deploy.sh up control              # 在本机启动控制面
#   ./build/deploy.sh up runner               # 在本机启动 runner
#   ./build/deploy.sh down control            # 停止控制面
#   ./build/deploy.sh down runner             # 停止 runner
#   ./build/deploy.sh restart [control|runner] # 重启
#   ./build/deploy.sh logs [control|runner]   # 查看日志
#   ./build/deploy.sh ps [control|runner]     # 查看容器状态
#   ./build/deploy.sh gen-token               # 生成 RUNNER_TOKEN 并写入 data/.runner-env
#
# 环境变量（均可被同名环境变量覆盖）:
#   IMAGE_TAG   镜像版本（默认 0.1.0，或 $VERSION）
#   HOST_PORT   控制面对外端口（默认 30001，与容器内一致）
#   RUNNER_PORT runner 监听端口（默认 31001）
#   RUNNER_MAX_CONCURRENT  单 runner 最大并发（默认 5）
#   RUNNER_CONTAINER_NAME  runner 容器名（默认取部署目录名）
#   LLM_NET_SUBNET         llm_net 网桥子网（可选，如 11.234.0.0/16）
#   LLM_NET_GATEWAY        llm_net 网桥网关（可选，配合 LLM_NET_SUBNET）
#
# 首次部署会自动创建 llm_net 网桥（bridge，默认由 Docker 分配网段）。control / runner /
# LLM 网关等挂在同一 llm_net 上后，控制面可用容器名（如 https://dp-agt-dsh-runner1:31001）
# 直接访问 runner，无需依赖宿主机 IP 与端口映射。
# 如需固定网段：./build/deploy.sh up control --subnet=11.234.0.0/16 --gateway=11.234.0.1
set -euo pipefail

# 定位项目根目录（本脚本位于 build/ 下）。用 BASH_SOURCE 而非 $0，
# 避免「用相对路径从项目外调用脚本」时 dirname 解析错位。
PROJ_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$PROJ_ROOT"

# 默认项目名取部署目录名，让 control / runner1 / runner2 各自独立，
# 避免都落到 compose 文件所在目录名（build/）导致互相覆盖、误判孤儿容器。
export COMPOSE_PROJECT_NAME="${COMPOSE_PROJECT_NAME:-$(basename "$PWD")}"

ENV_FILE="data/.runner-env"
IMAGE_NAME="${IMAGE_NAME:-dp-agt-dsh}"

# 自定义 llm_net 子网（可选）。
LLM_NET_SUBNET="${LLM_NET_SUBNET:-}"
LLM_NET_GATEWAY="${LLM_NET_GATEWAY:-}"

# 从命令行参数中抽取 --subnet / --gateway（可出现在任意位置），其余参数原样返回。
PARSED_ARGS=()
while [[ $# -gt 0 ]]; do
  case "$1" in
    --subnet=*)  LLM_NET_SUBNET="${1#*=}" ;;
    --gateway=*) LLM_NET_GATEWAY="${1#*=}" ;;
    --subnet)    LLM_NET_SUBNET="${2:-}"; shift ;;
    --gateway)   LLM_NET_GATEWAY="${2:-}"; shift ;;
    *)           PARSED_ARGS+=("$1") ;;
  esac
  shift
done
set -- "${PARSED_ARGS[@]}"

# ── 工具函数 ────────────────────────────────────────────────────
msg()  { printf '\n\033[1;32m[deploy]\033[0m %s\n' "$*"; }
warn() { printf '\n\033[1;33m[deploy]\033[0m %s\n' "$*"; }
die()  { printf '\n\033[1;31m[deploy]\033[0m %s\n' "$*" >&2; exit 1; }

# 统一 compose 入口：优先用 `docker compose`（v2 插件），无插件时回退独立 `docker-compose`。
docker_compose() {
  if docker compose version >/dev/null 2>&1; then
    docker compose "$@"
  elif command -v docker-compose >/dev/null 2>&1; then
    docker-compose "$@"
  else
    die "未找到 docker compose：既没有 \`docker compose\`（v2 插件），也没有 \`docker-compose\`（v1 独立命令）。"
  fi
}

# 版本号：$VERSION > $IMAGE_TAG > "0.1.0"（dsh 无 package.json，镜像版本由环境变量指定）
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
    die "RUNNER_TOKEN 未设置。请先执行 ./build/deploy.sh gen-token 生成，或手动 export RUNNER_TOKEN=xxx"
  fi
}

require_image() {
  local tag
  tag=$(pkg_version)
  if ! docker image inspect "$IMAGE_NAME:$tag" >/dev/null 2>&1; then
    die "镜像 $IMAGE_NAME:$tag 不存在。请执行 ./build/build.sh 构建镜像，或先 docker load 导入镜像。"
  fi
}

# control 依赖 data/cfg.yml（llm.base_url、runner.addresses 等），缺失则直接报错。
require_cfg() {
  [ -f "data/cfg.yml" ] || die "缺少 data/cfg.yml：control 启动必须依赖该文件（llm.base_url、runner.addresses 等）。请参照 data/cfg.yml.template 创建。"
}

resolve_compose() {
  local role="$1"
  case "$role" in
    control)  echo "build/compose.control.yml" ;;
    runner)   echo "build/compose.runner.yml" ;;
    *)        die "未知角色: '$role'。可选: control | runner" ;;
  esac
}

# 检测并自动创建 llm_net 网桥（两个 compose 都声明其为 external: true，
# 但 Docker 不会自动创建 external 网络，首次部署会直接报错）。
ensure_llm_net() {
  if ! command -v docker >/dev/null 2>&1; then
    die "未找到 docker 命令，无法管理 llm_net 网桥"
  fi

  if [[ -z "$LLM_NET_SUBNET" && -n "$LLM_NET_GATEWAY" ]]; then
    die "指定了 --gateway 但未指定 --subnet，请同时提供 --subnet=..."
  fi

  local create_args=(--driver bridge)
  if [[ -n "$LLM_NET_SUBNET" ]]; then
    create_args+=(--subnet="$LLM_NET_SUBNET")
    [[ -n "$LLM_NET_GATEWAY" ]] && create_args+=(--gateway="$LLM_NET_GATEWAY")
  fi

  if docker network inspect llm_net >/dev/null 2>&1; then
    if [[ -n "$LLM_NET_SUBNET" ]]; then
      local current_subnet
      current_subnet=$(docker network inspect llm_net --format '{{range .IPAM.Config}}{{.Subnet}}{{end}}' 2>/dev/null)
      if [ "$current_subnet" != "$LLM_NET_SUBNET" ]; then
        warn "检测到 llm_net 网桥 subnet 为 $current_subnet，需要重建为 $LLM_NET_SUBNET"
        warn "请先 down 所有 control/runner 容器，然后 docker network rm llm_net，再重新部署"
        return 1
      fi
    fi
    return 0
  fi

  if [[ -n "$LLM_NET_SUBNET" ]]; then
    msg "检测到 llm_net 网桥不存在，自动创建 (driver=bridge, subnet=$LLM_NET_SUBNET)"
  else
    msg "检测到 llm_net 网桥不存在，自动创建 (driver=bridge, 使用 Docker 默认网段)"
  fi
  docker network create "${create_args[@]}" llm_net
}

# 预创建 compose 里所有 bind mount 的源目录（owner 为当前用户）。
# 否则目录不存在时 Docker 会用 root 自动创建，容器内以 HOST_UID 运行时写不进去（EACCES）。
ensure_bind_dirs() {
  local compose_file="$1"

  docker_compose -f "$compose_file" config 2>/dev/null \
    | awk '/source:/{sub(/^[ \t]*source:[ \t]*/, ""); print}' \
    | while IFS= read -r src; do
        [ -z "$src" ] && continue
        case "$src" in
          "$PROJ_ROOT"/*)
            mkdir -p "$src"
            chown -R "${HOST_UID}:${HOST_GID}" "$src" 2>/dev/null || true
            ;;
          *) ;;  # 项目外路径：不预创建
        esac
      done
}

# 移除同名旧容器。control 使用固定 container_name（单点），旧容器来自另一 compose 项目
# 时 `up` 会因名字冲突失败；control 状态都在 data/ 卷，容器本身无状态，直接重建即可。
remove_stale_container() {
  local compose_file="$1"
  local role="$2"
  [ "$role" = "control" ] || return 0
  local cname
  cname=$(docker_compose -f "$compose_file" config 2>/dev/null | awk '/container_name:/{print $2; exit}')
  [ -z "$cname" ] && return 0
  if docker ps -aq -f "name=^/${cname}$" | grep -q .; then
    warn "检测到同名旧容器 $cname，先停止并移除（单点 control 直接重建）"
    docker rm -f "$cname" >/dev/null
  fi
}

# 增量发布目录检查：web/ 从宿主机挂载进容器，必须预先存在（git 仓库自带），缺失则报错。
require_overlay_dirs() {
  local compose_file="$1"

  local mounts
  mounts=$(docker_compose -f "$compose_file" config 2>/dev/null | awk '
    /source:/ { src=$0; sub(/^[ \t]*source:[ \t]*/, "", src) }
    /target:/ { tgt=$0; sub(/^[ \t]*target:[ \t]*/, "", tgt); if (src != "") { print src "\t" tgt; src="" } }
  ')

  local line src tgt missing=""
  while IFS=$'\t' read -r src tgt; do
    [[ -z "$src" || -z "$tgt" ]] && continue
    case "$tgt" in
      /app/web) ;;
      *) continue ;;
    esac
    [[ "$src" == "$PROJ_ROOT"/* ]] || continue

    if [[ ! -d "$src" ]] || [[ -z "$(ls -A "$src" 2>/dev/null)" ]]; then
      missing+="  - $src  (容器内 $tgt)"$'\n'
    else
      chown -R "${HOST_UID}:${HOST_GID}" "$src" 2>/dev/null || true
    fi
  done <<< "$mounts"

  if [[ -n "$missing" ]]; then
    die "增量发布目录缺失或为空，请先解压完整交付包后再部署：
$missing
  注：web/ 由 git 仓库自带或 delivery.sh 交付，故意不自动初始化以避免误用旧版本内容。"
  fi
}

# ── 子命令 ──────────────────────────────────────────────────────
cmd_gen_token() {
  if [ -f "$ENV_FILE" ] && grep -q '^RUNNER_TOKEN=' "$ENV_FILE" 2>/dev/null; then
    warn "$ENV_FILE 已存在 RUNNER_TOKEN，跳过生成"
    cat "$ENV_FILE"
    return 0
  fi
  local token
  token=$(openssl rand -hex 32 2>/dev/null || head -c32 /dev/urandom | od -An -tx1 | tr -d ' \n')
  mkdir -p data
  printf 'RUNNER_TOKEN=%s\n' "$token" > "$ENV_FILE"
  chmod 600 "$ENV_FILE"
  msg "已生成 RUNNER_TOKEN 并写入 $ENV_FILE（权限 600）"
  echo ""
  echo "  该文件会被 deploy.sh 自动加载。跨机器部署时，请把此 token 复制到"
  echo "  所有 runner 服务器上（data/.runner-env），确保控制面与所有 runner 一致。"
  echo ""
  cat "$ENV_FILE"
}

cmd_up() {
  local role="${1:-}"
  [ -z "$role" ] && die "用法: ./build/deploy.sh up <control|runner>"
  local compose_file
  compose_file=$(resolve_compose "$role")
  load_env
  require_token
  require_image
  [ "$role" = "control" ] && require_cfg

  export HOST_UID="${HOST_UID:-$(id -u)}"
  export HOST_GID="${HOST_GID:-$(id -g)}"
  # DSH 以 danger-full-access 运行，不禁止 root，但保留与 dp-agt 一致的回退逻辑，
  # 避免 root 部署时 data/ 属主为 root、容器内非 root 用户写不进去。
  if [ "$HOST_UID" = "0" ] || [ "$HOST_GID" = "0" ]; then
    warn "检测到以 root 部署，容器用户回退为 1000:1000（避免 bind mount 属主错乱）"
    HOST_UID=1000
    HOST_GID=1000
  fi
  export IMAGE_TAG="${IMAGE_TAG:-$(pkg_version)}"
  export HOST_PORT="${HOST_PORT:-30001}"
  export RUNNER_PORT="${RUNNER_PORT:-31001}"
  export RUNNER_MAX_CONCURRENT="${RUNNER_MAX_CONCURRENT:-5}"
  # runner 容器名默认取部署目录名（同机多 runner 时各自独立）。
  export RUNNER_CONTAINER_NAME="${RUNNER_CONTAINER_NAME:-$COMPOSE_PROJECT_NAME}"

  local host_ip
  host_ip=$(ip -4 addr show scope global | grep -oP '(?<=inet\s)\d+(\.\d+){3}' | head -1 2>/dev/null || hostname -I 2>/dev/null | awk '{print $1}' || echo "localhost")

  msg "启动 $role (镜像 $IMAGE_NAME:$IMAGE_TAG)"
  ensure_llm_net
  ensure_bind_dirs "$compose_file"
  require_overlay_dirs "$compose_file"
  remove_stale_container "$compose_file" "$role"
  docker_compose -f "$compose_file" up -d

  case "$role" in
    control)
      echo "  控制面:    https://$host_ip:${HOST_PORT}"
      echo "  健康检查:  https://$host_ip:${HOST_PORT}/health"
      echo ""
      echo "  ⚠ 自签证书，浏览器请点\"高级\"→\"继续访问\""
      echo ""
      echo "  ⚠ 同机部署时，请确认 data/cfg.yml 中 runner.addresses 用容器名（https://<容器名>:<RUNNER_PORT>）:"
      awk '/^runner:/,0' data/cfg.yml 2>/dev/null | grep -A10 'addresses:' || true
      ;;
    runner)
      echo "  runner 容器名: $RUNNER_CONTAINER_NAME"
      echo "  runner:     https://$host_ip:${RUNNER_PORT}"
      echo "  /status:    https://$host_ip:${RUNNER_PORT}/status"
      echo "  并发上限:   $RUNNER_MAX_CONCURRENT"
      echo ""
      echo "  ⚠ 同机部署时，控制面 data/cfg.yml 的 runner.addresses 请填: https://${RUNNER_CONTAINER_NAME}:${RUNNER_PORT}"
      ;;
  esac
}

cmd_down() {
  local role="${1:-}"
  [ -z "$role" ] && die "用法: ./build/deploy.sh down <control|runner>"
  local compose_file
  compose_file=$(resolve_compose "$role")
  load_env
  export IMAGE_TAG="${IMAGE_TAG:-$(pkg_version)}"
  export HOST_PORT="${HOST_PORT:-30001}"
  export RUNNER_PORT="${RUNNER_PORT:-31001}"

  msg "停止并移除 $role 容器"
  docker_compose -f "$compose_file" down
}

cmd_restart() {
  local role="${1:-}"
  [ -z "$role" ] && die "用法: ./build/deploy.sh restart <control|runner>"
  local compose_file
  compose_file=$(resolve_compose "$role")
  load_env
  export IMAGE_TAG="${IMAGE_TAG:-$(pkg_version)}"
  export HOST_PORT="${HOST_PORT:-30001}"
  export RUNNER_PORT="${RUNNER_PORT:-31001}"

  msg "重启 $role"
  docker_compose -f "$compose_file" restart
}

cmd_logs() {
  local role="${1:-}"
  [ -z "$role" ] && die "用法: ./build/deploy.sh logs <control|runner>"
  local compose_file
  compose_file=$(resolve_compose "$role")
  load_env
  docker_compose -f "$compose_file" logs -f --tail=100
}

cmd_ps() {
  local role="${1:-}"
  if [ -z "$role" ]; then
    local found=false
    for f in build/compose.control.yml build/compose.runner.yml; do
      if [ -f "$f" ]; then
        echo "=== $f ==="
        docker_compose -f "$f" ps 2>/dev/null || echo "  (未运行)"
        found=true
      fi
    done
    $found || echo "未找到 compose 文件"
  else
    local compose_file
    compose_file=$(resolve_compose "$role")
    docker_compose -f "$compose_file" ps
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
