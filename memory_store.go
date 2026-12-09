package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"unicode"
)

type memoryTurn struct {
	ID        int64  `json:"id"`
	User      string `json:"user"`
	Assistant string `json:"assistant"`
}

type memoryContext struct {
	Memory  string
	Turn    int64
	Recent  []memoryTurn
	Related []memoryTurn
	Version string
}

type memoryStore struct {
	mu  sync.Mutex
	dir string
}

func newMemoryStore(configPath string) *memoryStore {
	return &memoryStore{dir: filepath.Join(filepath.Dir(configPath), ".audio-wake-memory")}
}

func (s *memoryStore) current() (string, error) {
	raw, err := os.ReadFile(filepath.Join(s.dir, "current"))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	name := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(name, "generation-") || filepath.Base(name) != name || name == "generation-" {
		return "", errors.New("记忆存储索引无效")
	}
	return name, nil
}

func (s *memoryStore) recover(current string) error {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == current {
			continue
		}
		if strings.HasPrefix(name, "generation-") || strings.HasPrefix(name, ".current-") {
			if err := os.RemoveAll(filepath.Join(s.dir, name)); err != nil {
				return fmt.Errorf("清理未完成的记忆事务失败: %w", err)
			}
		}
	}
	return nil
}

func (s *memoryStore) load(query string) (memoryContext, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := s.lock()
	if err != nil {
		return memoryContext{}, err
	}
	defer unlock()
	name, err := s.current()
	if err != nil {
		return memoryContext{}, fmt.Errorf("读取记忆索引失败: %w", err)
	}
	if err := s.recover(name); err != nil {
		return memoryContext{}, err
	}
	if name == "" {
		return memoryContext{Memory: emptyMemory}, nil
	}
	dir := filepath.Join(s.dir, name)
	raw, err := os.ReadFile(filepath.Join(dir, "memory.txt"))
	if err != nil {
		return memoryContext{}, fmt.Errorf("读取记忆失败: %w", err)
	}
	memory := strings.TrimSpace(string(raw))
	if err := validateMemory(memory); err != nil {
		return memoryContext{}, fmt.Errorf("已保存的记忆无效: %w", err)
	}
	raw, err = os.ReadFile(filepath.Join(dir, "turn.json"))
	if err != nil {
		return memoryContext{}, fmt.Errorf("读取轮次失败: %w", err)
	}
	var meta struct {
		Turn int64 `json:"turn"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil || meta.Turn < 0 {
		return memoryContext{}, errors.New("已保存的轮次无效")
	}
	file, err := os.Open(filepath.Join(dir, "history.jsonl"))
	if err != nil {
		return memoryContext{}, fmt.Errorf("读取对话历史失败: %w", err)
	}
	defer file.Close()

	type candidate struct {
		turn  memoryTurn
		score int
	}
	var recent []memoryTurn
	var candidates []candidate
	terms := memoryKeywords(query)
	decoder := json.NewDecoder(bufio.NewReader(file))
	var previous int64
	for {
		var turn memoryTurn
		err := decoder.Decode(&turn)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || turn.ID <= previous || turn.ID > meta.Turn {
			return memoryContext{}, errors.New("对话历史无效")
		}
		previous = turn.ID
		recent = append(recent, turn)
		if len(recent) > 10 {
			recent = recent[1:]
		}
		text := strings.ToLower(turn.User + " " + turn.Assistant)
		score := 0
		for _, term := range terms {
			if strings.Contains(text, term) {
				score++
			}
		}
		if score > 0 {
			candidates = append(candidates, candidate{turn, score})
			sort.Slice(candidates, func(i, j int) bool {
				if candidates[i].score != candidates[j].score {
					return candidates[i].score > candidates[j].score
				}
				return candidates[i].turn.ID > candidates[j].turn.ID
			})
			if len(candidates) > 13 {
				candidates = candidates[:13]
			}
		}
	}
	recentIDs := make(map[int64]bool, len(recent))
	for _, turn := range recent {
		recentIDs[turn.ID] = true
	}
	var related []memoryTurn
	for _, c := range candidates {
		if !recentIDs[c.turn.ID] {
			related = append(related, c.turn)
			if len(related) == 3 {
				break
			}
		}
	}
	return memoryContext{Memory: memory, Turn: meta.Turn, Recent: recent, Related: related, Version: name}, nil
}

func memoryKeywords(text string) []string {
	seen := map[string]bool{}
	var terms []string
	add := func(s string) {
		if len([]rune(s)) >= 2 && !seen[s] {
			seen[s] = true
			terms = append(terms, s)
		}
	}
	var latin []rune
	var chinese []rune
	flush := func() {
		if len(latin) > 0 {
			add(string(latin))
			latin = nil
		}
		if len(chinese) > 0 {
			for i := 0; i+1 < len(chinese); i++ {
				add(string(chinese[i : i+2]))
			}
			chinese = nil
		}
	}
	for _, r := range strings.ToLower(text) {
		switch {
		case unicode.Is(unicode.Han, r):
			if len(latin) > 0 {
				flush()
			}
			chinese = append(chinese, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if len(chinese) > 0 {
				flush()
			}
			latin = append(latin, r)
		default:
			flush()
		}
	}
	flush()
	return terms
}

func writePrivateFile(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

func syncDirectory(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	err = f.Sync()
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

func (s *memoryStore) historyPage(before int64, limit int) ([]memoryTurn, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := s.lock()
	if err != nil {
		return nil, false, err
	}
	defer unlock()
	name, err := s.current()
	if err != nil {
		return nil, false, err
	}
	if err := s.recover(name); err != nil {
		return nil, false, err
	}
	if name == "" {
		return []memoryTurn{}, false, nil
	}
	file, err := os.Open(filepath.Join(s.dir, name, "history.jsonl"))
	if err != nil {
		return nil, false, fmt.Errorf("读取对话历史失败: %w", err)
	}
	defer file.Close()
	decoder := json.NewDecoder(bufio.NewReader(file))
	var items []memoryTurn
	var lastID int64
	total := 0
	for {
		var turn memoryTurn
		err := decoder.Decode(&turn)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || turn.ID <= lastID {
			return nil, false, errors.New("对话历史无效")
		}
		lastID = turn.ID
		if before > 0 && turn.ID >= before {
			continue
		}
		total++
		items = append(items, turn)
		if len(items) > limit {
			items = items[1:]
		}
	}
	for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
		items[i], items[j] = items[j], items[i]
	}
	return items, total > limit, nil
}

func (s *memoryStore) commit(memory string, turn memoryTurn, clearHistory bool, deleteID int64, expected ...string) (resultErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := validateMemory(memory); err != nil {
		return err
	}
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	old, err := s.current()
	if err != nil {
		return fmt.Errorf("读取记忆索引失败: %w", err)
	}
	if len(expected) > 0 && old != expected[0] {
		return errors.New("记忆已被其他操作修改，请重新尝试")
	}
	if err := s.recover(old); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(s.dir, "generation-")
	if err != nil {
		return fmt.Errorf("创建记忆快照失败: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			if err := os.RemoveAll(dir); err != nil {
				resultErr = errors.Join(resultErr, fmt.Errorf("清理未完成的记忆快照失败: %w", err))
			}
		}
	}()
	if err := writePrivateFile(filepath.Join(dir, "memory.txt"), []byte(memory+"\n")); err != nil {
		return fmt.Errorf("保存记忆失败: %w", err)
	}
	meta, err := json.Marshal(struct {
		Turn int64 `json:"turn"`
	}{turn.ID})
	if err != nil {
		return err
	}
	if err := writePrivateFile(filepath.Join(dir, "turn.json"), meta); err != nil {
		return fmt.Errorf("保存轮次失败: %w", err)
	}
	history, err := os.OpenFile(filepath.Join(dir, "history.jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("创建历史文件失败: %w", err)
	}
	found := false
	if old != "" && !clearHistory {
		previous, openErr := os.Open(filepath.Join(s.dir, old, "history.jsonl"))
		if openErr != nil {
			_ = history.Close()
			return fmt.Errorf("读取历史文件失败: %w", openErr)
		}
		if deleteID == 0 {
			_, err = io.Copy(history, previous)
		} else {
			decoder, encoder := json.NewDecoder(bufio.NewReader(previous)), json.NewEncoder(history)
			for {
				var item memoryTurn
				err = decoder.Decode(&item)
				if errors.Is(err, io.EOF) {
					err = nil
					break
				}
				if err != nil {
					break
				}
				if item.ID == deleteID {
					found = true
					continue
				}
				if err = encoder.Encode(item); err != nil {
					break
				}
			}
		}
		if closeErr := previous.Close(); err == nil {
			err = closeErr
		}
		if err == nil && deleteID != 0 && !found {
			err = errors.New("未找到要删除的历史记录")
		}
	}
	if err == nil && (turn.User != "" || turn.Assistant != "") {
		err = json.NewEncoder(history).Encode(turn)
	}
	if err == nil {
		err = history.Sync()
	}
	if closeErr := history.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("保存历史失败: %w", err)
	}
	if err := syncDirectory(dir); err != nil {
		return fmt.Errorf("同步记忆快照失败: %w", err)
	}
	index, err := os.CreateTemp(s.dir, ".current-")
	if err != nil {
		return fmt.Errorf("创建记忆索引失败: %w", err)
	}
	indexPath := index.Name()
	defer func() {
		if err := os.Remove(indexPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			resultErr = errors.Join(resultErr, fmt.Errorf("清理临时记忆索引失败: %w", err))
		}
	}()
	if _, err = index.WriteString(filepath.Base(dir) + "\n"); err == nil {
		err = index.Sync()
	}
	if closeErr := index.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("保存记忆索引失败: %w", err)
	}
	if err := os.Rename(indexPath, filepath.Join(s.dir, "current")); err != nil {
		return fmt.Errorf("切换记忆索引失败: %w", err)
	}
	committed = true
	if err := syncDirectory(s.dir); err != nil {
		return fmt.Errorf("同步记忆索引失败，操作可能已经提交，请检查记忆: %w", err)
	}
	if old != "" {
		if err := os.RemoveAll(filepath.Join(s.dir, old)); err != nil {
			return fmt.Errorf("操作可能已经提交，但清理旧记忆快照失败: %w", err)
		}
		if err := syncDirectory(s.dir); err != nil {
			return fmt.Errorf("操作可能已经提交，但同步记忆清理失败: %w", err)
		}
	}
	return nil
}

func (s *memoryStore) lock() (func(), error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, fmt.Errorf("创建记忆目录失败: %w", err)
	}
	info, err := os.Lstat(s.dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("记忆目录必须是仅当前用户可访问的目录")
	}
	return lockMemoryFile(filepath.Join(s.dir, ".lock"))
}
