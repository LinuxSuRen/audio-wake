package main

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

// emptyMemory 是空记忆的三节形态；事实不再放在正文里，由 facts.jsonl 单独保存。
const emptyMemory = "[摘要]\n- 无\n[偏好]\n- 无\n[任务]\n- 无"

const maxMemoryAddFacts = 8

type spokenResponse struct {
	Speak     string
	Memory    *string
	MemoryAdd []string
}

func parseSpokenResponse(content string, memoryEnabled, memoryRequired bool) (spokenResponse, error) {
	decoder := xml.NewDecoder(strings.NewReader("<response>" + content + "</response>"))
	var result spokenResponse
	var current string
	var text strings.Builder
	depth := 0
	seenSpeak := false
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return spokenResponse{}, fmt.Errorf("模型回复不是有效的 XML: %w", err)
		}
		switch t := token.(type) {
		case xml.StartElement:
			depth++
			if len(t.Attr) != 0 || t.Name.Space != "" || depth > 2 {
				return spokenResponse{}, errors.New("模型回复包含不允许的属性或嵌套标签")
			}
			if depth == 1 {
				if t.Name.Local != "response" {
					return spokenResponse{}, errors.New("模型回复格式无效")
				}
				continue
			}
			if t.Name.Local == "speak" && !seenSpeak && result.Memory == nil {
				seenSpeak = true
			} else if t.Name.Local == "memory_add" && seenSpeak && result.Memory == nil && memoryEnabled {
			} else if t.Name.Local == "memory_update" && seenSpeak && result.Memory == nil && memoryEnabled {
			} else {
				return spokenResponse{}, errors.New("模型回复必须只包含 speak、可选的 memory_add 和可选的 memory_update")
			}
			current = t.Name.Local
			text.Reset()
		case xml.CharData:
			if depth == 2 {
				text.Write([]byte(t))
			} else if strings.TrimSpace(string(t)) != "" {
				return spokenResponse{}, errors.New("模型回复包含额外文本")
			}
		case xml.EndElement:
			if depth == 2 {
				value := strings.TrimSpace(text.String())
				switch current {
				case "speak":
					result.Speak = value
				case "memory_add":
					facts, err := validateMemoryAdd(value)
					if err != nil {
						return spokenResponse{}, err
					}
					if len(result.MemoryAdd)+len(facts) > maxMemoryAddFacts {
						return spokenResponse{}, fmt.Errorf("memory_add 一次最多 %d 条事实", maxMemoryAddFacts)
					}
					result.MemoryAdd = append(result.MemoryAdd, facts...)
				default:
					if err := validateMemory(value); err != nil {
						return spokenResponse{}, err
					}
					result.Memory = &value
				}
				current = ""
			}
			depth--
		default:
			return spokenResponse{}, errors.New("模型回复包含不允许的标记")
		}
	}
	if !seenSpeak {
		return spokenResponse{}, errors.New("模型回复缺少 speak")
	}
	if result.Speak == "" {
		return spokenResponse{}, errors.New("朗读内容不能为空")
	}
	if memoryRequired && result.Memory == nil {
		return spokenResponse{}, errors.New("本轮必须输出完整的记忆更新")
	}
	return result, nil
}

// validateMemory 校验记忆正文。当前格式为三节（[摘要][偏好][任务]）；
// 旧版的四节（含 [事实]）仍被接受，提交时会迁移为原子事实。
func validateMemory(memory string) error {
	legacy := strings.Contains(memory, "[事实]")
	headings := []string{"[摘要]", "[偏好]", "[任务]"}
	limits := []int{1, 10, 8}
	if legacy {
		headings = []string{"[摘要]", "[事实]", "[偏好]", "[任务]"}
		limits = []int{1, 15, 10, 8}
	}
	lines := strings.Split(strings.ReplaceAll(memory, "\r\n", "\n"), "\n")
	counts := make([]int, len(headings))
	section := -1
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if section+1 < len(headings) && line == headings[section+1] {
			section++
			continue
		}
		if section < 0 || strings.HasPrefix(line, "[") {
			return errors.New("记忆节格式或顺序错误")
		}
		if section == 0 {
			if counts[0] != 0 || utf8.RuneCountInString(line) > 200 {
				return errors.New("记忆摘要须为一行且不超过 200 字")
			}
		} else {
			if !strings.HasPrefix(line, "- ") || strings.TrimSpace(strings.TrimPrefix(line, "- ")) == "" {
				return fmt.Errorf("%s 每项须以 - 开头", headings[section])
			}
			if legacy && section == 1 && utf8.RuneCountInString(strings.TrimSpace(strings.TrimPrefix(line, "- "))) > 30 {
				return errors.New("每条事实不得超过 30 字")
			}
		}
		counts[section]++
		if counts[section] > limits[section] {
			return fmt.Errorf("%s 超过数量限制", headings[section])
		}
	}
	if section != len(headings)-1 {
		return fmt.Errorf("记忆必须依次包含 %s 节", strings.Join(headings, ""))
	}
	for i, count := range counts {
		if count == 0 {
			return fmt.Errorf("%s 不能为空，空节请填写 - 无", headings[i])
		}
	}
	return nil
}

// validateMemoryAdd 校验模型追加的事实块：一行一条原子事实。
func validateMemoryAdd(value string) ([]string, error) {
	if value == "" {
		return nil, errors.New("memory_add 不能为空")
	}
	var facts []string
	for _, line := range strings.Split(strings.ReplaceAll(value, "\r\n", "\n"), "\n") {
		item := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "- "))
		if item == "" {
			continue
		}
		if item == "无" {
			continue
		}
		if utf8.RuneCountInString(item) > 30 {
			return nil, errors.New("每条事实不得超过 30 字")
		}
		facts = append(facts, item)
	}
	if len(facts) == 0 {
		return nil, errors.New("memory_add 没有有效事实")
	}
	if len(facts) > maxMemoryAddFacts {
		return nil, fmt.Errorf("memory_add 一次最多 %d 条事实", maxMemoryAddFacts)
	}
	return facts, nil
}
