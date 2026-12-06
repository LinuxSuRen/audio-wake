package main

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

const emptyMemory = "[摘要]\n- 无\n[事实]\n- 无\n[偏好]\n- 无\n[任务]\n- 无"

type spokenResponse struct {
	Speak  string
	Memory *string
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
			} else if t.Name.Local == "memory_update" && seenSpeak && result.Memory == nil && memoryEnabled {
			} else {
				return spokenResponse{}, errors.New("模型回复必须只包含 speak 和可选的 memory_update")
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
				if current == "speak" {
					result.Speak = value
				} else {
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

func validateMemory(memory string) error {
	lines := strings.Split(strings.ReplaceAll(memory, "\r\n", "\n"), "\n")
	headings := []string{"[摘要]", "[事实]", "[偏好]", "[任务]"}
	limits := []int{1, 15, 10, 8}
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
			return errors.New("记忆四节格式或顺序错误")
		}
		if section == 0 {
			if counts[0] != 0 || utf8.RuneCountInString(line) > 200 {
				return errors.New("记忆摘要须为一行且不超过 200 字")
			}
		} else {
			if !strings.HasPrefix(line, "- ") || strings.TrimSpace(strings.TrimPrefix(line, "- ")) == "" {
				return fmt.Errorf("%s 每项须以 - 开头", headings[section])
			}
			if section == 1 && utf8.RuneCountInString(strings.TrimSpace(strings.TrimPrefix(line, "- "))) > 30 {
				return errors.New("每条事实不得超过 30 字")
			}
		}
		counts[section]++
		if counts[section] > limits[section] {
			return fmt.Errorf("%s 超过数量限制", headings[section])
		}
	}
	if section != len(headings)-1 {
		return errors.New("记忆必须包含摘要、事实、偏好和任务四节")
	}
	for i, count := range counts {
		if count == 0 {
			return fmt.Errorf("%s 不能为空，空节请填写 - 无", headings[i])
		}
	}
	return nil
}
