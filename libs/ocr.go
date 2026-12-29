// Package libs provides Gouia's Device.OCR compatibility API backed by
// the bundled persistent ncnn worker runtime.
//
// Keep this file instead of the old tesseract_ocr.go. Do not keep both files,
// because they declare the same OCR API and cache symbols.
package libs

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"image"
	"image/color"
	_ "image/jpeg"
	"image/png"
	"io"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	ocrCacheTTL       = 3 * time.Second
	ocrCallTimeout    = 30 * time.Second
	ocrDefaultHGap    = 30 // retained for source compatibility
	ocrDefaultVGap    = 10 // retained for source compatibility
	ocrMaxCacheDevice = 512
)

// GouiaOCRVersion returns the resolved Go module version embedded in the
// Gouia executable. It reads build metadata and does not inspect files or
// invoke the Go tool at runtime.
//
// When GouiaOCR is pinned in go.mod, this normally returns e.g. "v1.3.3".
// For a local replace with no semantic version, it returns "devel (local replace)".
func GouiaOCRVersion() string {
	worker := findOCRWorker()
	if worker == "" {
		return "external-runtime (not found)"
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(worker), "VERSION"))
	if err != nil {
		return "external-runtime"
	}
	version := strings.TrimSpace(string(data))
	if version == "" {
		return "external-runtime"
	}
	return version
}

// OCROptions keeps the old Gouia/Tesseract call signature so existing tasks
// do not need to be rewritten. PSM, Config, Lang and gap thresholds are
// compatibility fields; PP-OCRv6 model configuration controls recognition.
type OCROptions struct {
	ImageBytes  []byte
	Lang        string
	PSM         int
	Config      string
	SearchText  string
	BinarizeNum int

	HorizontalGapThreshold int
	VerticalGapThreshold   int
	XYPercentage           bool
	TextPadding            string
}

// OCRRegion is a detected text line/region in the original screenshot.
type OCRRegion struct {
	Text     string  `json:"text"`
	CenterX  float64 `json:"centerX"`
	CenterY  float64 `json:"centerY"`
	Accuracy float64 `json:"accuracy"`
	Box      [4]int  `json:"box"`
}

// OCRResult preserves the legacy Device.OCR return format.
type OCRResult struct {
	Regions []OCRRegion `json:"regions"`
	AllText string      `json:"allText"`
}

// OCRPerformance contains per-call timings. Durations use Go's time.Duration
// unit (nanoseconds internally); log them with String(), e.g. 12.4ms.
// It is returned separately to keep OCRResult's legacy JSON/API unchanged.
type OCRPerformance struct {
	Total       time.Duration
	Screenshot  time.Duration
	CacheLookup time.Duration
	Preprocess  time.Duration
	Decode      time.Duration
	LockWait    time.Duration
	Initialize  time.Duration
	Inference   time.Duration
	Convert     time.Duration

	ImageBytes     int
	ProcessedBytes int
	ImageWidth     int
	ImageHeight    int
	RegionCount    int
	CacheHit       bool
}

// String returns a concise diagnostic line. It is never printed automatically.
func (p OCRPerformance) String() string {
	return fmt.Sprintf(
		"total=%s screenshot=%s cache=%s preprocess=%s decode=%s lock=%s init=%s infer=%s convert=%s cache_hit=%t image=%dx%d bytes=%d/%d regions=%d",
		p.Total, p.Screenshot, p.CacheLookup, p.Preprocess, p.Decode,
		p.LockWait, p.Initialize, p.Inference, p.Convert, p.CacheHit,
		p.ImageWidth, p.ImageHeight, p.ImageBytes, p.ProcessedBytes, p.RegionCount,
	)
}

type ocrCacheEntry struct {
	imgHash   uint64
	optsKey   string
	result    *OCRResult
	createdAt time.Time
}

var (
	// One long-lived service/worker is shared by all Device instances.
	ocrService       *ocrWorkerService
	ocrServiceMu     sync.Mutex
	ocrServiceLifeMu sync.RWMutex

	// Local serialization fallback. DistLockHook may coordinate processes.
	ocrMutex sync.Mutex

	deviceOCRCaches   = make(map[string]*ocrCacheEntry)
	deviceOCRCachesMu sync.RWMutex

	// Configure once during application startup; do not change while OCR is running.
	DistLockHook func(serial string, timeout time.Duration) (unlock func(), err error)

	ocrInitWarningMu sync.Mutex
	ocrInitWarning   string
)

