package libs

import (
	"encoding/csv"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// ============================================================
// 测试数据结构
// ============================================================

type perfTemplate struct {
	name   string
	path   string
	target string
	tpl    *ImageTemplate
}

type perfRecord struct {
	round    int
	template string
	target   string
	path     string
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
	pid         int
	stopCh      chan struct{}
	wg          sync.WaitGroup
	mu          sync.Mutex
	stopOnce    sync.Once
	lastProc    uint64
	lastSys     uint64
	hasLast     bool
	totalProc   uint64
	totalSys    uint64
	cpuPeak     float64
	rssPeak     uint64
	heapPeak    uint64
	sampleCount int
}

type perfProcSample struct {
	procTicks uint64
	sysTicks  uint64
	rssBytes  uint64
	heapBytes uint64
}

// ============================================================
// 环境变量
// ============================================================

func perfEnvInt(key string, defaultValue int) int {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return defaultValue
	}

	n, err := strconv.Atoi(value)
	if err != nil || n < 0 {
		return defaultValue
	}

	return n
}

func perfEnvFloat(key string, defaultValue float64) float64 {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return defaultValue
	}

	n, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return defaultValue
	}

	return n
}

func perfEnvDuration(key string, defaultValue time.Duration) time.Duration {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return defaultValue
	}

	d, err := time.ParseDuration(value)
	if err != nil || d <= 0 {
		return defaultValue
	}

	return d
}

// ============================================================
// 读取测试目标
// ============================================================

func perfLoadTargets() ([]string, error) {
	value := strings.TrimSpace(os.Getenv("GOUIA_TEST_TARGETS"))
	if value == "" {
		return nil, fmt.Errorf("没有指定测试目标 GOUIA_TEST_TARGETS")
	}

	var names []string

	for _, item := range strings.Split(value, "\n") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}

		names = append(names, item)
	}

	if len(names) == 0 {
		return nil, fmt.Errorf("测试目标列表为空")
	}

	return imageMatchNormalizeNames(names)
}

// ============================================================
// 获取截图
// ============================================================

func perfGetScreenshot() ([]byte, error) {
	screenshot := strings.TrimSpace(os.Getenv("GOUIA_TEST_SCREENSHOT"))

	// 指定截图文件时，直接读取文件。
	if screenshot != "" {
		data, err := os.ReadFile(screenshot)
		if err != nil {
			return nil, fmt.Errorf("读取截图失败：%w", err)
		}

		if len(data) == 0 {
			return nil, fmt.Errorf("截图文件为空：%s", screenshot)
		}

		return data, nil
	}

	device := strings.TrimSpace(os.Getenv("GOUIA_TEST_DEVICE"))
	if device == "" {
		return nil, fmt.Errorf("没有指定 ADB 设备")
	}

	// 整个测试只执行一次 ADB 截图。
	cmd := exec.Command(
		"adb",
		"-s",
		device,
		"exec-out",
		"screencap",
		"-p",
	)

	data, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("ADB 截图失败：%w", err)
	}

	if len(data) == 0 {
		return nil, fmt.Errorf("ADB 返回的截图为空")
	}

	return data, nil
}

// ============================================================
// 进程资源监控
// ============================================================

func perfReadProcSample(pid int) (perfProcSample, error) {
	var sample perfProcSample

	// 读取进程 CPU 时间。
	statData, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return sample, err
	}

	stat := string(statData)

	// comm 字段可能包含空格和括号，从最后一个右括号开始解析。
	end := strings.LastIndex(stat, ")")
	if end < 0 || end+2 >= len(stat) {
		return sample, fmt.Errorf("无法解析 /proc/%d/stat", pid)
	}

	fields := strings.Fields(stat[end+2:])
	if len(fields) < 13 {
		return sample, fmt.Errorf("进程 stat 字段不足")
	}

	utime, err := strconv.ParseUint(fields[11], 10, 64)
	if err != nil {
		return sample, err
	}

	stime, err := strconv.ParseUint(fields[12], 10, 64)
	if err != nil {
		return sample, err
	}

	sample.procTicks = utime + stime

	// 读取系统 CPU 时间。
	sysData, err := os.ReadFile("/proc/stat")
	if err != nil {
		return sample, err
	}

	for _, line := range strings.Split(string(sysData), "\n") {
		if !strings.HasPrefix(line, "cpu ") {
			continue
		}

		fields := strings.Fields(line)
		for _, field := range fields[1:] {
			value, parseErr := strconv.ParseUint(field, 10, 64)
			if parseErr == nil {
				sample.sysTicks += value
			}
		}

		break
	}

	// 读取进程 RSS。
	statusData, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err == nil {
		for _, line := range strings.Split(string(statusData), "\n") {
			if !strings.HasPrefix(line, "VmRSS:") {
				continue
			}

			fields := strings.Fields(line)
			if len(fields) >= 2 {
				kb, parseErr := strconv.ParseUint(fields[1], 10, 64)
				if parseErr == nil {
					sample.rssBytes = kb * 1024
				}
			}

			break
		}
	}

	// 读取 Go Heap。
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	sample.heapBytes = mem.HeapAlloc

	return sample, nil
}

