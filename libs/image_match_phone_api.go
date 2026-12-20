package libs

import (
	"errors"
	"fmt"
	"strings"
)

// FindImageAndroid 使用 Android Vision 在当前设备屏幕中查找模板。
// 返回值与原生 FindImage 一致，额外返回 error 供调用方诊断。
func (d *Device) FindImageAndroid(
	targetNames interface{},
	threshold float64,
	usePerc bool,
	maxRetry ...int,
) (float64, float64, int, string, float64, error) {
	if d == nil {
		return -1, -1, -1, "", 0, errors.New("device is nil")
	}

	if err := imageMatchValidateOptions(ImageMatchOptions{
		Threshold: threshold,
	}); err != nil {
		return -1, -1, -1, "", 0, err
	}

	names, err := imageMatchNormalizeNames(targetNames)
	if err != nil {
		return -1, -1, -1, "", 0, err
	}

	retries := 30
	if len(maxRetry) > 0 && maxRetry[0] > 0 {
		retries = maxRetry[0]
	}

	return d.findImageAndroid(names, threshold, usePerc, retries)
}

// FindImageMultiAndroid 使用 Android Vision 查找同一模板的多个位置。
func (d *Device) FindImageMultiAndroid(
	targetName string,
	threshold float64,
	usePerc bool,
	maxResults int,
	maxRetry ...int,
) ([]MatchPoint, error) {
	if d == nil {
		return nil, errors.New("device is nil")
	}

	targetName = strings.TrimSpace(targetName)
	if targetName == "" {
		return nil, errors.New("targetName 不能为空")
	}

	if err := imageMatchValidateOptions(ImageMatchOptions{
		Threshold: threshold,
	}); err != nil {
		return nil, err
	}

	retries := 1
	if len(maxRetry) > 0 && maxRetry[0] > 0 {
		retries = maxRetry[0]
	}

	points, err := d.findImageMultiAndroid(
		targetName,
		threshold,
		usePerc,
		maxResults,
		retries,
	)
	if err != nil {
		return nil, fmt.Errorf("Android Vision FindImageMulti: %w", err)
	}

	return points, nil
}