// InitGouiaOCR eagerly initializes the shared native worker. It is optional:
// Device.OCR initializes lazily on the first request.
func InitGouiaOCR() error {
	ocrServiceLifeMu.Lock()
	defer ocrServiceLifeMu.Unlock()

	if _, _, err := getGouiaOCRLocked(); err != nil {
		logOCRInitFailure(err)
		return err
	}
	clearOCRInitWarning()
	return nil
}

// CloseGouiaOCR stops the persistent worker. Call after all OCR goroutines stop.
func CloseGouiaOCR() error {
	ocrServiceLifeMu.Lock()
	defer ocrServiceLifeMu.Unlock()

	ocrServiceMu.Lock()
	service := ocrService
	ocrService = nil
	ocrServiceMu.Unlock()

	if service == nil {
		return nil
	}
	return service.Close()
}

// getGouiaOCRLocked returns the shared service. The caller must hold
// ocrServiceLifeMu.RLock or ocrServiceLifeMu.Lock.
func getGouiaOCRLocked() (*ocrWorkerService, bool, error) {
	ocrServiceMu.Lock()
	defer ocrServiceMu.Unlock()

	if ocrService != nil {
		return ocrService, false, nil
	}
	workerPath, configPath, err := configureOCRRuntimePaths()
	if err != nil {
		return nil, false, err
	}
	service, err := newOCRWorkerService(workerPath, configPath)
	if err != nil {
		return nil, false, fmt.Errorf("初始化 GouiaOCR Worker 失败：%w", err)
	}
	ocrService = service
	return service, true, nil
}

// OCR preserves the original API. The first return value is guaranteed
// non-nil, including on errors, so legacy callers that ignore err do not panic.
func (d *Device) OCR(opts OCROptions) (*OCRResult, error) {
	result, _, err := d.OCRWithPerformance(opts)
	return result, err
}

