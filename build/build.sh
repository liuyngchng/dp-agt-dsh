#!/usr/bin/env bash
# AI 数字员工 (dsh) Docker 镜像构建脚本
# 用法: ./build/build.sh [version] [proxy...]
#   代理参数（可选，仅构建时使用，不写入镜像）:
#     http_proxy=<url>  https_proxy=<url>  no_proxy=<url>
set -euo pipefail

BUILD_START=$(date +%s)

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
IMAGE_NAME="${IMAGE_NAME:-dp-agt-dsh}"

usage() {
  cat <<'EOF'
用法: ./build/build.sh [version] [proxy...]

参数说明:
  version                 镜像版本号（位置参数）
  -h | --help             显示本帮助并退出

代理参数（可选，不带 = 时继承环境变量，仅构建时使用，不写入镜像）:
  http_proxy=<url>        设置 HTTP 代理
  https_proxy=<url>       设置 HTTPS 代理
  no_proxy=<url>          设置不走代理的地址列表

示例:
  ./build/build.sh 0.1.0 http_proxy=http://127.0.0.1:7890
  VERSION=0.1.0 ./build/build.sh
EOF
}

# ── 参数解析 ──
TAG_VERSION=""
HTTP_PROXY_VAL=""
HTTPS_PROXY_VAL=""
NO_PROXY_VAL=""

for arg in "$@"; do
  case "$arg" in
    http_proxy=*|HTTP_PROXY=*)   HTTP_PROXY_VAL="${arg#*=}" ;;
    https_proxy=*|HTTPS_PROXY=*) HTTPS_PROXY_VAL="${arg#*=}" ;;
    no_proxy=*|NO_PROXY=*)       NO_PROXY_VAL="${arg#*=}" ;;
    -h|--help|help)              usage; exit 0 ;;
    -*)                          echo "WARNING: 未知参数 '$arg'，已忽略（用 -h 查看用法）" ;;
    *)                           TAG_VERSION="$arg" ;;
  esac
done

# 版本号：$VERSION env > 位置参数 > "0.1.0"
TAG_VERSION="${TAG_VERSION:-${VERSION:-0.1.0}}"

# 不带 = 时继承环境变量
HTTP_PROXY_VAL="${HTTP_PROXY_VAL:-${HTTP_PROXY:-${http_proxy:-}}}"
HTTPS_PROXY_VAL="${HTTPS_PROXY_VAL:-${HTTPS_PROXY:-${https_proxy:-}}}"
NO_PROXY_VAL="${NO_PROXY_VAL:-${NO_PROXY:-${no_proxy:-}}}"

# 自动补全 scheme（裸 IP:端口 → http://IP:端口）
add_scheme() {
  local v="$1"
  [[ -z "$v" || "$v" == *"://"* ]] && { printf '%s' "$v"; return; }
  printf 'http://%s' "$v"
}
HTTP_PROXY_VAL="$(add_scheme "$HTTP_PROXY_VAL")"
HTTPS_PROXY_VAL="$(add_scheme "$HTTPS_PROXY_VAL")"

FULL_TAG="${IMAGE_NAME}:${TAG_VERSION}"

echo "============================================"
echo " Building ${FULL_TAG}"
echo "============================================"
if [[ -n "$HTTP_PROXY_VAL" || -n "$HTTPS_PROXY_VAL" ]]; then
  echo " 代理 (仅构建时): http=$HTTP_PROXY_VAL https=$HTTPS_PROXY_VAL no_proxy=$NO_PROXY_VAL"
fi
echo ""

# ── 前置检查：dsh 运行时二进制是否已就位 ──
# 缺失时自动触发 fetch-dsh-runtime.sh（幂等：已存在则直接跳过，联网拉取时复用 pip 缓存）。
DSH_BIN="$PROJECT_ROOT/bin/deepseek-harness-sdk-runtime-linux-x64"
DSH_RG="$PROJECT_ROOT/bin/deepseek-harness-sdk-runtime-linux-x64-rg"
DSH_SIDE_DIR="$PROJECT_ROOT/bin/linux-x64"
if [[ ! -x "$DSH_BIN" || ! -x "$DSH_RG" || ! -d "$DSH_SIDE_DIR" ]]; then
  echo "dsh 运行时二进制缺失，自动拉取: ./build/fetch-dsh-runtime.sh"
  "$SCRIPT_DIR/fetch-dsh-runtime.sh"
fi
# fetch 脚本可能因网络等原因失败，这里再做一次最终校验，失败则明确退出。
if [[ ! -x "$DSH_BIN" || ! -x "$DSH_RG" || ! -d "$DSH_SIDE_DIR" ]]; then
  echo "ERROR: dsh 运行时二进制仍缺失（fetch-dsh-runtime.sh 未成功）"
  echo "       请检查网络后手动执行: ./build/fetch-dsh-runtime.sh"
  echo "       或手动放置二进制到 bin/ 目录"
  exit 1
fi
echo "  dsh 运行时已就位: $(du -h "$DSH_BIN" | cut -f1)"
echo ""

# ---- 清理根目录历史导出产物（docker build 前，避免大 tar 进入 build context） ----
echo "[prebuild] 清理根目录历史导出产物 (*.tar / *.tar.gz)"
find "$PROJECT_ROOT" -maxdepth 1 -type f \
  \( -name '*.tar' -o -name '*.tar.gz' \) \
  -delete -print || true
