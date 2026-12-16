
package libs

import (
	"encoding/csv"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type perfTemplate struct {
	name string
	tpl  *ImageTemplate
}

type perfRecord struct {
	round    int
	template string
	duration time.Duration
	found    bool
	x        int
	y        int
	score    float64
	errText  string
}

type perfTemplateStat struct {
	calls      int
	found      int
	failed     int
	total      time.Duration
	min        time.Duration
	max        time.Duration
	totalScore float64
	bestScore  float64
	bestX      int
	bestY      int
}

type perfMonitor struct {
	pid int

	stopCh chan struct{}
	wg     sync.WaitGroup

	lastProc uint64
	lastSys  uint64
	hasLast  bool

	totalProc uint64
	totalSys  uint64

	cpuPeak float64
	rssPeak uint64
	heapPeak uint64

	sampleCount int
}

type perfProcSample struct {
	procTicks uint64
	sysTicks  uint64
	rssBytes  uint64
	heapBytes uint64
}

func perfReadProcSample(pid int) (perfProcSample, error) {
	var sample perfProcSample

	statData, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return sample, err
	}

	statText := string(statData)
	rightBracket := strings.LastIndex(statText, ")")
	if rightBracket < 0 || rightBracket+1 >= len(statText) {
		return sample, fmt.Errorf("进程 stat 格式异常")
	}

	fields := strings.Fields(statText[rightBracket+1:])
	if len(fields) < 13 {
		return sample, fmt.Errorf("进程 stat 字段不足")
	}

	userTicks, err := strconv.ParseUint(fields[11], 10, 64)
	if err != nil {
		return sample, err
	}

	systemTicks, err := strconv.ParseUint(fields[12], 10, 64)
	if err != nil {
		return sample, err
	}

	sample.procTicks = userTicks + systemTicks

	cpuData, err := os.ReadFile("/proc/stat")
	if err != nil {
		return sample, err
	}

	cpuFields := strings.Fields(strings.SplitN(string(cpuData), "\n", 2)[0])
	if len(cpuFields) < 2 || cpuFields[0] != "cpu" {
		return sample, fmt.Errorf("系统 CPU 信息格式异常")
	}

	for _, field := range cpuFields[1:] {
		value, parseErr := strconv.ParseUint(field, 10, 64)
		if parseErr == nil {
			sample.sysTicks += value
		}
	}

	statusData, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err == nil {
		for _, line := range strings.Split(string(statusData), "\n") {
			if strings.HasPrefix(line, "VmRSS:") {
				parts := strings.Fields(line)
				if len(parts) >= 2 {
					kb, parseErr := strconv.ParseUint(parts[1], 10, 64)
					if parseErr == nil {
						sample.rssBytes = kb * 1024
					}
				}
				break
			}
		}
	}

	var memStats runtime.MemStats
	runtime.ReadMemStats(&memStats)
	sample.heapBytes = memStats.HeapAlloc

	return sample, nil
}

func (m *perfMonitor) sample() {
	current, err := perfReadProcSample(m.pid)
	if err != nil {
		return
	}

	m.sampleCount++

	if current.rssBytes > m.rssPeak {
		m.rssPeak = current.rssBytes
	}

	if current.heapBytes > m.heapPeak {
		m.heapPeak = current.heapBytes
	}

	if m.hasLast {
		procDiff := current.procTicks - m.lastProc
		sysDiff := current.sysTicks - m.lastSys

		if sysDiff > 0 {
			cpu := float64(procDiff) / float64(sysDiff) *
				float64(runtime.NumCPU()) * 100

			m.totalProc += procDiff
			m.totalSys += sysDiff

			if cpu > m.cpuPeak {
				m.cpuPeak = cpu
			}
		}
	}

	m.lastProc = current.procTicks
	m.lastSys = current.sysTicks
	m.hasLast = true
}

func (m *perfMonitor) startMonitor() {
	m.pid = os.Getpid()
	m.stopCh = make(chan struct{})

	m.sample()
	m.wg.Add(1)

	go func() {
		defer m.wg.Done()

		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				m.sample()
			case <-m.stopCh:
				m.sample()
				return
			}
		}
	}()
}

func (m *perfMonitor) stopMonitor() {
	if m.stopCh == nil {
		return
	}

	close(m.stopCh)
	m.wg.Wait()
}

func (m *perfMonitor) averageCPU() float64 {
	if m.totalSys == 0 {
		return 0
	}

	return float64(m.totalProc) / float64(m.totalSys) *
		float64(runtime.NumCPU()) * 100
}