// OCRWithPerformance runs OCR and returns stage timings without printing them.
// Existing d.OCR(...) callers remain source-compatible; use this method when
// the caller wants to log or collect performance data.
func (d *Device) OCRWithPerformance(opts OCROptions) (result *OCRResult, perf OCRPerformance, retErr error) {
	started := time.Now()
	result = emptyOCRResult()
	defer func() {
		if result == nil {
			result = emptyOCRResult()
		}
		perf.Total = time.Since(started)
		perf.RegionCount = len(result.Regions)
	}()

	if d == nil {
		return nil, perf, errors.New("OCR: Device 为空")
	}

	// Tesseract-compatible fields are retained to avoid breaking old tasks.
	if opts.Lang == "" {
		opts.Lang = "chi_sim"
	}
	if opts.PSM == 0 {
		opts.PSM = 3
	}
	if opts.HorizontalGapThreshold <= 0 {
		opts.HorizontalGapThreshold = ocrDefaultHGap
	}
	if opts.VerticalGapThreshold <= 0 {
		opts.VerticalGapThreshold = ocrDefaultVGap
	}

	imgData := opts.ImageBytes
	if len(imgData) == 0 {
		t := time.Now()
		var err error
		imgData, err = d.Screenshot()
		perf.Screenshot = time.Since(t)
		if err != nil {
			return nil, perf, fmt.Errorf("获取设备截图失败: %w", err)
		}
	}
	if len(imgData) == 0 {
		return nil, perf, errors.New("OCR: 图片数据为空")
	}
	perf.ImageBytes = len(imgData)
	perf.ProcessedBytes = len(imgData)

	cacheDeviceKey := d.serial
	if cacheDeviceKey == "" {
		cacheDeviceKey = fmt.Sprintf("device:%p", d)
	}
	imgHash := hashImgData(imgData)
	optionKey := optsKey(opts)

	t := time.Now()
	if cached := getCachedOCR(cacheDeviceKey, imgHash, optionKey); cached != nil {
		perf.CacheLookup = time.Since(t)
		perf.CacheHit = true
		return cached, perf, nil
	}
	perf.CacheLookup = time.Since(t)

	processedData := imgData
	if opts.BinarizeNum > 0 && opts.BinarizeNum <= 255 {
		t = time.Now()
		var err error
		processedData, err = binarizeImage(imgData, uint8(opts.BinarizeNum))
		perf.Preprocess = time.Since(t)
		if err != nil {
			return nil, perf, fmt.Errorf("图片二值化失败: %w", err)
		}
		perf.ProcessedBytes = len(processedData)
	}

	// The native engine decodes and validates the image itself. Only decode
	// the lightweight image header when the caller explicitly needs normalized
	// coordinates; the common pixel-coordinate path avoids this extra pass.
	var imageWidth, imageHeight float64
	if opts.XYPercentage {
		t = time.Now()
		cfg, _, decodeErr := image.DecodeConfig(bytes.NewReader(processedData))
		perf.Decode = time.Since(t)
		if decodeErr != nil {
			return nil, perf, fmt.Errorf("解析 OCR 图片尺寸失败: %w", decodeErr)
		}
		if cfg.Width <= 0 || cfg.Height <= 0 {
			return nil, perf, errors.New("解析 OCR 图片尺寸失败: 图片宽高无效")
		}
		perf.ImageWidth, perf.ImageHeight = cfg.Width, cfg.Height
		imageWidth, imageHeight = float64(cfg.Width), float64(cfg.Height)
	}

	// Respect a caller-provided distributed lock. Otherwise use a local mutex.
	t = time.Now()
	unlock := func() {}
	if DistLockHook != nil {
		var lockErr error
		unlock, lockErr = DistLockHook(d.serial, ocrCallTimeout)
		if lockErr != nil {
			perf.LockWait = time.Since(t)
			return nil, perf, fmt.Errorf("等待全局 OCR 锁失败: %w", lockErr)
		}
		if unlock == nil {
			unlock = func() {}
		}
	} else {
		ocrMutex.Lock()
		unlock = ocrMutex.Unlock
	}
	perf.LockWait = time.Since(t)
	defer unlock()

	ctx, cancel := context.WithTimeout(context.Background(), ocrCallTimeout)
	defer cancel()

	// CloseGouiaOCR takes the exclusive life lock and waits for in-flight calls.
	ocrServiceLifeMu.RLock()
	t = time.Now()
	service, _, err := getGouiaOCRLocked()
	perf.Initialize = time.Since(t)
	if err != nil {
		ocrServiceLifeMu.RUnlock()
		logOCRInitFailure(err)
		return nil, perf, err
	}

	t = time.Now()
	nativeResult, inferErr := service.RecognizeBytes(ctx, processedData)
	perf.Inference = time.Since(t)
	ocrServiceLifeMu.RUnlock()
	if inferErr != nil {
		ocrServiceMu.Lock()
		if ocrService == service {
			ocrService = nil
		}
		ocrServiceMu.Unlock()
		_ = service.Close()
		return nil, perf, fmt.Errorf("GouiaOCR ncnn 识别失败: %w", inferErr)
	}

	clearOCRInitWarning()
	t = time.Now()
	result = convertGouiaOCRResult(nativeResult, opts, imageWidth, imageHeight)
	perf.Convert = time.Since(t)
	putCachedOCR(cacheDeviceKey, imgHash, optionKey, result)
	return cloneOCRResult(result), perf, nil
}

// OCRText is a convenience method for callers that only need plain text.
func (d *Device) OCRText(opts OCROptions) (string, error) {
	result, err := d.OCR(opts)
	if err != nil {
		return "", err
	}
	return result.AllText, nil
}

// InvalidateOCRCache removes the cached OCR result for this device.
func (d *Device) InvalidateOCRCache() {
	if d == nil {
		return
	}
	key := d.serial
	if key == "" {
		key = fmt.Sprintf("device:%p", d)
	}
	deviceOCRCachesMu.Lock()
	delete(deviceOCRCaches, key)
	deviceOCRCachesMu.Unlock()
}

func emptyOCRResult() *OCRResult {
	return &OCRResult{Regions: make([]OCRRegion, 0)}
}

func hashImgData(data []byte) uint64 {
	h := fnv.New64a()
	_, _ = h.Write(data)
	return h.Sum64()
}

// Only options that affect adapter output are included. PSM, Config, Lang and
// word-gap thresholds are legacy Tesseract fields and are ignored by PP-OCRv6.
func optsKey(o OCROptions) string {
	return fmt.Sprintf("%s|%d|%t|%s", o.SearchText, o.BinarizeNum, o.XYPercentage, o.TextPadding)
}

func getCachedOCR(device string, imgHash uint64, key string) *OCRResult {
	now := time.Now()
	deviceOCRCachesMu.RLock()
	entry := deviceOCRCaches[device]
	if entry == nil || entry.imgHash != imgHash || entry.optsKey != key || now.Sub(entry.createdAt) >= ocrCacheTTL {
		deviceOCRCachesMu.RUnlock()
		return nil
	}
	result := cloneOCRResult(entry.result)
	deviceOCRCachesMu.RUnlock()
	return result
}

