//go:build !windows

package main

import (
	"fmt"
	"os"
	"syscall"
)

func lockMemoryFile(path string) (func(), error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("打开记忆锁失败: %w", err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
		file.Close()
		return nil, fmt.Errorf("锁定记忆失败: %w", err)
	}
	return func() { file.Close() }, nil
}
