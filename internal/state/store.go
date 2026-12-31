package state

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"mailcom-outlook-sync/internal/config"
)

const (
	StateVersion       = 1
	MaxPrunedRecords   = 5000
	MaxFailedOutboxIDs = 500
)

type Item struct {
	OutlookID      string `json:"outlookId"`
	Status         string `json:"status"`
	SourceKind     string `json:"sourceKind,omitempty"`
	SourceFolderID string `json:"sourceFolderId,omitempty"`
	IsRead         bool   `json:"isRead"`
	UpdatedAt      int64  `json:"updatedAt"`
}

type ActiveItem struct {
	MailcomID string
	Item
}

type Data struct {
	Version         int               `json:"version"`
	LastPollAt      int64             `json:"lastPollAt"`
	LastPollByKind  map[string]int64  `json:"lastPollByKind"`
	Folders         map[string]string `json:"folders"`
	Items           map[string]Item   `json:"items"`
	FailedOutboxIDs map[string]int64  `json:"failedOutboxIds,omitempty"`
}

func newEmptyData() Data {
	return Data{
		Version:         StateVersion,
		LastPollAt:      0,
		LastPollByKind:  make(map[string]int64),
		Folders:         make(map[string]string),
		Items:           make(map[string]Item),
		FailedOutboxIDs: make(map[string]int64),
	}
}

type flexInt64 int64

func (v *flexInt64) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" {
		*v = 0
		return nil
	}
	if strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) {
		unquoted, err := strconv.Unquote(s)
		if err != nil {
			return err
		}
		s = strings.TrimSpace(unquoted)
		if s == "" {
			*v = 0
			return nil
		}
	}
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		*v = flexInt64(i)
		return nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return err
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return fmt.Errorf("invalid non-finite number: %q", s)
	}
	*v = flexInt64(int64(f))
	return nil
}

type rawItem struct {
	OutlookID      string    `json:"outlookId"`
	Status         string    `json:"status"`
	SourceKind     string    `json:"sourceKind,omitempty"`
	SourceFolderID string    `json:"sourceFolderId,omitempty"`
	IsRead         bool      `json:"isRead"`
	UpdatedAt      flexInt64 `json:"updatedAt"`
}

type rawData struct {
	Version         flexInt64       `json:"version"`
	LastPollAt      flexInt64       `json:"lastPollAt"`
	LastPollByKind  json.RawMessage `json:"lastPollByKind"`
	Folders         json.RawMessage `json:"folders"`
	Items           json.RawMessage `json:"items"`
	FailedOutboxIDs json.RawMessage `json:"failedOutboxIds"`
}

func isJSONObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '{'
}

type Store struct {
	path   string
	now    func() time.Time
	mu     sync.RWMutex
	saveMu sync.Mutex // 串行化落盘 rename，避免旧快照覆盖新快照
	data   Data
}

func NewStore(path string) *Store {
	return &Store{
		path: path,
		now:  time.Now,
		data: newEmptyData(),
	}
}

