package libs

import (
	"fmt"
	"strings"
	"sync/atomic"
)

type ImageEngine string

const (
	ImageEngineLocal   ImageEngine = "local"
	ImageEngineAndroid ImageEngine = "android"
)

var configuredImageEngine atomic.Value

func init() {
	configuredImageEngine.Store(ImageEngineLocal)
}

// ConfigureImageEngine 设置全局找图引擎。
// 应在程序启动时调用一次。
func ConfigureImageEngine(engine string) error {
	engine = strings.ToLower(strings.TrimSpace(engine))

	switch ImageEngine(engine) {
	case "", ImageEngineLocal:
		configuredImageEngine.Store(ImageEngineLocal)
	case ImageEngineAndroid:
		configuredImageEngine.Store(ImageEngineAndroid)
	default:
		return fmt.Errorf(
			"unsupported image engine %q: use local or android",
			engine,
		)
	}

	return nil
}

// CurrentImageEngine 获取当前引擎配置。
func CurrentImageEngine() ImageEngine {
	return configuredImageEngine.Load().(ImageEngine)
}