func putCachedOCR(device string, imgHash uint64, key string, result *OCRResult) {
	now := time.Now()
	deviceOCRCachesMu.Lock()
	defer deviceOCRCachesMu.Unlock()

	for serial, entry := range deviceOCRCaches {
		if now.Sub(entry.createdAt) >= ocrCacheTTL {
			delete(deviceOCRCaches, serial)
		}
	}
	if _, exists := deviceOCRCaches[device]; !exists && len(deviceOCRCaches) >= ocrMaxCacheDevice {
		var oldestKey string
		var oldest time.Time
		for serial, entry := range deviceOCRCaches {
			if oldestKey == "" || entry.createdAt.Before(oldest) {
				oldestKey, oldest = serial, entry.createdAt
			}
		}
		if oldestKey != "" {
			delete(deviceOCRCaches, oldestKey)
		}
	}
	deviceOCRCaches[device] = &ocrCacheEntry{
		imgHash: imgHash, optsKey: key,
		result: cloneOCRResult(result), createdAt: now,
	}
}

func cloneOCRResult(src *OCRResult) *OCRResult {
	if src == nil {
		return emptyOCRResult()
	}
	out := &OCRResult{
		Regions: make([]OCRRegion, 0, len(src.Regions)),
		AllText: src.AllText,
	}
	out.Regions = append(out.Regions, src.Regions...)
	return out
}

func convertGouiaOCRResult(src *ocrWorkerResult, opts OCROptions, imgW, imgH float64) *OCRResult {
	out := emptyOCRResult()
	if src == nil {
		return out
	}

	var textBuilder strings.Builder
	for _, region := range src.Regions {
		text := strings.TrimSpace(region.Text)
		if text == "" || (opts.SearchText != "" && !strings.Contains(text, opts.SearchText)) {
			continue
		}
		cx, cy := region.CenterX, region.CenterY
		if cx == 0 && cy == 0 && region.Box != ([4]int{}) {
			cx = float64(region.Box[0]+region.Box[2]) / 2
			cy = float64(region.Box[1]+region.Box[3]) / 2
		}
		if opts.XYPercentage && imgW > 0 && imgH > 0 {
			cx = math.Round((cx/imgW)*100) / 100
			cy = math.Round((cy/imgH)*100) / 100
		}
		out.Regions = append(out.Regions, OCRRegion{
			Text: text, CenterX: cx, CenterY: cy,
			Accuracy: region.Accuracy, Box: region.Box,
		})
		textBuilder.WriteString(text)
		textBuilder.WriteString(opts.TextPadding)
	}
	if len(out.Regions) == 0 && len(src.Regions) == 0 {
		text := src.AllText
		if text == "" {
			text = src.Text
		}
		if opts.SearchText == "" || strings.Contains(text, opts.SearchText) {
			out.AllText = text
		}
	} else {
		out.AllText = textBuilder.String()
	}
	return out
}

// configureOCRRuntimePaths finds the native Worker and either an unpacked model
// or the v1.3.3 universal model archive. Explicit environment paths take priority.
func configureOCRRuntimePaths() (string, string, error) {
	workerPath := strings.TrimSpace(os.Getenv("GOUIAOCR_WORKER"))
	if workerPath != "" {
		path, err := absoluteExistingFile(workerPath)
		if err != nil {
			return "", "", fmt.Errorf("GOUIAOCR_WORKER 不可用：%s；%w", workerPath, err)
		}
		workerPath = path
	} else {
		workerPath = findOCRWorker()
		if workerPath == "" {
			return "", "", missingOCRWorkerError()
		}
	}
	if err := checkWorkerExecutable(workerPath); err != nil {
		return "", "", err
	}
	if err := os.Setenv("GOUIAOCR_WORKER", workerPath); err != nil {
		return "", "", err
	}

	configPath := strings.TrimSpace(os.Getenv("GOUIAOCR_MODEL_CONFIG"))
	if configPath != "" {
		path, err := absoluteExistingFile(configPath)
		if err != nil {
			return "", "", fmt.Errorf("GOUIAOCR_MODEL_CONFIG 不可用：%w", err)
		}
		configPath = path
	}
	if configPath == "" || !isCompleteOCRModelDir(filepath.Dir(configPath)) {
		archivePath := strings.TrimSpace(os.Getenv("GOUIAOCR_MODEL_ARCHIVE"))
		if archivePath == "" {
			archivePath = filepath.Join(filepath.Dir(workerPath), "gouiaocr-models.tar.gz")
		}
		if _, err := os.Stat(archivePath); err != nil {
			archivePath = findOCRModelArchive()
		}
		if archivePath == "" {
			return "", "", errors.New("找不到 gouiaocr-models.tar.gz 模型包")
		}
		path, err := absoluteExistingFile(archivePath)
		if err != nil {
			return "", "", err
		}
		archivePath = path
		configPath, err = extractOCRModelArchive(archivePath)
		if err != nil {
			return "", "", fmt.Errorf("解压 GouiaOCR 模型失败：%w", err)
		}
		_ = os.Setenv("GOUIAOCR_MODEL_ARCHIVE", archivePath)
	}
	if !isCompleteOCRModelDir(filepath.Dir(configPath)) {
		return "", "", fmt.Errorf("OCR 模型文件不完整：%s", filepath.Dir(configPath))
	}
	if err := os.Setenv("GOUIAOCR_MODEL_CONFIG", configPath); err != nil {
		return "", "", err
	}
	setEnvDefault("GOUIAOCR_THREADS", "1")
	setEnvDefault("GOUIAOCR_WORKERS", "1")
	configureOCRLibraryPath(workerPath)
	return workerPath, configPath, nil
}