// Load 加载 state.json；文件不存在或 schema 不匹配时回退为空状态；JSON 语法损坏时返回错误。
func (s *Store) Load() (Data, error) {
	var top json.RawMessage
	exists, err := config.ReadJSONFile(s.path, &top)
	if err != nil {
		return Data{}, err
	}

	next := newEmptyData()
	if exists && isJSONObject(top) {
		var raw rawData
		if err := json.Unmarshal(top, &raw); err != nil {
			return Data{}, err
		}
		if int(raw.Version) == StateVersion && isJSONObject(raw.Items) {
			var parsedItems map[string]rawItem
			if err := json.Unmarshal(raw.Items, &parsedItems); err != nil {
				return Data{}, err
			}
			for id, ri := range parsedItems {
				next.Items[id] = Item{
					OutlookID:      ri.OutlookID,
					Status:         ri.Status,
					SourceKind:     ri.SourceKind,
					SourceFolderID: ri.SourceFolderID,
					IsRead:         ri.IsRead,
					UpdatedAt:      int64(ri.UpdatedAt),
				}
			}

			next.LastPollAt = int64(raw.LastPollAt)

			if isJSONObject(raw.LastPollByKind) {
				var parsedByKind map[string]flexInt64
				if err := json.Unmarshal(raw.LastPollByKind, &parsedByKind); err != nil {
					return Data{}, err
				}
				for k, ts := range parsedByKind {
					next.LastPollByKind[k] = int64(ts)
				}
			}

			if isJSONObject(raw.Folders) {
				var parsedFolders map[string]string
				if err := json.Unmarshal(raw.Folders, &parsedFolders); err != nil {
					return Data{}, err
				}
				for k, v := range parsedFolders {
					next.Folders[k] = v
				}
			}

			if isJSONObject(raw.FailedOutboxIDs) {
				var parsedFailed map[string]flexInt64
				if err := json.Unmarshal(raw.FailedOutboxIDs, &parsedFailed); err != nil {
					return Data{}, err
				}
				for id, ts := range parsedFailed {
					if id != "" {
						next.FailedOutboxIDs[id] = int64(ts)
					}
				}
			}
		}
	}

	s.mu.Lock()
	s.data = next
	snap := s.snapshotLocked()
	s.mu.Unlock()
	return snap, nil
}

func (s *Store) Get(mailcomID string) (Item, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	item, ok := s.data.Items[mailcomID]
	return item, ok
}

func (s *Store) Has(mailcomID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.data.Items[mailcomID]
	return ok
}

func (s *Store) Set(mailcomID string, record Item) {
	record.UpdatedAt = s.now().UnixMilli()
	s.mu.Lock()
	s.data.Items[mailcomID] = record
	s.mu.Unlock()
}

func (s *Store) ActiveItems() []ActiveItem {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]ActiveItem, 0, len(s.data.Items))
	for id, item := range s.data.Items {
		if item.Status == "active" && item.OutlookID != "" {
			out = append(out, ActiveItem{MailcomID: id, Item: item})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].MailcomID < out[j].MailcomID
	})
	return out
}

func (s *Store) HasFailedOutboxID(outlookID string) bool {
	if outlookID == "" {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.data.FailedOutboxIDs[outlookID]
	return ok
}

func (s *Store) AddFailedOutboxID(outlookID string) {
	if outlookID == "" {
		return
	}
	nowMs := s.now().UnixMilli()
	s.mu.Lock()
	s.data.FailedOutboxIDs[outlookID] = nowMs
	s.mu.Unlock()
}

func (s *Store) GetLastPollAt() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.data.LastPollAt
}

func (s *Store) SetLastPollAt(timestamp int64) {
	s.mu.Lock()
	if timestamp > s.data.LastPollAt {
		s.data.LastPollAt = timestamp
	}
	s.mu.Unlock()
}

func (s *Store) GetLastPollAtForKind(kind string) int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.getLastPollAtForKindLocked(kind)
}

func (s *Store) getLastPollAtForKindLocked(kind string) int64 {
	if kind != "" {
		if ts, ok := s.data.LastPollByKind[kind]; ok {
			return ts
		}
	}
	return s.data.LastPollAt
}

// SetLastPollAtForKind 单调推进对应目录的游标（若尚无独立键，先以 LastPollAt 为基线）。
func (s *Store) SetLastPollAtForKind(kind string, timestamp int64) {
	if kind == "" {
		return
	}
	if timestamp < 0 {
		timestamp = 0
	}
	s.mu.Lock()
	prev := s.getLastPollAtForKindLocked(kind)
	if timestamp > prev {
		s.data.LastPollByKind[kind] = timestamp
	} else {
		s.data.LastPollByKind[kind] = prev
	}
	s.mu.Unlock()
}

