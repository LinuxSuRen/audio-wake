package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// maxCommandOutput 限制单次命令写入内存的输出量，避免死循环命令耗尽内存。
const maxCommandOutput = 64 * 1024

// runRuleCommand 直接执行规则里的本地命令，不经过 shell。
// 命令只能由关键词规则触发；大模型解析路径不会调用这个函数。
func runRuleCommand(ctx context.Context, match ruleMatch) (string, error) {
	command := strings.TrimSpace(match.Command)
	if command == "" {
		return "", errors.New("命令为空")
	}

	timeout := time.Duration(match.Rule.TimeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = defaultCommandTimeoutMS * time.Millisecond
	}
	if timeout > maxCommandTimeoutMS*time.Millisecond {
		timeout = maxCommandTimeoutMS * time.Millisecond
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, command, match.CommandArgs...)
	if dir := strings.TrimSpace(match.Rule.Dir); dir != "" {
		cmd.Dir = dir
	}
	sink := &limitedCommandOutput{limit: maxCommandOutput}
	cmd.Stdout = sink
	cmd.Stderr = sink

	err := cmd.Run()
	out := strings.TrimSpace(strings.ToValidUTF8(sink.String(), ""))
	if sink.truncated {
		out += "\n…（输出已截断）"
	}

	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return out, fmt.Errorf("命令超时（%s）", timeout)
	}
	if err != nil {
		if out != "" {
			return out, fmt.Errorf("%s: %s", err, clipText(out, 300))
		}
		return out, err
	}
	if out == "" {
		out = "（没有输出）"
	}
	return clipText(out, 4000), nil
}

// formatRuleCommand 只用于界面和日志展示，不参与实际执行。
func formatRuleCommand(command string, args []string) string {
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, command)
	for _, arg := range args {
		if arg == "" || strings.ContainsAny(arg, " \t\"'") {
			parts = append(parts, fmt.Sprintf("%q", arg))
			continue
		}
		parts = append(parts, arg)
	}
	return strings.Join(parts, " ")
}

// limitedCommandOutput 只保留前 limit 字节，后续写入直接丢弃但继续报告成功，
// 这样命令不会因为额度用尽而收到写错误。
type limitedCommandOutput struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (w *limitedCommandOutput) Write(p []byte) (int, error) {
	n := len(p)
	remaining := w.limit - w.buf.Len()
	if remaining <= 0 {
		w.truncated = true
		return n, nil
	}
	if len(p) > remaining {
		p = p[:remaining]
		w.truncated = true
	}
	w.buf.Write(p)
	return n, nil
}

func (w *limitedCommandOutput) String() string {
	return w.buf.String()
}