func (m *perfMonitor) start() {
	m.pid = os.Getpid()
	m.stopCh = make(chan struct{})

	m.wg.Add(1)

	go func() {
		defer m.wg.Done()

		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				sample, err := perfReadProcSample(m.pid)
				if err != nil {
					continue
				}

				m.mu.Lock()

				if m.hasLast {
					if sample.procTicks >= m.lastProc &&
						sample.sysTicks >= m.lastSys {

						m.totalProc += sample.procTicks - m.lastProc
						m.totalSys += sample.sysTicks - m.lastSys

						if sample.sysTicks > m.lastSys {
							cpu := float64(sample.procTicks-m.lastProc) /
								float64(sample.sysTicks-m.lastSys) *
								float64(runtime.NumCPU()) * 100

							if cpu > m.cpuPeak {
								m.cpuPeak = cpu
							}
						}
					}
				}

				m.lastProc = sample.procTicks
				m.lastSys = sample.sysTicks
				m.hasLast = true

				if sample.rssBytes > m.rssPeak {
					m.rssPeak = sample.rssBytes
				}

				if sample.heapBytes > m.heapPeak {
					m.heapPeak = sample.heapBytes
				}

				m.sampleCount++

				m.mu.Unlock()

			case <-m.stopCh:
				return
			}
		}
	}()
}

// 使用 sync.Once，保证 stop 可以安全地重复调用。
func (m *perfMonitor) stop() {
	m.stopOnce.Do(func() {
		if m.stopCh != nil {
			close(m.stopCh)
		}

		m.wg.Wait()
	})
}

func (m *perfMonitor) print() {
	m.mu.Lock()
	defer m.mu.Unlock()

	fmt.Println()
	fmt.Println("========== 资源占用 ==========")
	fmt.Printf("CPU 峰值：%.2f%%\n", m.cpuPeak)
	fmt.Printf("RSS 峰值：%.2f MiB\n", float64(m.rssPeak)/1024/1024)
	fmt.Printf("Heap 峰值：%.2f MiB\n", float64(m.heapPeak)/1024/1024)
	fmt.Printf("采样次数：%d\n", m.sampleCount)
	fmt.Println("==============================")
}

// ============================================================
// CSV 导出
// ============================================================

func perfExportCSV(records []perfRecord) (string, error) {
	if len(records) == 0 {
		return "", fmt.Errorf("没有性能记录")
	}

	filename := fmt.Sprintf(
		"image_match_perf_%s.csv",
		time.Now().Format("20060102_150405"),
	)

	file, err := os.Create(filename)
	if err != nil {
		return "", err
	}
	defer file.Close()

	writer := csv.NewWriter(file)
	defer writer.Flush()

	header := []string{
		"轮次",
		"目标",
		"模板",
		"模板路径",
		"耗时_ms",
		"是否找到",
		"X",
		"Y",
		"Score",
		"错误信息",
	}

	if err := writer.Write(header); err != nil {
		return "", err
	}

	for _, record := range records {
		found := "否"
		if record.found {
			found = "是"
		}

		row := []string{
			strconv.Itoa(record.round),
			record.target,
			record.template,
			record.path,
			fmt.Sprintf("%.3f", float64(record.duration)/float64(time.Millisecond)),
			found,
			strconv.Itoa(record.x),
			strconv.Itoa(record.y),
			fmt.Sprintf("%.6f", record.score),
			record.errText,
		}

		if err := writer.Write(row); err != nil {
			return "", err
		}
	}

	writer.Flush()

	if err := writer.Error(); err != nil {
		return "", err
	}

	abs, err := filepath.Abs(filename)
	if err != nil {
		return filename, nil
	}

	return abs, nil
}

