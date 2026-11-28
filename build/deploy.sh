#!/usr/bin/env bash
# AI 数字员工 (dsh) deploy script
# Usage:
#   控制面: ./build/deploy.sh [start|stop|restart|logs|status]
#   Runner:  ROLE=runner ./build/deploy.sh [start|stop|restart|logs|status]
#
# 环境变量:
#   ROLE          容器角色（control | runner，默认 control）
#   IMAGE         镜像（默认 dp-agt-dsh:0.1.0）
#   CONTAINER     容器名（默认按角色：dp-agt-dsh / dp-agt-dsh-runner）
#   HOST_PORT     对外端口（控制面默认 20003；runner 默认 21001）
#   DATA_DIR      控制面数据目录（runner 为宿主机 runner-home 挂载源）
#   NETWORK       docker 网络（默认 llm_net）
#   RUNNER_TOKEN  runner 认证 token（runner 角色必填）
#   RUNNER_MAX_CONCURRENT  单 runner 并发（默认 5）
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

ROLE="${ROLE:-control}"
IMAGE="${IMAGE:-dp-agt-dsh:0.1.0}"
if [ "$ROLE" = "runner" ]; then
  CONTAINER="${CONTAINER:-dp-agt-dsh-runner}"
  HOST_PORT="${HOST_PORT:-21001}"
else
  CONTAINER="${CONTAINER:-dp-agt-dsh}"
  HOST_PORT="${HOST_PORT:-20003}"
fi
DATA_DIR="${DATA_DIR:-$PROJECT_ROOT/data}"
NETWORK="${NETWORK:-llm_net}"

echo "=== ensure data dir exists ==="
mkdir -p "$DATA_DIR"
mkdir -p "$DATA_DIR/tasks" "$DATA_DIR/logs" "$DATA_DIR/dsh-home"
if [ "$ROLE" = "runner" ]; then
  # runner 会话历史持久化目录
  mkdir -p "$DATA_DIR/runner-home"
fi

echo "=== detect host uid/gid ==="
HOST_UID=$(id -u)
HOST_GID=$(id -g)

if [ "$ROLE" = "control" ]; then
  echo "=== check cfg.yml ==="
  if [ ! -f "$DATA_DIR/cfg.yml" ]; then
    echo "[deploy] cfg.yml 不存在，从模板复制..."
    if [ -f "$PROJECT_ROOT/data/cfg.yml.template" ]; then
      cp "$PROJECT_ROOT/data/cfg.yml.template" "$DATA_DIR/cfg.yml"
      echo "[deploy] 请编辑 $DATA_DIR/cfg.yml 后再启动"
    fi
  fi
  echo "[deploy] cfg.csv.template / mock.json 等种子资源在容器内 /app/assets，无需复制"
fi

echo "=== ensure network exists ==="
if ! docker network inspect "$NETWORK" >/dev/null 2>&1; then
  echo "[deploy] Creating network: $NETWORK"
  docker network create "$NETWORK"
fi

echo "=== detect local IP ==="
LOCAL_IP=$(ip -4 addr show scope global | grep -oP '(?<=inet\s)\d+(\.\d+){3}' | head -1)
if [ -z "$LOCAL_IP" ]; then
  LOCAL_IP=$(hostname -I 2>/dev/null | awk '{print $1}')
fi

case "${1:-start}" in
  start)
    echo "=== check image ==="
    if ! docker image inspect "$IMAGE" >/dev/null 2>&1; then
      echo "[deploy] Image not found: $IMAGE"
      echo "[deploy] Run: ./build/build.sh"
      exit 1
    fi

    echo "=== stop existing container ==="
    if docker container inspect "$CONTAINER" >/dev/null 2>&1; then
      docker stop "$CONTAINER" 2>/dev/null || true
      docker rm "$CONTAINER" 2>/dev/null || true
    fi

    echo "[deploy] Starting container: $CONTAINER (role=$ROLE)"
    if [ "$ROLE" = "runner" ]; then
      docker run -d \
        --name "$CONTAINER" \
        --user "$HOST_UID:$HOST_GID" \
        --network "$NETWORK" \
        -p "$HOST_PORT:$HOST_PORT" \
        -e RUNTIME_DIR=/app/runtime \
        -e RUNNER_PORT="$HOST_PORT" \
        -e RUNNER_MAX_CONCURRENT="${RUNNER_MAX_CONCURRENT:-5}" \
        -e RUNNER_TOKEN="${RUNNER_TOKEN:?runner 角色必须设置 RUNNER_TOKEN}" \
        -e RUNNER_USE_HTTPS="${RUNNER_USE_HTTPS:-1}" \
        -v "$DATA_DIR/runner-home:/app/runtime/dsh-home" \
        -v "$DATA_DIR/logs:/app/runtime/logs" \
        --restart unless-stopped \
        "$IMAGE" /app/runner
    else
      docker run -d \
        --name "$CONTAINER" \
        --user "$HOST_UID:$HOST_GID" \
        --network "$NETWORK" \
        -p "$HOST_PORT:20002" \
        -v "$DATA_DIR:/app/data" \
        -e RUNNER_TOKEN="${RUNNER_TOKEN:-}" \
        --restart unless-stopped \
        "$IMAGE"
    fi

    PROTO="https"
    echo ""
    echo "[deploy] 等待服务启动（最多 30 秒）..."
    echo ""
    if [ "$ROLE" = "runner" ]; then
      echo "  Runner 健康:  $PROTO://$LOCAL_IP:$HOST_PORT/health"
      echo "  Runner 状态:  $PROTO://$LOCAL_IP:$HOST_PORT/status"
    else
      echo "  管理后台:  $PROTO://$LOCAL_IP:$HOST_PORT"
      echo "  健康检查:  $PROTO://$LOCAL_IP:$HOST_PORT/health"
      echo "  业务接口:  POST $PROTO://$LOCAL_IP:$HOST_PORT/api/v1/<path>"
    fi
    echo ""

    STARTED=0
    for ((i = 0; i < 30; i++)); do
      if docker logs "$CONTAINER" 2>&1 | grep -qE 'listening|runner starting|runner_started'; then
        STARTED=1
        break
      fi
      sleep 1
    done

    if [ "$STARTED" -eq 1 ]; then
      echo "[deploy] ✓ 服务已启动（端口 $HOST_PORT），Ctrl+C 退出日志..."
    else
      echo "[deploy] ⚠ 30 秒内未检测到启动完成，继续等待..."
    fi
    echo ""
    docker logs -f --tail=0 "$CONTAINER"
    ;;

  stop)
    echo "[deploy] Stopping container: $CONTAINER"
    docker stop "$CONTAINER" || true
    docker rm "$CONTAINER" || true
    echo "[deploy] Stopped"
    ;;

  restart)
    "$0" stop
    "$0" start
    ;;

  logs)
    docker logs -f --tail=100 "$CONTAINER"
    ;;

  status)
    if docker container inspect "$CONTAINER" >/dev/null 2>&1; then
      echo "Container: $CONTAINER (role=$ROLE)"
      docker inspect "$CONTAINER" --format 'Status: {{.State.Status}} | Started: {{.State.StartedAt}}'
    else
      echo "Container not running"
    fi
    ;;

  *)
    echo "Usage: $0 [start|stop|restart|logs|status]"
    echo "  ROLE=runner $0 start   # 部署 runner"
    echo "  $0 start               # 部署控制面"
    exit 1
    ;;
esac
