package main

// modelResources 是模型加载前的资源快照。Known 为 false 表示当前平台无法
// 可靠探测，此时不拦截，避免误伤不支持的平台。
type modelResources struct {
	MemoryAvailable uint64
	MemoryKnown     bool
	DiskFree        uint64
	DiskKnown       bool
}
