#!/usr/bin/env bash
set -euo pipefail

DEVICE=""
SCREENSHOT=""
TEMPLATE_DIR=""
COUNT="${GOUIA_TEST_COUNT:-0}"
THRESHOLD="${GOUIA_TEST_THRESHOLD:-0.8}"
DURATION="${GOUIA_TEST_DURATION:-30s}"
TARGETS=()

usage() {
    cat <<'EOF'
用法：
  ./test_findimage.sh [参数]

参数：
  --device IP:PORT       ADB 设备
  --template-dir DIR     图片模板根目录
  --screenshot FILE      指定截图文件
  --target NAME          匹配目标，可重复指定
  --count N              测试次数，0 表示按持续时间测试
  --duration TIME        测试持续时间，例如 30s、1m
  --threshold FLOAT      匹配阈值
  -h, --help             显示帮助

示例：
  ./test_findimage.sh \
    --device 192.168.31.173:5555 \
    --template-dir /home/yys/gouia/find_pic \
    --target "应用宝_去下载" \
    --target "应用_提现" \
    --target "应用宝_去观看" \
    --count 0 \
    --duration 30s
EOF
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --device)
            DEVICE="${2:?缺少设备地址}"
            shift 2
            ;;
        --template-dir)
            TEMPLATE_DIR="${2:?缺少模板目录}"
            shift 2
            ;;
        --screenshot)
            SCREENSHOT="${2:?缺少截图路径}"
            shift 2
            ;;
        --target)
            TARGETS+=("${2:?缺少目标名称}")
            shift 2
            ;;
        --count)
            COUNT="${2:?缺少测试次数}"
            shift 2
            ;;
        --duration)
            DURATION="${2:?缺少测试时长}"
            shift 2
            ;;
        --threshold)
            THRESHOLD="${2:?缺少匹配阈值}"
            shift 2
            ;;
        -h|--help)
            usage
            exit 0
            ;;
        *)
            echo "未知参数：$1"
            usage
            exit 1
            ;;
    esac
done

if [[ ${#TARGETS[@]} -eq 0 ]]; then
    echo "错误：至少需要一个 --target"
    exit 1
fi

if [[ -z "$TEMPLATE_DIR" ]]; then
    echo "错误：请使用 --template-dir 指定模板根目录"
    exit 1
fi

if [[ ! -d "$TEMPLATE_DIR" ]]; then
    echo "错误：模板目录不存在：$TEMPLATE_DIR"
    exit 1
fi

if [[ -z "$SCREENSHOT" && -z "$DEVICE" ]]; then
    echo "错误：必须指定 --device 或 --screenshot"
    exit 1
fi

if [[ -n "$SCREENSHOT" && ! -f "$SCREENSHOT" ]]; then
    echo "错误：截图文件不存在：$SCREENSHOT"
    exit 1
fi

if [[ ! "$COUNT" =~ ^[0-9]+$ ]]; then
    echo "错误：--count 必须是非负整数"
    exit 1
fi

if ! command -v go >/dev/null 2>&1; then
    echo "错误：未找到 Go"
    exit 1
fi

if [[ -n "$DEVICE" ]]; then
    if ! command -v adb >/dev/null 2>&1; then
        echo "错误：未找到 adb"
        exit 1
    fi

    if ! adb -s "$DEVICE" get-state >/dev/null 2>&1; then
        echo "错误：ADB 设备不可用：$DEVICE"
        exit 1
    fi
fi

TARGET_TEXT=""
for target in "${TARGETS[@]}"; do
    if [[ -n "$TARGET_TEXT" ]]; then
        TARGET_TEXT+=$'\n'
    fi
    TARGET_TEXT+="$target"
done

export GOUIA_TEST_DEVICE="$DEVICE"
export GOUIA_TEST_SCREENSHOT="$SCREENSHOT"
export GOUIA_TEST_TEMPLATE_DIR="$TEMPLATE_DIR"
export GOUIA_TEST_TARGETS="$TARGET_TEXT"
export GOUIA_TEST_COUNT="$COUNT"
export GOUIA_TEST_DURATION="$DURATION"
export GOUIA_TEST_THRESHOLD="$THRESHOLD"

echo "========== 图像匹配性能测试 =========="
echo "设备：${DEVICE:-使用已有截图}"
echo "模板目录：$TEMPLATE_DIR"
echo "测试次数：$COUNT"
echo "测试时长：$DURATION"
echo "匹配阈值：$THRESHOLD"
echo "测试目标："
printf '  %s\n' "${TARGETS[@]}"
echo "======================================="

go test ./libs \
    -run '^TestImageMatchPerformance$' \
    -count=1 \
    -v