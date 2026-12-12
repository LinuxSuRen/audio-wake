//go:build linux

package main

import (
	"os"
	"strconv"
	"strings"
)

func probeModelResources(dir string) modelResources {
	var res modelResources
	if available, ok := linuxMemoryAvailable(); ok {
		res.MemoryAvailable = available
		res.MemoryKnown = true
	}
	if free, ok := diskFreeBytes(dir); ok {
		res.DiskFree = free
		res.DiskKnown = true
	}
	return res
}

func linuxMemoryAvailable() (uint64, bool) {
	raw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, false
	}
	var available uint64
	var known bool
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(line, "MemAvailable:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		kb, err := strconv.ParseUint(fields[1], 10, 64)
		if err == nil {
			available, known = kb*1024, true
		}
		break
	}
	if cgroup, ok := cgroupMemoryAvailable(); ok && (!known || cgroup < available) {
		available, known = cgroup, true
	}
	return available, known
}

func cgroupMemoryAvailable() (uint64, bool) {
	// cgroup v2
	if maxRaw, err := os.ReadFile("/sys/fs/cgroup/memory.max"); err == nil {
		maxText := strings.TrimSpace(string(maxRaw))
		if maxText != "" && maxText != "max" {
			limit, limitErr := strconv.ParseUint(maxText, 10, 64)
			current, currentErr := readUintFile("/sys/fs/cgroup/memory.current")
			if limitErr == nil && currentErr == nil && limit > current {
				return limit - current, true
			}
		}
	}
	// cgroup v1
	limit, limitErr := readUintFile("/sys/fs/cgroup/memory/memory.limit_in_bytes")
	current, currentErr := readUintFile("/sys/fs/cgroup/memory/memory.usage_in_bytes")
	if limitErr == nil && currentErr == nil && limit < 1<<60 && limit > current {
		return limit - current, true
	}
	return 0, false
}

func readUintFile(path string) (uint64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
}
