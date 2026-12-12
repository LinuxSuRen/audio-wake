//go:build darwin

package main

import (
	"os/exec"
	"strconv"
	"strings"
)

func probeModelResources(dir string) modelResources {
	var res modelResources
	if available, ok := darwinMemoryAvailable(); ok {
		res.MemoryAvailable = available
		res.MemoryKnown = true
	}
	if free, ok := diskFreeBytes(dir); ok {
		res.DiskFree = free
		res.DiskKnown = true
	}
	return res
}

// darwinMemoryAvailable 用 vm_stat 估算可回收内存。无法解析时返回 unknown，
// 不因此拦截模型加载。
func darwinMemoryAvailable() (uint64, bool) {
	out, err := exec.Command("/usr/bin/vm_stat").Output()
	if err != nil {
		return 0, false
	}
	pageSize := uint64(0)
	pages := make(map[string]uint64)
	for _, line := range strings.Split(string(out), "\n") {
		if idx := strings.Index(line, "page size of "); idx >= 0 {
			rest := line[idx+len("page size of "):]
			if fields := strings.Fields(rest); len(fields) > 0 {
				if value, err := strconv.ParseUint(fields[0], 10, 64); err == nil {
					pageSize = value
				}
			}
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok || !strings.HasPrefix(key, "Pages ") {
			continue
		}
		value = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(value), "."))
		if n, err := strconv.ParseUint(value, 10, 64); err == nil {
			pages[strings.TrimSpace(key)] = n
		}
	}
	if pageSize == 0 {
		return 0, false
	}
	availablePages := pages["Pages free"] + pages["Pages inactive"] +
		pages["Pages speculative"] + pages["Pages purgeable"]
	if availablePages == 0 {
		return 0, false
	}
	return availablePages * pageSize, true
}