echo ""

# ---- 预创建运行时目录（build 阶段，避免部署到服务器时踩权限坑） ----
# 控制面 / runner 的 bind mount 源目录（data/{logs,memory}）若不存在，
# docker-compose / docker run 会用 root 自动创建，容器内以 HOST_UID（非 root）运行
# 时写入报 EACCES。这里统一 mkdir，让目录在打包/克隆阶段就存在。
echo "[prebuild] 确保运行时目录存在 (data/{logs,memory})"
mkdir -p "$PROJECT_ROOT/data/logs" "$PROJECT_ROOT/data/memory"
echo ""

# ---- mock 数据兜底（不阻断构建） ----
# mock.json 会被打进镜像（Dockerfile 第2类静态资源），但它在 .gitignore 中，
# 新 clone / 干净环境可能缺失，直接 COPY 会构建失败。这里缺失时生成脱敏占位。
if [ ! -f "$PROJECT_ROOT/data/mock.json" ]; then
  printf '\033[1;33m[prebuild] WARNING:\033[0m data/mock.json 不存在，已生成脱敏占位（模拟接口返回空数据）\n'
  printf '{"code":0,"data":[]}\n' > "$PROJECT_ROOT/data/mock.json"
fi
echo ""

# ---- Docker build args ----
DOCKER_BUILD_ARGS=()
if [[ -n "$HTTP_PROXY_VAL" || -n "$HTTPS_PROXY_VAL" ]]; then
  DOCKER_BUILD_ARGS=(
    --build-arg "HTTP_PROXY=$HTTP_PROXY_VAL"
    --build-arg "HTTPS_PROXY=$HTTPS_PROXY_VAL"
    --build-arg "NO_PROXY=$NO_PROXY_VAL"
  )
fi

# ---- 检查本地基础镜像 ----
if ! docker image inspect ubuntu:24.04 >/dev/null 2>&1; then
  echo "ERROR: 本地缺少 ubuntu:24.04 基础镜像"
  echo "       请先: docker pull ubuntu:24.04"
  exit 1
fi

# ---- prepare deploy/（项目根目录，Docker build context）----
rm -rf "$PROJECT_ROOT/deploy"
mkdir -p "$PROJECT_ROOT/deploy/certs"

# ---- HTTPS certs ----
# 服务强制 HTTPS，证书必须存在；缺少 openssl 时直接报错退出。
# 自签名证书生成一次后复用，与 dp-agt build.sh 参数一致。
CERTS_DIR="$PROJECT_ROOT/deploy/certs"
CERT_FILE="$CERTS_DIR/cert.pem"
KEY_FILE="$CERTS_DIR/key.pem"

if [[ ! -f "$CERT_FILE" || ! -f "$KEY_FILE" ]]; then
  if ! command -v openssl &>/dev/null; then
    echo "[build] ERROR: 未找到 openssl，无法生成 HTTPS 证书（服务强制 HTTPS）" >&2
    exit 1
  fi
  echo "[build] 生成自签名 HTTPS 证书 (RSA-2048, 10年)"
  openssl req -x509 -newkey rsa:2048 -sha256 -days 3650 -nodes \
    -keyout "$KEY_FILE" \
    -out "$CERT_FILE" \
    -subj "/C=CN/O=AI数字员工/CN=localhost" \
    -addext "subjectAltName=DNS:localhost,IP:127.0.0.1" 2>/dev/null
fi
echo "[build] HTTPS 证书已就绪: $CERTS_DIR"

echo "=== Docker buildx build ==="
docker buildx build \
    "${DOCKER_BUILD_ARGS[@]+"${DOCKER_BUILD_ARGS[@]}"}" \
    --platform linux/amd64 \
    -t "${FULL_TAG}" \
    -f "$SCRIPT_DIR/Dockerfile" \
    --load \
    "$PROJECT_ROOT"

# 清理 dangling 镜像 + buildx cache
echo ""
echo "=== 清理 dangling 镜像 ==="
docker image prune -f --filter "dangling=true" || true
docker builder prune -f --max-storage 2GB || true

BUILD_ELAPSED=$(( $(date +%s) - BUILD_START ))
echo "============================================"
echo " Build complete: ${FULL_TAG}"
printf " 总耗时: %dm %ds\n" $(( BUILD_ELAPSED / 60 )) $(( BUILD_ELAPSED % 60 ))
echo "============================================"
echo ""
echo "跨机器集群部署:"
echo ""
echo "  1. 生成 token:       ./build/deploy.sh gen-token"
echo "  2. 控制面服务器:      ./build/deploy.sh up control"
echo "  3. 每台 runner 服务器: ./build/deploy.sh up runner"
echo ""
echo "  多台服务器各跑一个 runner 时，都用默认端口 31001 即可；"
echo "  同一台机器上跑多个 runner 才需要区分端口，例如:"
echo "    RUNNER_PORT=31001 ./build/deploy.sh up runner   # 第一个"
echo "    RUNNER_PORT=31002 ./build/deploy.sh up runner   # 第二个"
echo ""
echo "  详细说明见 ./build/deploy.sh --help  或  README.md"
echo ""
echo "  交付（导出镜像 + 部署包）: ./build/delivery.sh ${TAG_VERSION}"
echo ""
