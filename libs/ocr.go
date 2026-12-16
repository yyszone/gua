// Package libs provides the Gouia Device OCR compatibility API backed by
// github.com/yyszone/gouiaocr's persistent ncnn worker.
//
// Replace the old libs/tesseract_ocr.go with this file. Do not keep both files,
// because OCROptions, OCRResult, OCRRegion and Device.OCR would be declared twice.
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
	"math"
	"strings"
	"sync"
	"time"

	"github.com/yyszone/gouiaocr/adapter"
	gouiaocr "github.com/yyszone/gouiaocr/ocr"
)

const (
	ocrCacheTTL       = 3 * time.Second
	ocrCallTimeout    = 30 * time.Second
	ocrDefaultHGap    = 30
	ocrDefaultVGap    = 10
	ocrMaxCacheDevice = 512
)

// OCROptions keeps the legacy Gouia/Tesseract call signature. PSM and Config
// remain for source compatibility; the ncnn model controls its own layout and
// inference settings, so those two Tesseract-specific options are not applied.
type OCROptions struct {
	ImageBytes  []byte
	Lang        string
	PSM         int
	Config      string
	SearchText  string
	BinarizeNum int
	// Retained for source compatibility. ncnn returns line-level boxes rather
	// than Tesseract word boxes, so these legacy TSV grouping thresholds are
	// not applied by the ncnn backend.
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
	// One persistent GouiaOCR service is shared by all Device instances.
	ocrService       *adapter.Service
	ocrServiceMu     sync.Mutex
	ocrServiceLifeMu sync.RWMutex

	// Local fallback lock. If DistLockHook is installed by Gouia, that hook is
	// used instead so multiple processes can coordinate OCR access.
	ocrMutex sync.Mutex

	// Cache is isolated by Device serial. Each device retains at most one result.
	deviceOCRCaches   = make(map[string]*ocrCacheEntry)
	deviceOCRCachesMu sync.RWMutex

	// DistLockHook optionally injects Gouia's distributed lock. The callback
	// should return an unlock function and must not import this package.
	DistLockHook func(serial string, timeout time.Duration) (unlock func(), err error)
)

// InitGouiaOCR initializes the ncnn worker once. Call it during Gouia startup.
// Device.OCR also initializes lazily, so explicit initialization is optional.
func InitGouiaOCR() error {
	ocrServiceLifeMu.Lock()
	defer ocrServiceLifeMu.Unlock()
	return initGouiaOCRLocked()
}

func initGouiaOCRLocked() error {
	ocrServiceMu.Lock()
	defer ocrServiceMu.Unlock()
	if ocrService != nil {
		return nil
	}
	service, err := adapter.New()
	if err != nil {
		return fmt.Errorf("初始化 GouiaOCR ncnn 引擎失败: %w", err)
	}
	ocrService = service
	return nil
}

// CloseGouiaOCR shuts down the persistent worker. Call once when Gouia exits,
// after OCR-using goroutines have stopped. The next OCR call can initialize it
// again if the application intentionally restarts the service.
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

func getGouiaOCRLocked() (*adapter.Service, error) {
	ocrServiceMu.Lock()
	defer ocrServiceMu.Unlock()
	if ocrService != nil {
		return ocrService, nil
	}
	service, err := adapter.New()
	if err != nil {
		return nil, fmt.Errorf("初始化 GouiaOCR ncnn 引擎失败: %w", err)
	}
	ocrService = service
	return service, nil
}

