#!/usr/bin/env bash
# 下载 dsh 运行时二进制（从 PyPI 提取）
#
# 用法:
#   ./build/fetch-dsh-runtime.sh                 # 已有则跳过；否则拉最新版
#   ./build/fetch-dsh-runtime.sh 0.4.0rc1        # 明确指定版本
#   ./build/fetch-dsh-runtime.sh --force         # 强制重新拉取（覆盖已有二进制）
#   DSH_RUNTIME_VERSION=0.4.0rc1 ./build/fetch-dsh-runtime.sh
#
# 说明:
#   deepseek-harness-runtime-bin 与 deepseek-harness 主程序是两条独立发布节奏。
#   PyPI 上的 wheel 版本号形如 0.3.0rc2（无点号分隔的 rc 后缀）。
#   升级时务必显式传版本或加 --force，否则本地已有二进制会直接跳过。
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

BIN_DIR="$PROJECT_ROOT/bin"
PLATFORM="manylinux_2_28_x86_64"
BIN_NAME="deepseek-harness-sdk-runtime-linux-x64"
RG_NAME="deepseek-harness-sdk-runtime-linux-x64-rg"

# ── 参数解析 ──
VERSION=""
FORCE=0
for arg in "$@"; do
    case "$arg" in
        -f|--force) FORCE=1 ;;
        -h|--help)
            sed -n '2,14p' "$0" | sed 's/^# \{0,1\}//'
            exit 0
            ;;
        *) VERSION="$arg" ;;
    esac
done
# 环境变量优先级低于命令行参数
VERSION="${VERSION:-${DSH_RUNTIME_VERSION:-}}"

print_version() {
    # 打印当前已落盘的 runtime 版本（如 0.3.0-rc.2）
    if [ -x "$BIN_DIR/$BIN_NAME" ]; then
        local v
        v="$("$BIN_DIR/$BIN_NAME" --version 2>/dev/null | head -1 | tr -d '\n')"
        echo "${v:-未知}"
    else
        echo "未安装"
    fi
}

# ── 未指定版本且非强制时：已有则跳过 ──
if [ "$FORCE" -ne 1 ] && [ -z "$VERSION" ]; then
    if [ -x "$BIN_DIR/$BIN_NAME" ] && [ -x "$BIN_DIR/$RG_NAME" ] && [ -d "$BIN_DIR/linux-x64" ]; then
        echo "==> dsh 运行时已存在（版本 $(print_version)）: $BIN_DIR/$BIN_NAME"
        echo "    如需升级，请显式传版本号或加 --force，例如: ./build/fetch-dsh-runtime.sh --force"
        exit 0
    fi
fi

# ── 版本说明 ──
PKG_SPEC="deepseek-harness-runtime-bin"
if [ -n "$VERSION" ]; then
    PKG_SPEC="deepseek-harness-runtime-bin==$VERSION"
fi

if [ "$FORCE" -eq 1 ] && [ -x "$BIN_DIR/$BIN_NAME" ]; then
    echo "==> 强制模式：当前版本 $(print_version)，即将覆盖"
fi

echo "==> 从 PyPI 下载 $PKG_SPEC ..."
TMPDIR=$(mktemp -d)
trap 'rm -rf "$TMPDIR"' EXIT

pip download "$PKG_SPEC" --no-deps -d "$TMPDIR" 2>&1 | tail -1
WHEEL=$(ls "$TMPDIR"/*${PLATFORM}*.whl 2>/dev/null | head -1)

if [ -z "$WHEEL" ]; then
    echo "ERROR: 未找到匹配平台的 wheel 文件"
    echo "      预期: *-${PLATFORM}*.whl"
    ls -la "$TMPDIR/" 2>/dev/null || true
    exit 1
fi

echo "==> 解压 wheel: $(basename "$WHEEL")"
# 不依赖系统 unzip（部分精简环境未安装）；wheel 本质是 zip，直接用 Python 标准库解压。
# 环境里已有 pip，Python 必然可用。
python3 - "$WHEEL" "$TMPDIR/wheel" <<'PYEOF'
import sys, zipfile
wheel, dest = sys.argv[1], sys.argv[2]
with zipfile.ZipFile(wheel) as z:
    z.extractall(dest)
PYEOF

echo "==> 复制二进制到 $BIN_DIR/"
mkdir -p "$BIN_DIR"
cp "$TMPDIR/wheel/deepseek_harness_runtime/runtime/$BIN_NAME" "$BIN_DIR/"
cp "$TMPDIR/wheel/deepseek_harness_runtime/runtime/$RG_NAME" "$BIN_DIR/"
cp -r "$TMPDIR/wheel/deepseek_harness_runtime/runtime/linux-x64" "$BIN_DIR/"
chmod +x "$BIN_DIR/$BIN_NAME" "$BIN_DIR/$RG_NAME"

echo "==> 完成: $BIN_DIR/$BIN_NAME ($(du -h "$BIN_DIR/$BIN_NAME" | cut -f1))"
echo "    运行时版本: $(print_version)"