// OverrideLastPollAtForKind 直接覆写游标（含显式设为 0），供 init() 应用 *_LOOKBACK_DAYS 覆盖使用。
func (s *Store) OverrideLastPollAtForKind(kind string, timestamp int64) {
	if kind == "" {
		return
	}
	if timestamp < 0 {
		timestamp = 0
	}
	s.mu.Lock()
	s.data.LastPollByKind[kind] = timestamp
	s.mu.Unlock()
}

func (s *Store) GetFolderIDs() map[string]string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cp := make(map[string]string, len(s.data.Folders))
	for k, v := range s.data.Folders {
		cp[k] = v
	}
	return cp
}

func (s *Store) SetFolderIDs(folders map[string]string) {
	s.mu.Lock()
	for k, v := range folders {
		s.data.Folders[k] = v
	}
	s.mu.Unlock()
}

// PruneOldClosed 超过 MaxPrunedRecords (5000) 时按 updatedAt 升序移除最旧的非 active 条目。
func (s *Store) PruneOldClosed() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pruneOldClosedLocked()
}

func (s *Store) pruneOldClosedLocked() int {
	excess := len(s.data.Items) - MaxPrunedRecords
	if excess <= 0 {
		return 0
	}

	type closedEntry struct {
		id        string
		updatedAt int64
	}
	closed := make([]closedEntry, 0)
	for id, item := range s.data.Items {
		if item.Status != "active" {
			closed = append(closed, closedEntry{id: id, updatedAt: item.UpdatedAt})
		}
	}
	sort.Slice(closed, func(i, j int) bool {
		if closed[i].updatedAt != closed[j].updatedAt {
			return closed[i].updatedAt < closed[j].updatedAt
		}
		return closed[i].id < closed[j].id
	})

	limit := excess
	if len(closed) < limit {
		limit = len(closed)
	}
	for i := 0; i < limit; i++ {
		delete(s.data.Items, closed[i].id)
	}
	return limit
}

// pruneFailedOutboxIDsLocked 超过 MaxFailedOutboxIDs (500) 时按失败时间升序移除最旧条目。
func (s *Store) pruneFailedOutboxIDsLocked() int {
	excess := len(s.data.FailedOutboxIDs) - MaxFailedOutboxIDs
	if excess <= 0 {
		return 0
	}

	type failedEntry struct {
		id       string
		failedAt int64
	}
	entries := make([]failedEntry, 0, len(s.data.FailedOutboxIDs))
	for id, ts := range s.data.FailedOutboxIDs {
		entries = append(entries, failedEntry{id: id, failedAt: ts})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].failedAt != entries[j].failedAt {
			return entries[i].failedAt < entries[j].failedAt
		}
		return entries[i].id < entries[j].id
	})
	for i := 0; i < excess; i++ {
		delete(s.data.FailedOutboxIDs, entries[i].id)
	}
	return excess
}

func (s *Store) Snapshot() Data {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.snapshotLocked()
}

func (s *Store) snapshotLocked() Data {
	byKind := make(map[string]int64, len(s.data.LastPollByKind))
	for k, v := range s.data.LastPollByKind {
		byKind[k] = v
	}
	folders := make(map[string]string, len(s.data.Folders))
	for k, v := range s.data.Folders {
		folders[k] = v
	}
	items := make(map[string]Item, len(s.data.Items))
	for k, v := range s.data.Items {
		items[k] = v
	}
	failedOutbox := make(map[string]int64, len(s.data.FailedOutboxIDs))
	for k, v := range s.data.FailedOutboxIDs {
		failedOutbox[k] = v
	}
	return Data{
		Version:         s.data.Version,
		LastPollAt:      s.data.LastPollAt,
		LastPollByKind:  byKind,
		Folders:         folders,
		Items:           items,
		FailedOutboxIDs: failedOutbox,
	}
}

func (s *Store) Save() error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	s.mu.Lock()
	s.pruneOldClosedLocked()
	s.pruneFailedOutboxIDsLocked()
	snap := s.snapshotLocked()
	s.mu.Unlock()

	return config.WriteJSONAtomic(s.path, snap)
}
