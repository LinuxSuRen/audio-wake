//go:build !linux && !darwin

package main

// 其他平台暂不做资源拦截；下载与加载仍会按原有错误路径报告失败。
func probeModelResources(string) modelResources {
	return modelResources{}
}