func setEnvDefault(key, value string) {
	if strings.TrimSpace(os.Getenv(key)) == "" {
		_ = os.Setenv(key, value)
	}
}

func findOCRWorker() string {
	name := "gouiaocr-ncnn-worker"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	platformDirs := []string{runtime.GOOS + "-" + runtime.GOARCH}
	if runtime.GOOS == "linux" && runtime.GOARCH == "arm" {
		platformDirs = append(platformDirs, "linux-arm32", "linux-armv7")
	}

	for _, root := range ocrSearchRoots() {
		candidates := make([]string, 0, len(platformDirs)+4)
		for _, platformDir := range platformDirs {
			candidates = append(candidates,
				filepath.Join(root, "bin", platformDir, name),
				filepath.Join(root, "bin", "gouiaocr-runtime-"+platformDir, "bin", name),
			)
		}
		candidates = append(candidates,
			filepath.Join(root, "bin", name),
			filepath.Join(root, "bin", "gouiaocr-runtime-"+runtime.GOOS+"-"+runtime.GOARCH, "bin", name),
			filepath.Join(root, "ocr", "bin", name),
			filepath.Join(root, name),
		)
		for _, candidate := range candidates {
			if path, err := absoluteExistingFile(candidate); err == nil {
				return path
			}
		}
	}
	return ""
}

func findOCRModelConfig() string {
	for _, root := range ocrSearchRoots() {
		dirs := []string{
			filepath.Join(root, "models", "ppocrv6-tiny"),
			filepath.Join(root, "ocr", "models", "ppocrv6-tiny"),
		}
		for _, dir := range dirs {
			config := filepath.Join(dir, "config.json")
			if path, err := absoluteExistingFile(config); err == nil && isCompleteOCRModelDir(dir) {
				return path
			}
		}
	}
	return ""
}

func isCompleteOCRModelDir(dir string) bool {
	for _, name := range []string{"config.json", "det.param", "det.bin", "rec.param", "rec.bin", "dict.txt"} {
		st, err := os.Stat(filepath.Join(dir, name))
		if err != nil || st.IsDir() || st.Size() == 0 {
			return false
		}
	}
	return true
}

func findOCRModelArchive() string {
	for _, root := range ocrSearchRoots() {
		candidates := []string{
			filepath.Join(root, "bin", "gouiaocr-models.tar.gz"),
			filepath.Join(root, "bin", "gouiaocr-runtime-"+runtime.GOOS+"-"+runtime.GOARCH, "bin", "gouiaocr-models.tar.gz"),
			filepath.Join(root, "gouiaocr-models.tar.gz"),
			filepath.Join(root, "models", "gouiaocr-models.tar.gz"),
			filepath.Join(root, "ocr", "bin", "gouiaocr-models.tar.gz"),
		}
		for _, candidate := range candidates {
			if path, err := absoluteExistingFile(candidate); err == nil {
				return path
			}
		}
	}
	return ""
}

