#!/usr/bin/env bash
# AI 数字员工 (dsh) — 交付脚本：打包部署文件，可选导出 Docker 镜像
#
# 用法:
#   ./build/delivery.sh                     # 默认：仅打包部署文件（脚本+配置+web）
#   ./build/delivery.sh image [version]     # 同时导出 Docker 镜像 + 部署文件
#
# 前置条件：
#   image 模式需已执行 ./build/build.sh 构建出对应版本的镜像；
#   默认模式只需本地有 web/（前端页面，bind mount 增量发布用）。
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
IMAGE_NAME="${IMAGE_NAME:-dp-agt-dsh}"

# ── Usage ────────────────────────────────────────────────────────
usage() {
  cat <<'EOF'
用法: ./build/delivery.sh [image] [version]

模式:
  (默认)  仅打包部署文件（deploy.sh + compose + 配置模板 + web），不导出镜像。
           日常改动发布用这个：解压覆盖服务器上的脚本、配置与 web/，
           随后重启容器即可（web 改动刷新即生效）。
  image   完整交付：docker save 导出镜像 + 打包部署文件。首次部署或
           升级系统依赖/运行时二进制时才需要。

参数:
  version  镜像版本号（位置参数）；默认模式下仅用于命名产物包

示例:
  ./build/delivery.sh                # 默认：仅打包部署文件，版本 0.1.0
  ./build/delivery.sh 0.1.0          # 默认：显式版本
  ./build/delivery.sh image          # 导出镜像 + 部署文件
  ./build/delivery.sh image 0.1.0    # 导出镜像 + 部署文件，指定版本
EOF
}

# ── 参数解析 ────────────────────────────────────────────────────
EXPORT_IMAGE=false
TAG_VERSION=""
for arg in "$@"; do
  case "$arg" in
    image)        EXPORT_IMAGE=true ;;
    -h|--help|help) usage; exit 0 ;;
    -*)
      echo "ERROR: 未知参数 '$arg'（用 -h 查看用法）" >&2
      exit 1
      ;;
    *)
      if ! [[ "$arg" =~ ^v?[0-9]+(\.[0-9]+){1,2}(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$ ]]; then
        echo "ERROR: 无法识别的参数 '$arg'。位置参数仅接受版本号（如 0.1.0），或使用 image 导出镜像。" >&2
        exit 1
      fi
      TAG_VERSION="$arg"
      ;;
  esac
done

# Resolve version: $VERSION env > positional arg > "0.1.0"
TAG_VERSION="${TAG_VERSION:-${VERSION:-0.1.0}}"

FULL_TAG="${IMAGE_NAME}:${TAG_VERSION}"

EXPORT_TS="$(date +%Y%m%d%H%M%S)"
TAR_OUT_DIR="$PROJECT_ROOT"

# 部署包：控制面需 cfg.yml.template 初始化 cfg.yml；web/ 一并打包（bind mount 增量发布）。
BUILD_DEPLOY_BASENAME="${IMAGE_NAME}-deploy-config.${TAG_VERSION}"
BUILD_DEPLOY_FILE="$TAR_OUT_DIR/${BUILD_DEPLOY_BASENAME}.${EXPORT_TS}.tar.gz"

build_deploy_config_pkg() {
  echo ""
  echo "=== 打包部署文件 ==="
  echo "[build-pkg] 清理历史部署包 (${IMAGE_NAME}-deploy-config.*.tar.gz)"
  find "$TAR_OUT_DIR" -maxdepth 1 -type f -name "${IMAGE_NAME}-deploy-config.*.tar.gz" -delete -print || true

  echo "[build-pkg] tar -czf -> ${BUILD_DEPLOY_FILE}"
  tar -czf "$BUILD_DEPLOY_FILE" \
    -C "$PROJECT_ROOT" \
    build/deploy.sh \
    build/deploy-host.sh \
    build/compose.control.yml \
    build/compose.runner.yml \
    build/fetch-dsh-runtime.sh \
    build/README.md \
    build/DEPLOY.md \
    data/cfg.yml.template \
    data/cfg.csv.template \
    web
  ls -lh "$BUILD_DEPLOY_FILE"
}

# ────────────────────────────────────────────────────────────────
# 导出镜像（仅 image 模式）
# ────────────────────────────────────────────────────────────────
TAR_GZ_FILE=""
if [ "$EXPORT_IMAGE" = true ]; then
  if ! docker image inspect "$FULL_TAG" >/dev/null 2>&1; then
    echo "ERROR: 镜像 $FULL_TAG 不存在，请先执行 ./build/build.sh $TAG_VERSION" >&2
    exit 1
  fi

  TAR_BASENAME="${IMAGE_NAME}.${TAG_VERSION}"
  TAR_FILE="$TAR_OUT_DIR/${TAR_BASENAME}.${EXPORT_TS}.tar"
  TAR_GZ_FILE="${TAR_FILE}.gz"

  echo ""
  echo "=== 导出 Docker 镜像 ==="
  echo "[export] 清理历史 docker image 导出文件 (${IMAGE_NAME}.${TAG_VERSION}.*.tar / .tar.gz)"
  find "$TAR_OUT_DIR" -maxdepth 1 -type f \
    \( -name "${IMAGE_NAME}.${TAG_VERSION}.*.tar.gz" -o -name "${IMAGE_NAME}.${TAG_VERSION}.*.tar" \) \
    -delete -print || true

  echo "[export] docker save ${FULL_TAG} -> ${TAR_FILE}"
  docker save "${FULL_TAG}" -o "$TAR_FILE"
  ls -lh "$TAR_FILE"

  echo "[export] 生成 tar.gz"
  gzip -f "$TAR_FILE"
  ls -lh "$TAR_GZ_FILE"
fi

# 无论哪种模式都打部署包
build_deploy_config_pkg

echo ""
echo "============================================"
if [ "$EXPORT_IMAGE" = true ]; then
  echo " 已导出镜像归档:   ${TAR_GZ_FILE}"
  echo " 已导出部署包:     ${BUILD_DEPLOY_FILE}"
else
  echo " 已导出部署包:     ${BUILD_DEPLOY_FILE}"
fi
echo ""
echo " 服务器上执行（在项目根目录解压覆盖）:"
echo "   tar -xzf $(basename "$BUILD_DEPLOY_FILE") -C /项目目录/"
echo " 覆盖后：web 改动刷新浏览器即可；脚本改动需重启容器。"
if [ "$EXPORT_IMAGE" = true ]; then
  echo " 镜像升级：docker load -i $(basename "$TAR_GZ_FILE")"
fi
echo "============================================"
