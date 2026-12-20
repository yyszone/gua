package libs

import "errors"

// FindImageWithEngine 根据 Gua 全局配置选择找图引擎。
// local 模式直接调用原生 FindImage，不改变原生算法。
func (d *Device) FindImageWithEngine(
	targetNames interface{},
	threshold float64,
	usePerc bool,
	maxRetry ...int,
) (float64, float64, int, string, float64, error) {
	if d == nil {
		return -1, -1, -1, "", 0, errors.New("device is nil")
	}

	switch CurrentImageEngine() {
	case ImageEngineLocal:
		x, y, index, path, score := d.FindImage(
			targetNames,
			threshold,
			usePerc,
			maxRetry...,
		)
		return x, y, index, path, score, nil

	case ImageEngineAndroid:
		return d.FindImageAndroid(
			targetNames,
			threshold,
			usePerc,
			maxRetry...,
		)

	default:
		return -1, -1, -1, "", 0, errors.New("unknown image engine")
	}
}

// FindImageMultiWithEngine 根据配置选择多目标找图引擎。
func (d *Device) FindImageMultiWithEngine(
	targetName string,
	threshold float64,
	usePerc bool,
	maxResults int,
	maxRetry ...int,
) ([]MatchPoint, error) {
	if d == nil {
		return nil, errors.New("device is nil")
	}

	switch CurrentImageEngine() {
	case ImageEngineLocal:
		return d.FindImageMulti(
			targetName,
			threshold,
			usePerc,
			maxResults,
			maxRetry...,
		)

	case ImageEngineAndroid:
		return d.FindImageMultiAndroid(
			targetName,
			threshold,
			usePerc,
			maxResults,
			maxRetry...,
		)

	default:
		return nil, errors.New("unknown image engine")
	}
}