func ocrSearchRoots() []string {
	seeds := make([]string, 0, 8)
	if root := strings.TrimSpace(os.Getenv("GOUIAOCR_HOME")); root != "" {
		seeds = append(seeds, root)
	}
	if exe, err := os.Executable(); err == nil {
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		exeDir := filepath.Dir(exe)
		seeds = append(seeds, exeDir, filepath.Dir(exeDir))
	}
	if cwd, err := os.Getwd(); err == nil {
		seeds = append(seeds, cwd, filepath.Dir(cwd))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		seeds = append(seeds, filepath.Join(home, "GouiaOCR"), home)
	}

	seen := make(map[string]struct{})
	roots := make([]string, 0, len(seeds)*3)
	add := func(path string) {
		if strings.TrimSpace(path) == "" {
			return
		}
		abs, err := filepath.Abs(path)
		if err != nil {
			abs = filepath.Clean(path)
		}
		abs = filepath.Clean(abs)
		if _, ok := seen[abs]; ok {
			return
		}
		seen[abs] = struct{}{}
		roots = append(roots, abs)
	}
	for _, seed := range seeds {
		add(seed)
		add(filepath.Join(seed, "GouiaOCR"))
		add(filepath.Join(seed, "gouiaocr"))
	}
	return roots
}

func configureOCRLibraryPath(workerPath string) {
	var envKey string
	switch runtime.GOOS {
	case "linux":
		envKey = "LD_LIBRARY_PATH"
	case "darwin":
		envKey = "DYLD_LIBRARY_PATH"
	case "windows":
		envKey = "PATH"
	default:
		return
	}

	dirs := make([]string, 0, 8)
	add := func(path string) {
		if path == "" {
			return
		}
		st, err := os.Stat(path)
		if err != nil || !st.IsDir() {
			return
		}
		abs, err := filepath.Abs(path)
		if err != nil {
			return
		}
		for _, old := range dirs {
			if strings.EqualFold(old, abs) {
				return
			}
		}
		dirs = append(dirs, abs)
	}

	workerDir := filepath.Dir(workerPath)
	add(filepath.Join(workerDir, "lib"))
	add(workerDir)
	for _, root := range ocrSearchRoots() {
		add(filepath.Join(root, "bin", "lib"))
		add(filepath.Join(root, "lib"))
	}
	if len(dirs) == 0 {
		return
	}

	current := strings.TrimSpace(os.Getenv(envKey))
	parts := make([]string, 0, len(dirs)+4)
	parts = append(parts, dirs...)
	if current != "" {
		parts = append(parts, current)
	}
	_ = os.Setenv(envKey, strings.Join(parts, string(os.PathListSeparator)))
}

func absoluteExistingFile(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", errors.New("路径为空")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if st.IsDir() {
		return "", fmt.Errorf("路径是目录，不是文件：%s", abs)
	}
	return abs, nil
}

func checkWorkerExecutable(path string) error {
	st, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("检查 ncnn Worker 失败：%w", err)
	}
	if runtime.GOOS == "windows" {
		return nil
	}
	if st.Mode().Perm()&0o111 == 0 {
		// ZIP extraction, Windows-to-WSL copies and some NAS tools may drop
		// Unix execute bits. Repair them automatically on first startup.
		mode := st.Mode().Perm() | 0o111
		if err := os.Chmod(path, mode); err != nil {
			return fmt.Errorf("GouiaOCR Worker 缺少执行权限，且自动修复失败：%s；%w（请确认文件系统允许 chmod，且目录不是 noexec 挂载）", path, err)
		}
		st, err = os.Stat(path)
		if err != nil {
			return fmt.Errorf("重新检查 GouiaOCR Worker 权限失败：%w", err)
		}
		if st.Mode().Perm()&0o111 == 0 {
			return fmt.Errorf("GouiaOCR Worker 执行权限仍不可用：%s（文件系统可能不支持 chmod）", path)
		}
	}
	return nil
}

func missingOCRWorkerError() error {
	name := "gouiaocr-ncnn-worker"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return fmt.Errorf(
		"没有找到当前平台的 GouiaOCR 原生程序（%s/%s）。请将对应平台的 %s 放入 Gouia/bin/ 或 Gouia/bin/%s-%s/；也可以设置 GOUIAOCR_WORKER 或 GOUIAOCR_HOME。Worker 必须针对当前操作系统和 CPU 架构单独编译",
		runtime.GOOS, runtime.GOARCH, name, runtime.GOOS, runtime.GOARCH,
	)
}

// The worker protocol is implemented here so Gouia has no GouiaOCR Go module dependency.
type ocrWorkerService struct {
	mu     sync.Mutex
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
	closed bool
}

type ocrWorkerRegion struct {
	Text     string  `json:"text"`
	CenterX  float64 `json:"centerX"`
	CenterY  float64 `json:"centerY"`
	Accuracy float64 `json:"accuracy"`
	Box      [4]int  `json:"box"`
}

