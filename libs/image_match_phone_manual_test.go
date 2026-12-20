package libs

import "testing"

func TestAndroidVisionManual(t *testing.T) {
	const serial = "192.168.31.173:5555"

	if err := ConfigureImageEngine("android"); err != nil {
		t.Fatal(err)
	}

	if err := SetImageTemplateDir("/home/yys/gouia/find_pic"); err != nil {
		t.Fatal(err)
	}

	d := &Device{serial: serial}

	t.Log("开始检查 Android Vision:", serial)

	if err := d.AndroidVisionStatus(); err != nil {
		t.Fatalf("Android Vision 启动失败: %v", err)
	}

	t.Log("Android Vision 服务正常")
}