// ============================================================
// 统计输出
// ============================================================

func perfPrintTemplateStats(stats map[string]*perfTemplateStat) {
	fmt.Println()
	fmt.Println("========== 模板匹配统计 ==========")

	names := make([]string, 0, len(stats))
	for name := range stats {
		names = append(names, name)
	}

	sort.Strings(names)

	for _, name := range names {
		stat := stats[name]

		avg := time.Duration(0)
		if stat.calls > 0 {
			avg = stat.total / time.Duration(stat.calls)
		}

		min := stat.min
		if stat.calls == 0 {
			min = 0
		}

		fmt.Printf("\n模板：%s\n", name)
		fmt.Printf("  调用次数：%d\n", stat.calls)
		fmt.Printf("  成功次数：%d\n", stat.found)
		fmt.Printf("  失败次数：%d\n", stat.failed)
		fmt.Printf("  成功率：%.2f%%\n", perfRate(stat.found, stat.calls))
		fmt.Printf("  平均耗时：%.3f ms\n", float64(avg)/float64(time.Millisecond))
		fmt.Printf("  最小耗时：%.3f ms\n", float64(min)/float64(time.Millisecond))
		fmt.Printf("  最大耗时：%.3f ms\n", float64(stat.max)/float64(time.Millisecond))
		fmt.Printf("  平均分数：%.6f\n", perfAverageScore(stat.totalScore, stat.found))
		fmt.Printf("  最高分数：%.6f\n", stat.bestScore)
		fmt.Printf("  最佳坐标：(%d,%d)\n", stat.bestX, stat.bestY)
	}

	fmt.Println("\n==================================")
}

func perfRate(success, total int) float64 {
	if total == 0 {
		return 0
	}

	return float64(success) / float64(total) * 100
}

func perfAverageScore(total float64, count int) float64 {
	if count == 0 {
		return 0
	}

	return total / float64(count)
}

// ============================================================
// 主性能测试
// ============================================================

