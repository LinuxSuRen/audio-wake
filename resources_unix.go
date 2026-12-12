//go:build linux || darwin

package main

import (
	"path/filepath"
	"strings"
	"syscall"
)

func diskFreeBytes(dir string) (uint64, bool) {
	if strings.TrimSpace(dir) == "" {
		dir = "."
	}
	dir = filepath.Clean(dir)
	for {
		var stat syscall.Statfs_t
		if err := syscall.Statfs(dir, &stat); err == nil {
			return uint64(stat.Bavail) * uint64(stat.Bsize), true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return 0, false
		}
		dir = parent
	}
}
