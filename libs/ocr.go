// Package libs provides Gouia's Device.OCR compatibility API backed by
// github.com/yyszone/gouiaocr's persistent ncnn worker.
//
// Keep this file instead of the old tesseract_ocr.go. Do not keep both files,
// because they declare the same OCR API and cache symbols.
package libs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"image"
	"image/color"
	_ "image/jpeg"
	"image/png"
	"log"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/yyszone/gouiaocr/adapter"
	gouiaocr "github.com/yyszone/gouiaocr/ocr"
)

const (
	ocrCacheTTL       = 3 * time.Second
	ocrCallTimeout    = 30 * time.Second
	ocrDefaultHGap    = 30 // retained for source compatibility
	ocrDefaultVGap    = 10 // retained for source compatibility
	ocrMaxCacheDevice = 512
)

// OCROptions keeps the old Gouia/Tesseract call signature so existing tasks
// do not need to be rewritten. PSM, Config, Lang and the gap thresholds are
// compatibility fields; the PP-OCR model/config determines recognition.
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

type ocrCacheEntry struct {
	imgHash   uint64
	optsKey   string
	result    *OCRResult
	createdAt time.Time
}

var (
	// One long-lived service/worker is shared by all Device instances.
	ocrService       *adapter.Service
	ocrServiceMu     sync.Mutex
	ocrServiceLifeMu sync.RWMutex

	// Local serialization fallback. DistLockHook can coordinate separate
	// Gouia processes when the application installs it at startup.
	ocrMutex sync.Mutex

	deviceOCRCaches   = make(map[string]*ocrCacheEntry)
	deviceOCRCachesMu sync.RWMutex

	// DistLockHook is optional. Configure it once during application startup.
	DistLockHook func(serial string, timeout time.Duration) (unlock func(), err error)

	ocrInitWarningMu sync.Mutex
	ocrInitWarning   string
)

// InitGouiaOCR initializes the native worker once. It is optional because
// Device.OCR initializes lazily on the first call.
func InitGouiaOCR() error {
	ocrServiceLifeMu.Lock()
	defer ocrServiceLifeMu.Unlock()

	if err := initGouiaOCRLocked(); err != nil {
		logOCRInitFailure(err)
		return err
	}
	clearOCRInitWarning()
	return nil
}

func initGouiaOCRLocked() error {
	ocrServiceMu.Lock()
	defer ocrServiceMu.Unlock()
	if ocrService != nil {
		return nil
	}

	if err := configureOCRRuntimePaths(); err != nil {
		return err
	}
	service, err := adapter.New()
	if err != nil {
		return fmt.Errorf("初始化 GouiaOCR 失败：%w", err)
	}
	ocrService = service
	return nil
}

// CloseGouiaOCR stops the persistent worker. Call it once after all OCR
// goroutines have stopped, normally during application shutdown.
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

// getGouiaOCRLocked returns the shared service. The caller holds
// ocrServiceLifeMu.RLock or ocrServiceLifeMu.Lock.
func getGouiaOCRLocked() (*adapter.Service, error) {
	ocrServiceMu.Lock()
	defer ocrServiceMu.Unlock()
	if ocrService != nil {
		return ocrService, nil
	}

	if err := configureOCRRuntimePaths(); err != nil {
		return nil, err
	}
	service, err := adapter.New()
	if err != nil {
		return nil, fmt.Errorf("初始化 GouiaOCR 失败：%w", err)
	}
	ocrService = service
	return service, nil
}

