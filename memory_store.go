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
	"time"
	"unicode"
	"unicode/utf8"
)

type memoryTurn struct {
	ID        int64  `json:"id"`
	User      string `json:"user"`
	Assistant string `json:"assistant"`
}

// memoryFact 一条原子事实：只增不覆盖（借鉴 mem0 的 ADD-only 提取与
// server-memory 的原子观察），冲突靠检索时偏向较新条目解决。
type memoryFact struct {
	ID   int64  `json:"id"`
	Text string `json:"text"`
	At   string `json:"at,omitempty"`   // RFC3339；旧版 [事实] 节迁移的条目为空
	Turn int64  `json:"turn,omitempty"` // 首次记录时的轮次
}

const (
	maxMemoryFacts    = 200 // 每个说话人的事实上限，超出按最旧淘汰
	memoryFactsInject = 8   // 每轮注入上下文的事实条数上限
)

// memoryUpdate 描述一次记忆提交：正文三节、追加的事实、历史与事实的清理。
type memoryUpdate struct {
	Memory       string
	Turn         memoryTurn
	ClearHistory bool
	ClearFacts   bool
	DeleteID     int64
	AddFacts     []string
}

type memoryContext struct {
	Memory  string
	Turn    int64
	Recent  []memoryTurn
	Related []memoryTurn
	Facts   []memoryFact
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
	return memoryContext{Memory: memory, Turn: meta.Turn, Recent: recent, Related: related,
		Facts: rankMemoryFacts(loadFacts(dir, memory), query, terms), Version: name}, nil
}

// loadFacts 读取一个记忆代的事实：facts.jsonl 加上旧版 memory.txt [事实] 节
// 的迁移视图（按文本去重合并）。损坏的 JSONL 行按 server-memory 的做法跳过。
func loadFacts(dir, memoryText string) []memoryFact {
	var facts []memoryFact
	if raw, err := os.ReadFile(filepath.Join(dir, "facts.jsonl")); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var fact memoryFact
			if json.Unmarshal([]byte(line), &fact) != nil || strings.TrimSpace(fact.Text) == "" {
				continue
			}
			facts = append(facts, fact)
		}
	}
	seen := make(map[string]bool, len(facts))
	for _, fact := range facts {
		seen[normalizeFactText(fact.Text)] = true
	}
	for _, text := range legacyFactTexts(memoryText) {
		if key := normalizeFactText(text); !seen[key] {
			seen[key] = true
			facts = append(facts, memoryFact{Text: text})
		}
	}
	return facts
}

// legacyFactTexts 从旧版四节记忆文本的 [事实] 节提取条目。
func legacyFactTexts(memoryText string) []string {
	var items []string
	section := 0 // 0 未进入，1 事实节内，2 已离开
	for _, line := range strings.Split(strings.ReplaceAll(memoryText, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "[事实]":
			if section != 0 {
				return nil
			}
			section = 1
		case strings.HasPrefix(line, "[") && section == 1:
			section = 2
		case section == 1:
			item := strings.TrimSpace(strings.TrimPrefix(line, "- "))
			if item != "" && item != "无" {
				items = append(items, item)
			}
		}
	}
	return items
}

// rankMemoryFacts 按与查询的相关度给事实排序（词频饱和 + 时间查询偏向新事实），
// 返回注入上下文的头部条目。
func rankMemoryFacts(facts []memoryFact, query string, terms []string) []memoryFact {
	if len(facts) == 0 || len(terms) == 0 {
		return nil
	}
	temporal := memoryQueryIsTemporal(query)
	type scored struct {
		fact  memoryFact
		score int
	}
	var candidates []scored
	for _, fact := range facts {
		text := strings.ToLower(fact.Text)
		score := 0
		for _, term := range terms {
			count := strings.Count(text, term)
			if count > 0 {
				score += 1 + min(count-1, 2)
			}
		}
		if score == 0 {
			continue
		}
		if temporal && fact.At != "" {
			score += 2
		}
		candidates = append(candidates, scored{fact, score})
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].score != candidates[j].score {
			return candidates[i].score > candidates[j].score
		}
		// 分数相同时偏新的在前：ID 单调递增。
		return candidates[i].fact.ID > candidates[j].fact.ID
	})
	if len(candidates) > memoryFactsInject {
		candidates = candidates[:memoryFactsInject]
	}
	out := make([]memoryFact, 0, len(candidates))
	for _, c := range candidates {
		out = append(out, c.fact)
	}
	return out
}

// memoryQueryIsTemporal 判断问题是否在问当前或最近的状态，这类查询偏向新事实。
func memoryQueryIsTemporal(query string) bool {
	for _, marker := range []string{"最近", "刚才", "现在", "上次", "今天", "昨天", "上周", "之前"} {
		if strings.Contains(query, marker) {
			return true
		}
	}
	return false
}

