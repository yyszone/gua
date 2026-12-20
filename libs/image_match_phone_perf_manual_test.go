package libs

import (
	"fmt"
	"testing"
	"time"
)

func TestAndroidVisionFindImagePerf(t *testing.T) {
	const serial = "192.168.31.173:5555"
	const target = "uc主层提现"
	const count = 10

	if err := ConfigureImageEngine("android"); err != nil {
		t.Fatal(err)
	}

	if err := SetImageTemplateDir("/home/yys/gouia/find_pic"); err != nil {
		t.Fatal(err)
	}

	d := &Device{serial: serial}

	if err := d.AndroidVisionStatus(); err != nil {
		t.Fatalf("Android Vision 启动失败: %v", err)
	}

	var total time.Duration
	var min time.Duration
	var max time.Duration
	success := 0

	t.Logf("开始测试: device=%s target=%s count=%d", serial, target, count)

	for i := 0; i < count; i++ {
		start := time.Now()

		x, y, index, name, score, err :=
			d.FindImageAndroid(target, 0.8, false, 1)

		elapsed := time.Since(start)
		total += elapsed

		if i == 0 || elapsed < min {
			min = elapsed
		}
		if elapsed > max {
			max = elapsed
		}

		if err != nil {
			t.Logf(
				"第 %02d 次: 失败 | 耗时=%v | error=%v",
				i+1, elapsed, err,
			)
			continue
		}

		success++

		t.Logf(
			"第 %02d 次: 成功 | 耗时=%v | x=%.1f y=%.1f index=%d name=%s score=%.4f",
			i+1, elapsed, x, y, index, name, score,
		)
	}

	t.Log("========== 性能统计 ==========")
	t.Logf("成功次数: %d/%d", success, count)
	t.Logf("总耗时: %v", total)
	t.Logf("平均耗时: %v", total/count)
	t.Logf("最快耗时: %v", min)
	t.Logf("最慢耗时: %v", max)
	t.Logf("长连接状态: %s", fmt.Sprint("同一 Device 实例连续请求"))
}