type ocrWorkerResult struct {
	Text    string            `json:"text"`
	AllText string            `json:"allText"`
	Regions []ocrWorkerRegion `json:"regions"`
	Error   string            `json:"error"`
}

func newOCRWorkerService(workerPath, configPath string) (*ocrWorkerService, error) {
	cmd := exec.Command(workerPath, configPath)
	cmd.Dir = filepath.Dir(configPath)
	cmd.Stderr = io.Discard
	cmd.Env = os.Environ()
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("创建 Worker stdin 失败：%w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("创建 Worker stdout 失败：%w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("启动 Worker 失败：%w", err)
	}
	s := &ocrWorkerService{cmd: cmd, stdin: stdin, stdout: bufio.NewReaderSize(stdout, 64*1024)}
	line, err := s.readLineTimeout(ocrCallTimeout)
	if err != nil {
		_ = s.killLocked()
		return nil, fmt.Errorf("读取 Worker READY 失败：%w", err)
	}
	var ready struct {
		Ready bool   `json:"ready"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(line, &ready); err != nil {
		_ = s.killLocked()
		return nil, fmt.Errorf("Worker READY JSON 无效：%w", err)
	}
	if !ready.Ready {
		_ = s.killLocked()
		if ready.Error == "" {
			ready.Error = "ncnn 模型初始化失败"
		}
		return nil, errors.New(ready.Error)
	}
	return s, nil
}

func (s *ocrWorkerService) RecognizeBytes(ctx context.Context, data []byte) (*ocrWorkerResult, error) {
	if len(data) == 0 {
		return nil, errors.New("OCR 图片数据为空")
	}
	if len(data) > 64<<20 {
		return nil, errors.New("OCR 图片超过 64 MiB Worker 限制")
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("解析 OCR 图片头失败：%w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, errors.New("OCR 图片尺寸无效")
	}
	header, err := json.Marshal(struct {
		Cmd    string `json:"cmd"`
		Size   int    `json:"size"`
		Width  int    `json:"width"`
		Height int    `json:"height"`
		Format string `json:"format"`
	}{"ocr", len(data), cfg.Width, cfg.Height, strings.ToLower(format)})
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.cmd == nil || s.cmd.Process == nil {
		return nil, errors.New("OCR Worker 已关闭")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	watchDone := make(chan struct{})
	watchExited := make(chan struct{})
	go func() {
		defer close(watchExited)
		select {
		case <-ctx.Done():
			_ = s.cmd.Process.Kill()
		case <-watchDone:
		}
	}()
	writeErr := func() error {
		if _, e := s.stdin.Write(append(header, '\n')); e != nil {
			return e
		}
		if _, e := s.stdin.Write(data); e != nil {
			return e
		}
		_, e := s.stdin.Write([]byte{'\n'})
		return e
	}()
	if writeErr != nil {
		close(watchDone)
		<-watchExited
		_ = s.killLocked()
		return nil, fmt.Errorf("发送 OCR 请求失败：%w", writeErr)
	}
	line, readErr := s.readLineContext(ctx, ocrCallTimeout)
	close(watchDone)
	<-watchExited
	if readErr != nil {
		_ = s.killLocked()
		return nil, fmt.Errorf("读取 OCR 结果失败：%w", readErr)
	}
	var result ocrWorkerResult
	if err := json.Unmarshal(line, &result); err != nil {
		_ = s.killLocked()
		return nil, fmt.Errorf("OCR Worker 返回 JSON 无效：%w", err)
	}
	if result.Error != "" {
		return nil, errors.New(result.Error)
	}
	if result.Regions == nil {
		result.Regions = []ocrWorkerRegion{}
	}
	if result.AllText == "" {
		result.AllText = result.Text
	}
	return &result, nil
}

func (s *ocrWorkerService) readLineTimeout(timeout time.Duration) ([]byte, error) {
	type response struct {
		b   []byte
		err error
	}
	ch := make(chan response, 1)
	go func() { b, err := s.stdout.ReadBytes('\n'); ch <- response{b, err} }()
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case r := <-ch:
		return bytes.TrimSpace(r.b), r.err
	case <-t.C:
		if s.cmd != nil && s.cmd.Process != nil {
			_ = s.cmd.Process.Kill()
		}
		return nil, errors.New("Worker 响应超时")
	}
}

func (s *ocrWorkerService) readLineContext(ctx context.Context, timeout time.Duration) ([]byte, error) {
	type response struct {
		b   []byte
		err error
	}
	ch := make(chan response, 1)
	go func() { b, err := s.stdout.ReadBytes('\n'); ch <- response{b, err} }()
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case r := <-ch:
		return bytes.TrimSpace(r.b), r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-t.C:
		return nil, errors.New("Worker 响应超时")
	}
}

func (s *ocrWorkerService) killLocked() error {
	if s == nil || s.closed {
		return nil
	}
	s.closed = true
	if s.stdin != nil {
		_ = s.stdin.Close()
	}
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
		_ = s.cmd.Wait()
	}
	return nil
}

func (s *ocrWorkerService) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	if s.stdin != nil {
		_, _ = io.WriteString(s.stdin, `{"cmd":"quit"}`+"\n")
		_ = s.stdin.Close()
	}
	if s.cmd == nil {
		s.closed = true
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- s.cmd.Wait() }()
	select {
	case err := <-done:
		s.closed = true
		return err
	case <-time.After(3 * time.Second):
		if s.cmd.Process != nil {
			_ = s.cmd.Process.Kill()
		}
		<-done
		s.closed = true
		return nil
	}
}

func extractOCRModelArchive(archivePath string) (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	target := filepath.Join(cache, "gouiaocr", "ppocrv6-tiny")
	config := filepath.Join(target, "config.json")
	if isCompleteOCRModelDir(target) {
		return config, nil
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		return "", err
	}
	f, err := os.Open(archivePath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return "", err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	root, err := filepath.Abs(target)
	if err != nil {
		return "", err
	}
	for {
		h, e := tr.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			return "", e
		}
		name := filepath.Clean(filepath.FromSlash(h.Name))
		if name == "." || filepath.IsAbs(name) || name == ".." || strings.HasPrefix(name, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("模型归档包含非法路径：%s", h.Name)
		}
		dst := filepath.Join(root, name)
		rel, e := filepath.Rel(root, dst)
		if e != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("模型路径越界：%s", h.Name)
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if e := os.MkdirAll(dst, 0o755); e != nil {
				return "", e
			}
		case tar.TypeReg, tar.TypeRegA:
			if e := os.MkdirAll(filepath.Dir(dst), 0o755); e != nil {
				return "", e
			}
			out, e := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
			if e != nil {
				return "", e
			}
			_, copyErr := io.Copy(out, io.LimitReader(tr, h.Size))
			closeErr := out.Close()
			if copyErr != nil {
				return "", copyErr
			}
			if closeErr != nil {
				return "", closeErr
			}
		}
	}
	if !isCompleteOCRModelDir(target) {
		return "", fmt.Errorf("模型归档解压后文件不完整：%s", target)
	}
	return config, nil
}

// logOCRInitFailure prints only a changed, actionable initialization error.
// Native ncnn compatibility suggestions are captured by GouiaOCR v1.3.2 and
// are not printed during normal operation.
func logOCRInitFailure(err error) {
	if err == nil {
		return
	}
	message := err.Error()
	ocrInitWarningMu.Lock()
	defer ocrInitWarningMu.Unlock()
	if message == ocrInitWarning {
		return
	}
	ocrInitWarning = message
	log.Printf("[GouiaOCR] OCR 初始化失败：%s", message)
}

func clearOCRInitWarning() {
	ocrInitWarningMu.Lock()
	ocrInitWarning = ""
	ocrInitWarningMu.Unlock()
}

// binarizeImage is retained for compatibility with existing callers that
// explicitly set BinarizeNum. The normal path does not decode/re-encode images.
func binarizeImage(imgData []byte, threshold uint8) ([]byte, error) {
	src, _, err := image.Decode(bytes.NewReader(imgData))
	if err != nil {
		return nil, err
	}
	bounds := src.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 {
		return nil, errors.New("图片尺寸无效")
	}

	dst := image.NewGray(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		dstRow := dst.Pix[y*dst.Stride : y*dst.Stride+w]
		for x := 0; x < w; x++ {
			gray := color.GrayModel.Convert(src.At(bounds.Min.X+x, bounds.Min.Y+y)).(color.Gray).Y
			if gray > threshold {
				dstRow[x] = 255
			} else {
				dstRow[x] = 0
			}
		}
	}

	var buf bytes.Buffer
	buf.Grow(w * h / 2)
	if err := png.Encode(&buf, dst); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// BinarizeImage exposes the legacy preprocessing helper.
func BinarizeImage(imgData []byte, threshold uint8) ([]byte, error) {
	return binarizeImage(imgData, threshold)
}