func normalizeFactText(text string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(text) {
		if !strings.ContainsRune(" \t\r\n,，。.!？?、；;：:", r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// sanitizeFactLines 规整模型追加的事实行：去掉 - 前缀，丢弃空行、超长行与
// 与现有事实重复的条目。
func sanitizeFactLines(lines []string, existing []memoryFact) []string {
	seen := make(map[string]bool, len(existing))
	for _, fact := range existing {
		seen[normalizeFactText(fact.Text)] = true
	}
	var out []string
	for _, line := range lines {
		item := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "- "))
		if item == "" || item == "无" || utf8.RuneCountInString(item) > 30 || seen[normalizeFactText(item)] {
			continue
		}
		seen[normalizeFactText(item)] = true
		out = append(out, item)
	}
	return out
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

// migrateLegacyMemoryText 把旧版四节记忆文本归一为三节（[摘要][偏好][任务]），
// [事实] 节的条目抽出转存为原子事实；三节文本原样返回。
func migrateLegacyMemoryText(memoryText string) (string, []string) {
	if !strings.Contains(memoryText, "[事实]") {
		return memoryText, nil
	}
	lines := strings.Split(strings.ReplaceAll(memoryText, "\r\n", "\n"), "\n")
	var out []string
	var facts []string
	inFacts := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "[事实]":
			inFacts = true
		case inFacts && strings.HasPrefix(trimmed, "["):
			inFacts = false
			out = append(out, line)
		case inFacts:
			item := strings.TrimSpace(strings.TrimPrefix(trimmed, "- "))
			if item != "" && item != "无" {
				facts = append(facts, item)
			}
		default:
			out = append(out, line)
		}
	}
	// 归并连续空行。
	var compact []string
	for i, line := range out {
		if line == "" && i > 0 && out[i-1] == "" {
			continue
		}
		compact = append(compact, line)
	}
	return strings.TrimSpace(strings.Join(compact, "\n")), facts
}

func (s *memoryStore) commit(memory string, turn memoryTurn, clearHistory bool, deleteID int64, expected ...string) error {
	return s.commitMemory(memoryUpdate{Memory: memory, Turn: turn, ClearHistory: clearHistory, DeleteID: deleteID}, expected...)
}

func (s *memoryStore) commitMemory(update memoryUpdate, expected ...string) (resultErr error) {
	memory, legacyAdds := migrateLegacyMemoryText(update.Memory)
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
	// 基底事实：保留旧代事实（含旧 memory.txt [事实] 节的一次性迁移）。
	var baseFacts []memoryFact
	if old != "" && !update.ClearFacts {
		if raw, readErr := os.ReadFile(filepath.Join(s.dir, old, "memory.txt")); readErr == nil {
			baseFacts = loadFacts(filepath.Join(s.dir, old), strings.TrimSpace(string(raw)))
		} else {
			baseFacts = loadFacts(filepath.Join(s.dir, old), "")
		}
	}
	adds := append(append([]string(nil), legacyAdds...), update.AddFacts...)
	adds = sanitizeFactLines(adds, baseFacts)
	var nextID int64
	for _, fact := range baseFacts {
		if fact.ID > nextID {
			nextID = fact.ID
		}
	}
	now := time.Now().Format(time.RFC3339)
	for _, text := range adds {
		nextID++
		baseFacts = append(baseFacts, memoryFact{ID: nextID, Text: text, At: now, Turn: update.Turn.ID})
	}
	// 超出上限时淘汰最旧（ID 单调递增，迁移条目 ID 为 0 排最前）。
	if len(baseFacts) > maxMemoryFacts {
		baseFacts = append([]memoryFact(nil), baseFacts[len(baseFacts)-maxMemoryFacts:]...)
	}
	factsJSON := make([]byte, 0, 1)
	for _, fact := range baseFacts {
		line, err := json.Marshal(fact)
		if err != nil {
			return fmt.Errorf("编码事实失败: %w", err)
		}
		factsJSON = append(factsJSON, line...)
		factsJSON = append(factsJSON, '\n')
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
	if err := writePrivateFile(filepath.Join(dir, "facts.jsonl"), factsJSON); err != nil {
		return fmt.Errorf("保存事实失败: %w", err)
	}
	meta, err := json.Marshal(struct {
		Turn int64 `json:"turn"`
	}{update.Turn.ID})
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
	if old != "" && !update.ClearHistory {
		previous, openErr := os.Open(filepath.Join(s.dir, old, "history.jsonl"))
		if openErr != nil {
			_ = history.Close()
			return fmt.Errorf("读取历史文件失败: %w", openErr)
		}
		if update.DeleteID == 0 {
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
				if item.ID == update.DeleteID {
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
		if err == nil && update.DeleteID != 0 && !found {
			err = errors.New("未找到要删除的历史记录")
		}
	}
	if err == nil && (update.Turn.User != "" || update.Turn.Assistant != "") {
		err = json.NewEncoder(history).Encode(update.Turn)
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

// allFacts 返回当前记忆代的全部原子事实（不含排序裁剪），供设置界面展示。
func (s *memoryStore) allFacts() ([]memoryFact, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	name, err := s.current()
	if err != nil {
		return nil, fmt.Errorf("读取记忆索引失败: %w", err)
	}
	if err := s.recover(name); err != nil {
		return nil, err
	}
	if name == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(filepath.Join(s.dir, name, "memory.txt"))
	if err != nil {
		return nil, fmt.Errorf("读取记忆失败: %w", err)
	}
	return loadFacts(filepath.Join(s.dir, name), strings.TrimSpace(string(raw))), nil
}