// OCR recognizes ImageBytes, or captures a fresh device screenshot when
// ImageBytes is empty. Compatibility guarantee: the first return value is
// never nil, including on errors. Old callers that ignore err therefore get
// an empty result rather than a nil-pointer panic.
func (d *Device) OCR(opts OCROptions) (result *OCRResult, retErr error) {
	result = emptyOCRResult()
	defer func() {
		if result == nil {
			result = emptyOCRResult()
		}
	}()

	if d == nil {
		return nil, errors.New("OCR: Device 为空")
	}

	// These fields are retained for compatibility with old Tesseract callers.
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
		var err error
		imgData, err = d.Screenshot()
		if err != nil {
			return nil, fmt.Errorf("获取设备截图失败: %w", err)
		}
	}
	if len(imgData) == 0 {
		return nil, errors.New("OCR: 图片数据为空")
	}

	cacheDeviceKey := d.serial
	if cacheDeviceKey == "" {
		cacheDeviceKey = fmt.Sprintf("device:%p", d)
	}
	imgHash := hashImgData(imgData)
	optionKey := optsKey(opts)
	if cached := getCachedOCR(cacheDeviceKey, imgHash, optionKey); cached != nil {
		return cached, nil
	}

	// Legacy optional preprocessing. The normal path does not decode/re-encode
	// the image, which avoids unnecessary memory and CPU overhead.
	processedData := imgData
	if opts.BinarizeNum > 0 && opts.BinarizeNum <= 255 {
		var err error
		processedData, err = binarizeImage(imgData, uint8(opts.BinarizeNum))
		if err != nil {
			return nil, fmt.Errorf("图片二值化失败: %w", err)
		}
	}

	cfg, _, err := image.DecodeConfig(bytes.NewReader(processedData))
	if err != nil {
		return nil, fmt.Errorf("解析 OCR 图片尺寸失败: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, errors.New("解析 OCR 图片尺寸失败: 图片宽高无效")
	}

	unlock := func() {}
	if DistLockHook != nil {
		var lockErr error
		unlock, lockErr = DistLockHook(d.serial, ocrCallTimeout)
		if lockErr != nil {
			return nil, fmt.Errorf("等待全局 OCR 锁失败: %w", lockErr)
		}
		if unlock == nil {
			unlock = func() {}
		}
	} else {
		ocrMutex.Lock()
		unlock = ocrMutex.Unlock
	}
	defer unlock()

	ctx, cancel := context.WithTimeout(context.Background(), ocrCallTimeout)
	defer cancel()

	// Keep the worker alive for the whole request; CloseGouiaOCR takes the
	// exclusive lifecycle lock and therefore waits for in-flight OCR calls.
	ocrServiceLifeMu.RLock()
	service, err := getGouiaOCRLocked()
	if err != nil {
		ocrServiceLifeMu.RUnlock()
		logOCRInitFailure(err)
		return nil, err
	}
	nativeResult, inferErr := service.RecognizeBytes(ctx, processedData)
	ocrServiceLifeMu.RUnlock()
	if inferErr != nil {
		return nil, fmt.Errorf("GouiaOCR ncnn 识别失败: %w", inferErr)
	}

	clearOCRInitWarning()
	result = convertGouiaOCRResult(nativeResult, opts, float64(cfg.Width), float64(cfg.Height))
	putCachedOCR(cacheDeviceKey, imgHash, optionKey, result)
	return cloneOCRResult(result), nil
}

// OCRText is a convenience method for callers that only need plain text.
func (d *Device) OCRText(opts OCROptions) (string, error) {
	result, err := d.OCR(opts)
	if err != nil {
		return "", err
	}
	if result == nil {
		return "", nil
	}
	return result.AllText, nil
}

// InvalidateOCRCache removes the cached result for this device.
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

// Only options that actually affect this adapter are included. PSM, Config,
// Lang and word-gap values are Tesseract compatibility fields and are ignored
// by PP-OCRv6, so they should not force unnecessary cache misses.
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
	if len(deviceOCRCaches) >= ocrMaxCacheDevice {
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

func convertGouiaOCRResult(src gouiaocr.Result, opts OCROptions, imgW, imgH float64) *OCRResult {
	out := emptyOCRResult()
	regions := src.Regions
	if len(regions) == 0 && len(src.Lines) > 0 {
		regions = make([]gouiaocr.Region, 0, len(src.Lines))
		for _, line := range src.Lines {
			regions = append(regions, gouiaocr.Region{
				Text:     line.Text,
				CenterX:  float64(line.Box[0]+line.Box[2]) / 2,
				CenterY:  float64(line.Box[1]+line.Box[3]) / 2,
				Accuracy: float64(line.Confidence),
				Box:      line.Box,
			})
		}
	}

	var textBuilder strings.Builder
	for _, region := range regions {
		text := strings.TrimSpace(region.Text)
		if text == "" {
			continue
		}
		if opts.SearchText != "" && !strings.Contains(text, opts.SearchText) {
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
			Accuracy: float64(region.Accuracy), Box: region.Box,
		})
		textBuilder.WriteString(text)
		textBuilder.WriteString(opts.TextPadding)
	}

	if len(out.Regions) == 0 && len(regions) == 0 && src.AllText != "" {
		if opts.SearchText == "" || strings.Contains(src.AllText, opts.SearchText) {
			out.AllText = src.AllText
		}
	} else {
		out.AllText = textBuilder.String()
	}
	return out
}

