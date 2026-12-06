
#!/usr/bin/env bash
set -euo pipefail

# Gouia 图像匹配纯算法性能测试
# 不安装第三方软件

DEVICE=""
TEMPLATE_DIR=""
SCREENSHOT=""
COUNT=0
THRESHOLD=0.90

while [[ $# -gt 0 ]]; do
    case "$1" in
        --template-prefix)
        TEMPLATE_PREFIX="$2"
        shift 2
        ;;
        --device)
            DEVICE="$2"
            shift 2
            ;;
        --template-dir)
            TEMPLATE_DIR="$2"
            shift 2
            ;;
        --screenshot)
            SCREENSHOT="$2"
            shift 2
            ;;
        --count)
            COUNT="$2"
            shift 2
            ;;
        --threshold)
            THRESHOLD="$2"
            shift 2
            ;;
        -h|--help)
            echo "用法:"
            echo "./test_findimage.sh --device 设备地址 --template-dir 模板目录 --count 100"
            echo "./test_findimage.sh --screenshot screen.png --template-dir 模板目录 --count 100"
            exit 0
            ;;
        *)
            echo "未知参数: $1"
            exit 1
            ;;
    esac
done

ROOT="$(cd "$(dirname "$0")" && pwd)"
cd "$ROOT"

if [[ ! -f go.mod ]]; then
    echo "错误：当前目录没有 go.mod，请在 Gouia Go 项目根目录运行。"
    exit 1
fi

if [[ -z "$TEMPLATE_DIR" || ! -d "$TEMPLATE_DIR" ]]; then
    echo "错误：模板目录不存在：$TEMPLATE_DIR"
    exit 1
fi

if ! [[ "$COUNT" =~ ^[0-9]+$ ]]; then
    echo "错误：--count 必须是大于或等于 0 的整数"
    exit 1
fi

TEMP_SCREENSHOT=""

cleanup() {
    if [[ -n "$TEMP_SCREENSHOT" ]]; then
        rm -f "$TEMP_SCREENSHOT"
    fi
}
trap cleanup EXIT

# ADB 截图一次
if [[ -z "$SCREENSHOT" ]]; then
    if [[ -z "$DEVICE" ]]; then
        echo "错误：请指定 --device 或 --screenshot"
        exit 1
    fi

    if ! command -v adb >/dev/null 2>&1; then
        echo "错误：找不到 adb，请确认 ADB 已安装并在 PATH 中。"
        exit 1
    fi

    TEMP_SCREENSHOT="$(mktemp --suffix=.png)"
    SCREENSHOT="$TEMP_SCREENSHOT"

    echo "正在通过 ADB 截图：$DEVICE"

    if ! adb -s "$DEVICE" exec-out screencap -p > "$SCREENSHOT"; then
        echo "错误：ADB 截图失败"
        exit 1
    fi
else
    if [[ ! -f "$SCREENSHOT" ]]; then
        echo "错误：截图文件不存在：$SCREENSHOT"
        exit 1
    fi
fi

export GOUIA_TEST_SCREENSHOT="$SCREENSHOT"
export GOUIA_TEST_TEMPLATE_DIR="$TEMPLATE_DIR"
export GOUIA_TEST_COUNT="$COUNT"
export GOUIA_TEST_THRESHOLD="$THRESHOLD"
export GOUIA_TEST_TEMPLATE_PREFIX="$TEMPLATE_PREFIX"
echo
echo "======================================"
echo " Gouia 图像匹配性能测试"
echo "======================================"
echo "截图:       $SCREENSHOT"
echo "模板目录:   $TEMPLATE_DIR"
echo "测试次数:   $COUNT"
echo "匹配阈值:   $THRESHOLD"
echo "截图方式:   $([[ -n "$DEVICE" ]] && echo ADB || echo 本地文件)"
echo "======================================"
echo

go test ./libs -run '^TestImageMatchPerformance$' -count=1 -v
