package libs

import (
	"os"
	"strings"
	"testing"
)

func androidVisionManualDevice(t *testing.T) *Device {
	t.Helper()

	serial := strings.TrimSpace(os.Getenv("GOUIA_ANDROID_VISION_TARGET"))
	templateDir := strings.TrimSpace(os.Getenv("GOUIA_TEST_TEMPLATE_DIR"))

	if serial == "" {
		t.Skip("跳过 Android Vision 手动测试：未设置 GOUIA_ANDROID_VISION_TARGET")
	}
	if templateDir == "" {
		t.Skip("跳过 Android Vision 手动测试：未设置 GOUIA_TEST_TEMPLATE_DIR")
	}

	if err := ConfigureImageEngine("android"); err != nil {
		t.Fatalf("配置 Android 图像引擎失败：%v", err)
	}
	if err := SetImageTemplateDir(templateDir); err != nil {
		t.Fatalf("设置图像模板目录失败：%v", err)
	}

	return &Device{serial: serial}
}

func TestAndroidVisionManual(t *testing.T) {
	d := androidVisionManualDevice(t)

	t.Log("开始检查 Android Vision:", d.serial)

	if err := d.AndroidVisionStatus(); err != nil {
		t.Fatalf("Android Vision 启动失败：%v", err)
	}

	t.Log("Android Vision 服务正常")
}