// configureOCRRuntimePaths automatically locates a matching native worker
// and the architecture-independent model assets. Explicit environment paths
// always take precedence.
func configureOCRRuntimePaths() error {
	workerEnv := strings.TrimSpace(os.Getenv("GOUIAOCR_WORKER"))
	modelEnv := strings.TrimSpace(os.Getenv("GOUIAOCR_MODEL_CONFIG"))

	if workerEnv != "" {
		path, err := absoluteExistingFile(workerEnv)
		if err != nil {
			return fmt.Errorf("GOUIAOCR_WORKER 指定的 Worker 不存在或不可用：%s；%w", workerEnv, err)
		}
		if err := checkWorkerExecutable(path); err != nil {
			return err
		}
		if err := os.Setenv("GOUIAOCR_WORKER", path); err != nil {
			return err
		}
	} else {
		workerPath := findOCRWorker()
		if workerPath == "" {
			return missingOCRWorkerError()
		}
		if err := checkWorkerExecutable(workerPath); err != nil {
			return err
		}
		if err := os.Setenv("GOUIAOCR_WORKER", workerPath); err != nil {
			return err
		}
	}

	if modelEnv != "" {
		path, err := absoluteExistingFile(modelEnv)
		if err != nil {
			return fmt.Errorf("GOUIAOCR_MODEL_CONFIG 指定的模型配置不存在：%s；%w", modelEnv, err)
		}
		if err := os.Setenv("GOUIAOCR_MODEL_CONFIG", path); err != nil {
			return err
		}
	} else {
		modelPath := findOCRModelConfig()
		if modelPath == "" {
			return errors.New("找到了 GouiaOCR Worker，但没有找到模型配置 models/ppocrv6-tiny/config.json。请在 GouiaOCR 目录执行 make models，或设置 GOUIAOCR_MODEL_CONFIG 指向 config.json")
		}
		if err := os.Setenv("GOUIAOCR_MODEL_CONFIG", modelPath); err != nil {
			return err
		}
	}
	return nil
}

func findOCRWorker() string {
	name := "gouiaocr-ncnn-worker"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	for _, root := range ocrSearchRoots() {
		candidates := []string{
			filepath.Join(root, "bin", runtime.GOOS+"-"+runtime.GOARCH, name),
			filepath.Join(root, "bin", name),
			filepath.Join(root, "ocr", "bin", name),
			filepath.Join(root, name),
		}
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
		candidates := []string{
			filepath.Join(root, "models", "ppocrv6-tiny", "config.json"),
			filepath.Join(root, "ocr", "models", "ppocrv6-tiny", "config.json"),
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
	if runtime.GOOS != "windows" && st.Mode().Perm()&0111 == 0 {
		return fmt.Errorf("GouiaOCR Worker 没有执行权限：%s；请执行 chmod +x %q", path, path)
	}
	return nil
}

func missingOCRWorkerError() error {
	name := "gouiaocr-ncnn-worker"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return fmt.Errorf(
		"没有找到当前平台的 GouiaOCR 原生程序（%s/%s）。\n"+
			"请在 GouiaOCR 源码目录执行：\n"+
			"  make models\n"+
			"  GOUIAOCR_JOBS=2 make native\n"+
			"然后将 bin/%s 放入 Gouia/bin/，或设置 GOUIAOCR_HOME 指向 GouiaOCR 目录。\n"+
			"注意：Worker 必须与当前运行平台一致，不能用 Windows/Linux、32/64 位之间的 Worker 混用。",
		runtime.GOOS, runtime.GOARCH, name,
	)
}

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
// explicitly set BinarizeNum. The default OCR path does not use it.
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

// BinarizeImage exposes the legacy preprocessing helper for callers/tests.
func BinarizeImage(imgData []byte, threshold uint8) ([]byte, error) {
	return binarizeImage(imgData, threshold)
}