func TestImageMatchPerformance(t *testing.T) {
	// --------------------------------------------------------
	// 1. 读取测试参数
	// --------------------------------------------------------
	if strings.TrimSpace(os.Getenv("GOUIA_TEST_TARGETS")) == "" {
		t.Skip("跳过图像性能测试：未设置 GOUIA_TEST_TARGETS")
	}
	if strings.TrimSpace(os.Getenv("GOUIA_TEST_TEMPLATE_DIR")) == "" {
		t.Skip("跳过图像性能测试：未设置 GOUIA_TEST_TEMPLATE_DIR")
	}
	count := perfEnvInt("GOUIA_TEST_COUNT", 0)
	duration := perfEnvDuration("GOUIA_TEST_DURATION", 30*time.Second)
	threshold := perfEnvFloat("GOUIA_TEST_THRESHOLD", 0.8)

	if threshold < 0 || threshold > 1 {
		t.Fatalf("匹配阈值必须在 0 到 1 之间，当前值：%f", threshold)
	}

	names, err := perfLoadTargets()
	if err != nil {
		t.Fatal(err)
	}

	// --------------------------------------------------------
	// 2. 设置模板目录
	// --------------------------------------------------------

	templateDir := strings.TrimSpace(os.Getenv("GOUIA_TEST_TEMPLATE_DIR"))
	if templateDir == "" {
		t.Fatal("未指定 GOUIA_TEST_TEMPLATE_DIR")
	}

	absTemplateDir, err := filepath.Abs(templateDir)
	if err != nil {
		t.Fatalf("解析模板目录失败：%v", err)
	}

	info, err := os.Stat(absTemplateDir)
	if err != nil {
		t.Fatalf("模板目录不可用：%s：%v", absTemplateDir, err)
	}

	if !info.IsDir() {
		t.Fatalf("模板路径不是目录：%s", absTemplateDir)
	}

	if err := SetImageTemplateDir(absTemplateDir); err != nil {
		t.Fatalf("设置模板目录失败：%v", err)
	}

	t.Logf("模板根目录：%s", GetImageTemplateDir())

	// --------------------------------------------------------
	// 3. 使用正式逻辑加载全部候选模板
	// --------------------------------------------------------

	candidates, err := imageMatchLoadCandidates(names)
	if err != nil {
		t.Fatalf("加载目标模板失败：%v", err)
	}

	if len(candidates) == 0 {
		t.Fatal("没有找到任何匹配模板")
	}

	templates := make([]perfTemplate, 0, len(candidates))

	// 记录每个目标实际加载的模板数量。
	targetCounts := make(map[string]int, len(names))

	for _, candidate := range candidates {
		if candidate.template == nil {
			continue
		}

		if candidate.nameIdx < 0 || candidate.nameIdx >= len(names) {
			continue
		}

		target := names[candidate.nameIdx]

		templates = append(templates, perfTemplate{
			name:   target,
			path:   candidate.path,
			target: target,
			tpl:    candidate.template,
		})

		targetCounts[target]++
	}

	if len(templates) == 0 {
		t.Fatal("模板加载结果为空")
	}

	// --------------------------------------------------------
	// 4. 检查每个目标是否都成功加载模板
	// --------------------------------------------------------

	fmt.Println()
	fmt.Println("========== 目标模板检查 ==========")

	missingTargets := make([]string, 0)

	for _, name := range names {
		n := targetCounts[name]

		fmt.Printf("目标：%-24s 模板数量：%d\n", name, n)

		if n == 0 {
			missingTargets = append(missingTargets, name)
		}
	}

	fmt.Println("==================================")

	if len(missingTargets) > 0 {
		t.Fatalf(
			"以下目标没有找到任何模板：%s。请检查模板目录、子目录名称和文件名前缀。",
			strings.Join(missingTargets, "、"),
		)
	}

	// --------------------------------------------------------
	// 5. 输出测试配置
	// --------------------------------------------------------

	workers := imageMatchResolveWorkers(0)
	if workers < 1 {
		workers = 1
	}

	fmt.Println()
	fmt.Println("========== 测试配置 ==========")
	fmt.Printf("模板根目录：%s\n", GetImageTemplateDir())
	fmt.Printf("目标数量：%d\n", len(names))
	fmt.Printf("候选模板数量：%d\n", len(templates))
	fmt.Printf("并发工作数：%d\n", workers)
	fmt.Printf("匹配阈值：%.4f\n", threshold)
	fmt.Printf("测试次数：%d\n", count)
	fmt.Printf("测试时长：%s\n", duration)

	for _, name := range names {
		fmt.Printf("  目标：%s\n", name)
	}

	for _, item := range templates {
		fmt.Printf("  模板：%-24s %s\n", item.name, item.path)
	}

	fmt.Println("==============================")

	// --------------------------------------------------------
	// 6. 获取一次截图，只解码一次
	// --------------------------------------------------------

	screenData, err := perfGetScreenshot()
	if err != nil {
		t.Fatal(err)
	}

	fmt.Printf("\n截图大小：%.2f MiB\n", float64(len(screenData))/1024/1024)

	frame, err := NewImageFrame(screenData)
	if err != nil {
		t.Fatalf("创建 ImageFrame 失败：%v", err)
	}

	if frame == nil {
		t.Fatal("创建 ImageFrame 失败：返回的 frame 为空")
	}

	// --------------------------------------------------------
	// 7. 初始化资源监控与统计
	// --------------------------------------------------------

	monitor := &perfMonitor{}
	monitor.start()
	defer monitor.stop()

	records := make([]perfRecord, 0, 1024)

	stats := make(map[string]*perfTemplateStat, len(templates))

	for _, item := range templates {
		key := item.target + "/" + filepath.Base(item.path)

		stats[key] = &perfTemplateStat{
			min: time.Duration(math.MaxInt64),
		}
	}

	sem := make(chan struct{}, workers)

	var (
		rounds        int
		totalSearch   time.Duration
		successRounds int
		bestScore     float64
	)

	startTime := time.Now()

	fmt.Println()
	fmt.Println("========== 开始性能测试 ==========")

	// --------------------------------------------------------
	// 8. 循环测试
	//
	// 一轮 = 所有目标的全部候选模板匹配完成。
	// 每轮复用同一个 frame。
	// 不重新截图，不重新解码。
	// --------------------------------------------------------

	for {
		if count > 0 && rounds >= count {
			break
		}

		if count == 0 && time.Since(startTime) >= duration {
			break
		}

		round := rounds + 1
		roundStart := time.Now()

		type taskResult struct {
			index    int
			duration time.Duration
			result   ImageMatchResult
			err      error
		}

		results := make([]taskResult, len(templates))

		var wg sync.WaitGroup

		for i, item := range templates {
			wg.Add(1)

			go func(index int, item perfTemplate) {
				defer wg.Done()

				sem <- struct{}{}
				defer func() {
					<-sem
				}()

				taskStart := time.Now()

				result, matchErr := frame.Match(
					item.tpl,
					ImageMatchOptions{
						Threshold: threshold,
					},
				)

				results[index] = taskResult{
					index:    index,
					duration: time.Since(taskStart),
					result:   result,
					err:      matchErr,
				}
			}(i, item)
		}

		// 等待本轮所有候选模板匹配结束。
		wg.Wait()

		roundDuration := time.Since(roundStart)

		totalSearch += roundDuration
		rounds++

		// ----------------------------------------------------
		// 9. 汇总本轮结果
		// ----------------------------------------------------

		roundFound := false
		roundBestScore := 0.0

		for _, result := range results {
			item := templates[result.index]

			key := item.target + "/" + filepath.Base(item.path)
			stat := stats[key]

			found := result.err == nil &&
				result.result.Score >= threshold

			record := perfRecord{
				round:    round,
				template: filepath.Base(item.path),
				target:   item.target,
				path:     item.path,
				duration: result.duration,
				found:    found,
				score:    result.result.Score,
			}

			if result.err != nil {
				record.errText = result.err.Error()
			}

			if found {
				record.x = result.result.X
				record.y = result.result.Y

				roundFound = true

				if result.result.Score > roundBestScore {
					roundBestScore = result.result.Score
				}

				if result.result.Score > bestScore {
					bestScore = result.result.Score
				}

				stat.found++
				stat.totalScore += result.result.Score

				if result.result.Score > stat.bestScore {
					stat.bestScore = result.result.Score
					stat.bestX = result.result.X
					stat.bestY = result.result.Y
				}
			} else {
				stat.failed++
			}

			stat.calls++
			stat.total += result.duration

			if result.duration < stat.min {
				stat.min = result.duration
			}

			if result.duration > stat.max {
				stat.max = result.duration
			}

			records = append(records, record)
		}

		if roundFound {
			successRounds++
		}

		// ----------------------------------------------------
		// 10. 输出每轮结果
		// ----------------------------------------------------

		if roundFound {
			fmt.Printf(
				"\r第 %-6d 轮 | 耗时 %8.3f ms | 命中 | 最高分 %.6f",
				round,
				float64(roundDuration)/float64(time.Millisecond),
				roundBestScore,
			)
		} else {
			fmt.Printf(
				"\r第 %-6d 轮 | 耗时 %8.3f ms | 未命中",
				round,
				float64(roundDuration)/float64(time.Millisecond),
			)
		}
	}

	elapsed := time.Since(startTime)

	fmt.Println()
	fmt.Println("\n========== 测试结束 ==========")

	// --------------------------------------------------------
	// 11. 总体统计
	// --------------------------------------------------------

	avgSearch := time.Duration(0)
	if rounds > 0 {
		avgSearch = totalSearch / time.Duration(rounds)
	}

	fmt.Printf("完整搜索轮数：%d\n", rounds)
	fmt.Printf("候选模板任务数：%d\n", len(records))
	fmt.Printf("命中轮数：%d\n", successRounds)
	fmt.Printf("未命中轮数：%d\n", rounds-successRounds)
	fmt.Printf("完整搜索成功率：%.2f%%\n", perfRate(successRounds, rounds))
	fmt.Printf("总测试时间：%s\n", elapsed)
	fmt.Printf("累计搜索耗时：%s\n", totalSearch)
	fmt.Printf(
		"平均每轮搜索：%.3f ms\n",
		float64(avgSearch)/float64(time.Millisecond),
	)

	if elapsed > 0 {
		fmt.Printf(
			"每秒完整搜索：%.2f 轮\n",
			float64(rounds)/elapsed.Seconds(),
		)
	}

	fmt.Printf("最高匹配分数：%.6f\n", bestScore)

	// --------------------------------------------------------
	// 12. 模板统计
	// --------------------------------------------------------

	perfPrintTemplateStats(stats)

	// --------------------------------------------------------
	// 13. CSV 导出
	// --------------------------------------------------------

	csvPath, err := perfExportCSV(records)
	if err != nil {
		t.Errorf("CSV 导出失败：%v", err)
	} else {
		fmt.Printf("\nCSV 文件：%s\n", csvPath)
	}

	// --------------------------------------------------------
	// 14. 停止监控并输出资源占用
	// --------------------------------------------------------

	monitor.stop()
	monitor.print()

	fmt.Println("\n========== 性能测试完成 ==========")
}