func perfFormatBytes(value uint64) string {
	if value >= 1024*1024*1024 {
		return fmt.Sprintf("%.2f GB", float64(value)/(1024*1024*1024))
	}
	if value >= 1024*1024 {
		return fmt.Sprintf("%.2f MB", float64(value)/(1024*1024))
	}
	return fmt.Sprintf("%.2f KB", float64(value)/1024)
}

func perfEnvInt(name string, defaultValue int) int {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return defaultValue
	}

	result, err := strconv.Atoi(value)
	if err != nil || result <= 0 {
		return defaultValue
	}
	return result
}

func perfEnvFloat(name string, defaultValue float64) float64 {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return defaultValue
	}

	result, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return defaultValue
	}
	return result
}

func perfEnvDuration(name string, defaultValue time.Duration) time.Duration {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return defaultValue
	}

	duration, err := time.ParseDuration(value)
	if err != nil || duration <= 0 {
		return defaultValue
	}
	return duration
}

func TestImageMatchPerformance(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("当前性能监控使用 Linux /proc，仅支持 Linux")
	}

	screenshotPath := strings.TrimSpace(os.Getenv("GOUIA_TEST_SCREENSHOT"))
	templateDir := strings.TrimSpace(os.Getenv("GOUIA_TEST_TEMPLATE_DIR"))
	templatePrefix := strings.TrimSpace(os.Getenv("GOUIA_TEST_TEMPLATE_PREFIX"))

	threshold := perfEnvFloat("GOUIA_TEST_THRESHOLD", 0.90)

	// 默认限时 30 秒。
	durationLimit := perfEnvDuration(
		"GOUIA_TEST_DURATION",
		30*time.Second,
	)

	// 兼容旧版固定次数模式。
	count := perfEnvInt("GOUIA_TEST_COUNT", 0)

	csvPath := strings.TrimSpace(os.Getenv("GOUIA_TEST_CSV"))
	if csvPath == "" {
		csvPath = "/tmp/gouia_image_match_perf.csv"
	}

	if screenshotPath == "" {
		 t.Skip("跳过图片匹配性能测试：未设置 GOUIA_TEST_SCREENSHOT")
	}
	if templateDir == "" {
		t.Fatal("缺少 GOUIA_TEST_TEMPLATE_DIR")
	}
	if threshold < 0 || threshold > 1 {
		t.Fatalf("匹配阈值无效：%v", threshold)
	}

	// 截图只读取一次、解码一次。
	screenshotData, err := os.ReadFile(screenshotPath)
	if err != nil {
		t.Fatalf("读取截图失败：%v", err)
	}

	frame, err := NewImageFrame(screenshotData)
	if err != nil {
		t.Fatalf("创建截图对象失败：%v", err)
	}

	// 模板只读取一次、解码一次。
	entries, err := os.ReadDir(templateDir)
	if err != nil {
		t.Fatalf("读取模板目录失败：%v", err)
	}

	templates := make([]perfTemplate, 0, len(entries))

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}

		name := entry.Name()

		if templatePrefix != "" && !strings.HasPrefix(name, templatePrefix) {
			continue
		}

		ext := strings.ToLower(filepath.Ext(name))
		switch ext {
		case ".png", ".jpg", ".jpeg", ".gif":
		default:
			continue
		}

		path := filepath.Join(templateDir, name)
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Logf("跳过模板 %s：读取失败：%v", name, readErr)
			continue
		}

		tpl, templateErr := NewImageTemplate(data)
		if templateErr != nil {
			t.Logf("跳过模板 %s：解码失败：%v", name, templateErr)
			continue
		}

		templates = append(templates, perfTemplate{
			name: name,
			tpl:  tpl,
		})
	}

	if len(templates) == 0 {
		t.Fatal("没有找到可用模板")
	}

	templateStats := make([]perfTemplateStat, len(templates))

	records := make([]perfRecord, 0, 4096)

	var (
		totalDuration time.Duration
		minDuration   = time.Duration(math.MaxInt64)
		maxDuration   time.Duration
		successCount  int
		failedCount   int
		matchCount    int
	)

	fmt.Println()
	fmt.Println("======================================")
	fmt.Println(" Gouia 旧版图像匹配性能测试")
	fmt.Println("======================================")
	fmt.Printf("截图尺寸:       %d x %d\n", frame.width, frame.height)
	fmt.Printf("模板目录:       %s\n", templateDir)
	fmt.Printf("模板前缀:       %s\n", templatePrefix)
	fmt.Printf("模板数量:       %d\n", len(templates))
	if count > 0 {
		fmt.Printf("测试模式:       固定次数（每张 %d 次）\n", count)
	} else {
		fmt.Printf("测试模式:       限时 %v\n", durationLimit)
	}
	fmt.Printf("匹配阈值:       %.2f\n", threshold)
	fmt.Printf("CPU 核心数:     %d\n", runtime.NumCPU())
	fmt.Println("--------------------------------------")

	for i, item := range templates {
		fmt.Printf("%2d. %s (%dx%d)\n",
			i+1, item.name, item.tpl.width, item.tpl.height)
	}

	fmt.Println("======================================")
	fmt.Println()

	monitor := &perfMonitor{}
	monitor.startMonitor()

	startAll := time.Now()
	deadline := startAll.Add(durationLimit)

	options := ImageMatchOptions{
		Threshold: threshold,
	}

	fmt.Println("开始匹配，实时进度每秒更新一次...")
	fmt.Println()

	lastProgress := time.Now()
	lastProgressCount := 0
	round := 0
	stopByDuration := false

	for {
		// 固定次数模式。
		if count > 0 && round >= count {
			break
		}

		// 限时模式：每轮开始前检查时间。
		if count <= 0 && !time.Now().Before(deadline) {
			stopByDuration = true
			break
		}

		round++

		for index, item := range templates {
			if count <= 0 && !time.Now().Before(deadline) {
				stopByDuration = true
				break
			}

			start := time.Now()
			result, matchErr := frame.Match(item.tpl, options)
			elapsed := time.Since(start)

			found := matchErr == nil
			errText := ""
			if matchErr != nil {
				errText = matchErr.Error()
			}

			records = append(records, perfRecord{
				round:    round,
				template: item.name,
				duration: elapsed,
				found:    found,
				x:        result.X,
				y:        result.Y,
				score:    result.Score,
				errText:  errText,
			})

			stat := &templateStats[index]
			stat.calls++
			stat.total += elapsed
			stat.totalScore += result.Score

			if stat.calls == 1 || elapsed < stat.min {
				stat.min = elapsed
			}
			if elapsed > stat.max {
				stat.max = elapsed
			}
			if result.Score > stat.bestScore {
				stat.bestScore = result.Score
				stat.bestX = result.X
				stat.bestY = result.Y
			}

			if found {
				stat.found++
				successCount++
			} else {
				stat.failed++
				failedCount++
			}

			totalDuration += elapsed
			if elapsed < minDuration {
				minDuration = elapsed
			}
			if elapsed > maxDuration {
				maxDuration = elapsed
			}

			matchCount++

			// 每秒输出一次进度。
			if time.Since(lastProgress) >= time.Second {
				elapsedAll := time.Since(startAll)
				speed := float64(matchCount-lastProgressCount) /
					time.Since(lastProgress).Seconds()

				if count > 0 {
					fmt.Printf(
						"\r进度：%d/%d  匹配：%d  成功：%d  速度：%.1f 次/秒  已用：%v",
						round, count, matchCount, successCount,
						speed, elapsedAll.Round(time.Second),
					)
				} else {
					remaining := time.Until(deadline)
					if remaining < 0 {
						remaining = 0
					}

					fmt.Printf(
						"\r进度：%v/%v  匹配：%d  成功：%d  速度：%.1f 次/秒  剩余：%v",
						elapsedAll.Round(time.Second),
						durationLimit,
						matchCount,
						successCount,
						speed,
						remaining.Round(time.Second),
					)
				}

				lastProgress = time.Now()
				lastProgressCount = matchCount
			}
		}

		if stopByDuration {
			break
		}
	}

	totalElapsed := time.Since(startAll)
	monitor.stopMonitor()

	fmt.Println()
	fmt.Println()
	fmt.Println("匹配阶段结束，正在保存统计结果...")

	// 保存 CSV。
	if err := os.MkdirAll(filepath.Dir(csvPath), 0755); err != nil {
		t.Fatalf("创建 CSV 目录失败：%v", err)
	}

	csvFile, err := os.Create(csvPath)
	if err != nil {
		t.Fatalf("创建 CSV 文件失败：%v", err)
	}

	writer := csv.NewWriter(csvFile)

	csvErr := writer.Write([]string{
		"轮次",
		"模板",
		"耗时_ms",
		"是否找到",
		"X",
		"Y",
		"Score",
		"错误信息",
	})

	if csvErr == nil {
		for _, record := range records {
			csvErr = writer.Write([]string{
				strconv.Itoa(record.round),
				record.template,
				strconv.FormatFloat(
					float64(record.duration)/float64(time.Millisecond),
					'f', 4, 64,
				),
				strconv.FormatBool(record.found),
				strconv.Itoa(record.x),
				strconv.Itoa(record.y),
				strconv.FormatFloat(record.score, 'f', 6, 64),
				record.errText,
			})
			if csvErr != nil {
				break
			}
		}
	}

	writer.Flush()
	if csvErr == nil {
		csvErr = writer.Error()
	}

	closeErr := csvFile.Close()
	if csvErr != nil {
		t.Fatalf("写入 CSV 失败：%v", csvErr)
	}
	if closeErr != nil {
		t.Fatalf("关闭 CSV 文件失败：%v", closeErr)
	}

	averageDuration := time.Duration(0)
	if matchCount > 0 {
		averageDuration = totalDuration / time.Duration(matchCount)
	}

	fmt.Println()
	fmt.Println("======================================")
	fmt.Println(" 总体性能统计")
	fmt.Println("======================================")
	fmt.Printf("测试模式:         ")
	if count > 0 {
		fmt.Printf("固定次数\n")
	} else {
		fmt.Printf("限时测试\n")
	}
	fmt.Printf("实际测试耗时:     %v\n", totalElapsed.Round(time.Millisecond))
	fmt.Printf("总匹配次数:       %d\n", matchCount)
	fmt.Printf("完成轮数:         %d\n", round)
	fmt.Printf("匹配成功:         %d\n", successCount)
	fmt.Printf("匹配失败:         %d\n", failedCount)

	if matchCount > 0 {
		fmt.Printf("成功率:           %.2f%%\n",
			float64(successCount)/float64(matchCount)*100)
	}

	fmt.Println("--------------------------------------")
	fmt.Printf("算法总耗时:       %v\n", totalDuration)
	fmt.Printf("平均单次耗时:     %v\n", averageDuration)

	if matchCount > 0 {
		fmt.Printf("最快单次耗时:     %v\n", minDuration)
		fmt.Printf("最慢单次耗时:     %v\n", maxDuration)
	}

	fmt.Println("--------------------------------------")
	fmt.Printf("CPU 平均占用:     %.2f%%\n", monitor.averageCPU())
	fmt.Printf("CPU 峰值占用:     %.2f%%\n", monitor.cpuPeak)
	fmt.Printf("进程 RSS 峰值:    %s\n", perfFormatBytes(monitor.rssPeak))
	fmt.Printf("Go Heap 峰值:     %s\n", perfFormatBytes(monitor.heapPeak))
	fmt.Printf("CPU 采样次数:     %d\n", monitor.sampleCount)
	fmt.Printf("CSV 结果:         %s\n", csvPath)
	fmt.Println("======================================")

	fmt.Println()
	fmt.Println("======================================")
	fmt.Println(" 模板性能明细")
	fmt.Println("======================================")

	for index, item := range templates {
		stat := templateStats[index]
		if stat.calls == 0 {
			fmt.Printf("\n模板: %s（本次未执行）\n", item.name)
			continue
		}

		avg := stat.total / time.Duration(stat.calls)

		fmt.Printf("\n模板: %s\n", item.name)
		fmt.Printf("  测试次数:       %d\n", stat.calls)
		fmt.Printf("  成功次数:       %d\n", stat.found)
		fmt.Printf("  失败次数:       %d\n", stat.failed)
		fmt.Printf("  成功率:         %.2f%%\n",
			float64(stat.found)/float64(stat.calls)*100)
		fmt.Printf("  平均耗时:       %v\n", avg)
		fmt.Printf("  最快耗时:       %v\n", stat.min)
		fmt.Printf("  最慢耗时:       %v\n", stat.max)
		fmt.Printf("  平均分数:       %.6f\n",
			stat.totalScore/float64(stat.calls))
		fmt.Printf("  最高分数:       %.6f\n", stat.bestScore)
		fmt.Printf("  最高分坐标:     (%d, %d)\n",
			stat.bestX, stat.bestY)
	}

	fmt.Println()
	fmt.Println("性能测试完成。")
}