// OCR recognizes the provided image, or takes a fresh device screenshot when
// ImageBytes is empty. The public signature is compatible with the old
// libs.Device.OCR(OCROptions) method used throughout Gouia.
func (d *Device) OCR(opts OCROptions) (result *OCRResult, retErr error) {
	// 兼容旧版调用：即使 OCR 失败，第一个返回值也不能为 nil。
	// 旧代码即使忽略 err，也不会因为访问 ocrRes.AllText 而发生空指针。
	defer func() {
		if result == nil {
			result = &OCRResult{
				Regions: make([]OCRRegion, 0),
			}
		}
	}()
	if d == nil {
		return nil, errors.New("OCR: Device 为空")
	}

	if opts.Lang == "" {
		opts.Lang = "chi_sim" // compatibility only; model language is fixed by dict.txt
	}
	if opts.PSM == 0 {
		opts.PSM = 3 // compatibility only; ncnn detector does not use Tesseract PSM
	}
	if opts.HorizontalGapThreshold <= 0 {
		opts.HorizontalGapThreshold = ocrDefaultHGap
	}
	if opts.VerticalGapThreshold <= 0 {
		opts.VerticalGapThreshold = ocrDefaultVGap
	}

	// Use caller-supplied screenshot bytes first; otherwise capture the device.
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

	// The cache key includes all options that can affect this compatibility
	// layer. PSM/Config/gap fields are retained in the key for old callers.
	cacheDeviceKey := d.serial
	if cacheDeviceKey == "" {
		cacheDeviceKey = fmt.Sprintf("device:%p", d)
	}
	imgHash := hashImgData(imgData)
	optionKey := optsKey(opts)
	if cached := getCachedOCR(cacheDeviceKey, imgHash, optionKey); cached != nil {
		return cached, nil
	}

	// Optional legacy preprocessing. It is off by default and only allocates
	// a second image when BinarizeNum is explicitly supplied.
	processedData := imgData
	if opts.BinarizeNum > 0 && opts.BinarizeNum <= 255 {
		var err error
		processedData, err = binarizeImage(imgData, uint8(opts.BinarizeNum))
		if err != nil {
			return nil, fmt.Errorf("图片二值化失败: %w", err)
		}
	}

	// Read dimensions cheaply for XYPercentage. ncnn returns boxes mapped back
	// to original-image pixel coordinates.
	cfg, _, err := image.DecodeConfig(bytes.NewReader(processedData))
	if err != nil {
		return nil, fmt.Errorf("解析 OCR 图片尺寸失败: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, errors.New("解析 OCR 图片尺寸失败: 图片宽高无效")
	}

	// Preserve the old optional distributed lock hook. Otherwise serialize
	// local OCR calls; the shared adapter itself also protects its worker pipe.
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

	// Hold the lifecycle read lock during the call so CloseGouiaOCR cannot stop
	// the worker while a Device.OCR request is in flight.
	ocrServiceLifeMu.RLock()
	service, err := getGouiaOCRLocked()
	if err != nil {
		ocrServiceLifeMu.RUnlock()
		return nil, err
	}
	nativeResult, inferErr := service.RecognizeBytes(ctx, processedData)
	ocrServiceLifeMu.RUnlock()
	if inferErr != nil {
		return nil, fmt.Errorf("GouiaOCR ncnn 识别失败: %w", inferErr)
	}

	result = convertGouiaOCRResult(nativeResult, opts, float64(cfg.Width), float64(cfg.Height))
	putCachedOCR(cacheDeviceKey, imgHash, optionKey, result)
	return cloneOCRResult(result), nil
}

// InvalidateOCRCache clears the cached result for this device.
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

// OCRText is a convenience method for callers that only need the joined text.
func (d *Device) OCRText(opts OCROptions) (string, error) {
	result, err := d.OCR(opts)
	if err != nil {
		return "", err
	}
	return result.AllText, nil
}

func hashImgData(data []byte) uint64 {
	h := fnv.New64a()
	_, _ = h.Write(data)
	return h.Sum64()
}

func optsKey(o OCROptions) string {
	return fmt.Sprintf("%s|%d|%s|%d|%d|%d|%t|%s|%s",
		o.Lang, o.PSM, o.SearchText,
		o.BinarizeNum, o.HorizontalGapThreshold, o.VerticalGapThreshold,
		o.XYPercentage, o.TextPadding, o.Config)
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
	// Opportunistically remove expired entries so serials from disconnected
	// devices do not accumulate forever.
	for serial, entry := range deviceOCRCaches {
		if now.Sub(entry.createdAt) >= ocrCacheTTL {
			delete(deviceOCRCaches, serial)
		}
	}
	if len(deviceOCRCaches) >= ocrMaxCacheDevice {
		// Cache is intentionally tiny; drop the oldest entry.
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
	deviceOCRCachesMu.Unlock()
}

func cloneOCRResult(src *OCRResult) *OCRResult {
	if src == nil {
		return &OCRResult{}
	}
	out := &OCRResult{AllText: src.AllText}
	if len(src.Regions) > 0 {
		out.Regions = append([]OCRRegion(nil), src.Regions...)
	}
	return out
}

func convertGouiaOCRResult(src gouiaocr.Result, opts OCROptions, imgW, imgH float64) *OCRResult {
	out := &OCRResult{Regions: make([]OCRRegion, 0, len(src.Regions))}

	regions := src.Regions
	if len(regions) == 0 && len(src.Lines) > 0 {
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

	// When the worker returns only a plain text result (no regions), retain it
	// for callers that only consume AllText. SearchText is applied to that text.
	if len(out.Regions) == 0 && len(regions) == 0 && src.AllText != "" {
		if opts.SearchText == "" || strings.Contains(src.AllText, opts.SearchText) {
			out.AllText = src.AllText
		}
	} else {
		out.AllText = textBuilder.String()
	}
	return out
}

// binarizeImage is retained for compatibility with existing Gouia callers
// that explicitly set BinarizeNum. The default path does not decode/re-encode.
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
