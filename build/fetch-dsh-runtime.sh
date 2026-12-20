#!/usr/bin/env bash
# 下载 dsh 运行时二进制（从 PyPI 提取）
# 用法: ./build/fetch-dsh-runtime.sh
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

BIN_DIR="$PROJECT_ROOT/bin"
PLATFORM="manylinux_2_28_x86_64"
BIN_NAME="deepseek-harness-sdk-runtime-linux-x64"
RG_NAME="deepseek-harness-sdk-runtime-linux-x64-rg"

# 已有则跳过
if [ -x "$BIN_DIR/$BIN_NAME" ] && [ -x "$BIN_DIR/$RG_NAME" ] && [ -d "$BIN_DIR/linux-x64" ]; then
    echo "==> dsh 运行时已存在: $BIN_DIR/$BIN_NAME ($(du -h "$BIN_DIR/$BIN_NAME" | cut -f1))"
    exit 0
fi

echo "==> 从 PyPI 下载 deepseek-harness-runtime-bin ..."
TMPDIR=$(mktemp -d)
trap 'rm -rf "$TMPDIR"' EXIT

pip download deepseek-harness-runtime-bin --no-deps -d "$TMPDIR" 2>&1 | tail -1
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