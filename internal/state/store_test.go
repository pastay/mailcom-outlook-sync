package state

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestLoadCompatibilityAndSchemaFallbacks(t *testing.T) {
	dir := t.TempDir()

	// 1. 文件不存在
	s := NewStore(filepath.Join(dir, "missing.json"))
	d, err := s.Load()
	if err != nil || d.Version != StateVersion || d.LastPollByKind == nil || d.Folders == nil || d.Items == nil {
		t.Fatalf("missing load: %+v %v", d, err)
	}

	// 2. 兼容 v0.4.0 及更早版本（缺少 lastPollByKind 与 failedOutboxIds）
	oldPath := filepath.Join(dir, "v040.json")
	oldJSON := `{
		"version": 1,
		"lastPollAt": 1700000000000,
		"folders": { "targetId": "f-root" },
		"items": {
			"m1": { "outlookId": "o1", "status": "active", "sourceKind": "inbox", "isRead": false, "updatedAt": 1700000001000 }
		}
	}`
	if err := os.WriteFile(oldPath, []byte(oldJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	oldStore := NewStore(oldPath)
	d, err = oldStore.Load()
	if err != nil || d.LastPollAt != 1700000000000 || d.Folders["targetId"] != "f-root" || d.Items["m1"].OutlookID != "o1" || len(d.LastPollByKind) != 0 || len(d.FailedOutboxIDs) != 0 {
		t.Fatalf("v0.4.0 load failed: %+v %v", d, err)
	}

	// 3. Schema 版本不匹配或 items 非对象时回退空状态
	for name, body := range map[string]string{
		"wrong-version": `{"version":2,"items":{"m1":{"outlookId":"o1","status":"active"}}}`,
		"array-items":   `{"version":1,"items":[]}`,
		"top-array":     `[]`,
	} {
		p := filepath.Join(dir, name+".json")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		st := NewStore(p)
		got, err := st.Load()
		if err != nil || got.Version != StateVersion || len(got.Items) != 0 {
			t.Fatalf("%s expected clean fallback, got %+v %v", name, got, err)
		}
	}

	// 4. JSON 语法损坏必须报错，不可静默清空
	corruptPath := filepath.Join(dir, "corrupt.json")
	if err := os.WriteFile(corruptPath, []byte(`{"version":1,`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(corruptPath).Load(); err == nil {
		t.Fatalf("expected parse error for corrupt state.json")
	}
}

func TestV050RoundTripAndLastPollByKindSemantics(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	path := filepath.Join(dir, "state.json")
	store := NewStore(path)
	fixedNow := time.UnixMilli(1700000050000)
	store.now = func() time.Time { return fixedNow }

	store.SetLastPollAt(1700000010000)
	// 未单独记录的 kind 回退到 lastPollAt
	if got := store.GetLastPollAtForKind("sent"); got != 1700000010000 {
		t.Fatalf("expected fallback to lastPollAt, got %d", got)
	}
	// 单调推进：以 lastPollAt 为基线取 max
	store.SetLastPollAtForKind("sent", 1700000005000)
	if got := store.GetLastPollAtForKind("sent"); got != 1700000010000 {
		t.Fatalf("SetLastPollAtForKind must not regress below baseline, got %d", got)
	}
	store.SetLastPollAtForKind("sent", 1700000020000)
	if got := store.GetLastPollAtForKind("sent"); got != 1700000020000 {
		t.Fatalf("expected sent=1700000020000, got %d", got)
	}
	// Override 支持显式设为 0（对应 *_LOOKBACK_DAYS=0）
	store.OverrideLastPollAtForKind("trash", 0)
	if got := store.GetLastPollAtForKind("trash"); got != 0 {
		t.Fatalf("explicit 0 override must not fall back to lastPollAt, got %d", got)
	}

	store.SetFolderIDs(map[string]string{"targetId": "f-mailcom", "inboxChildId": "f-inbox"})
	store.SetFolderIDs(map[string]string{"trashChildId": "f-trash"})
	store.Set("m-unread", Item{OutlookID: "o-1", Status: "active", SourceKind: "inbox", SourceFolderID: "INBOX", IsRead: false})
	store.Set("m-no-oid", Item{OutlookID: "", Status: "active", SourceKind: "inbox"})
	store.Set("m-del", Item{OutlookID: "o-2", Status: "deleted", SourceKind: "trash", IsRead: true})

	if err := store.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// 验证磁盘 JSON 键名与 isRead:false 不被 omitempty 吞掉
	rawBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(rawBytes, &doc); err != nil {
		t.Fatal(err)
	}
	itemsMap := doc["items"].(map[string]any)
	unreadDoc := itemsMap["m-unread"].(map[string]any)
	if val, exists := unreadDoc["isRead"]; !exists || val != false {
		t.Fatalf("isRead:false must be explicitly serialized, got %+v", unreadDoc)
	}
	if unreadDoc["updatedAt"].(float64) != 1700000050000 {
		t.Fatalf("unexpected updatedAt: %+v", unreadDoc)
	}
	byKind := doc["lastPollByKind"].(map[string]any)
	if val, exists := byKind["trash"]; !exists || val.(float64) != 0 {
		t.Fatalf("explicit trash:0 must persist in JSON, got %+v", byKind)
	}

	// 重新加载验证
	reloaded := NewStore(path)
	if _, err := reloaded.Load(); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got := reloaded.GetLastPollAtForKind("trash"); got != 0 {
		t.Fatalf("reloaded trash cursor expected 0, got %d", got)
	}
	if len(reloaded.GetFolderIDs()) != 3 {
		t.Fatalf("expected merged folders, got %+v", reloaded.GetFolderIDs())
	}
	active := reloaded.ActiveItems()
	if len(active) != 1 || active[0].MailcomID != "m-unread" {
		t.Fatalf("ActiveItems should exclude empty outlookId and deleted items, got %+v", active)
	}
}

func TestPruneOldClosedAt5000Limit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")

	// 场景 A：4995 条 active + 10 条 closed（共 5005 条）-> 仅裁剪最旧 5 条 closed
	s := NewStore(path)
	for i := 0; i < 4995; i++ {
		s.data.Items[fmt.Sprintf("a-%04d", i)] = Item{OutlookID: "o", Status: "active", UpdatedAt: int64(i)}
	}
	for i := 0; i < 10; i++ {
		s.data.Items[fmt.Sprintf("c-%02d", i)] = Item{OutlookID: "o", Status: "purged", UpdatedAt: int64(1000 + i)}
	}
	if err := s.Save(); err != nil {
		t.Fatalf("Save scenario A: %v", err)
	}
	if len(s.Snapshot().Items) != MaxPrunedRecords {
		t.Fatalf("expected %d items after prune, got %d", MaxPrunedRecords, len(s.Snapshot().Items))
	}
	for i := 0; i < 5; i++ {
		if s.Has(fmt.Sprintf("c-%02d", i)) {
			t.Fatalf("expected oldest closed c-%02d pruned", i)
		}
	}
	for i := 5; i < 10; i++ {
		if !s.Has(fmt.Sprintf("c-%02d", i)) {
			t.Fatalf("expected newer closed c-%02d retained", i)
		}
	}

	// 场景 B：active 本身已达 5003 条 + 2 条 closed -> 仅删 2 条 closed，不删任何 active
	s2 := NewStore(path)
	for i := 0; i < 5003; i++ {
		s2.data.Items[fmt.Sprintf("act-%04d", i)] = Item{OutlookID: "o", Status: "active", UpdatedAt: int64(i)}
	}
	s2.data.Items["old-del"] = Item{OutlookID: "o", Status: "deleted", UpdatedAt: 1}
	s2.data.Items["old-arch"] = Item{OutlookID: "o", Status: "archived", UpdatedAt: 2}
	removed := s2.PruneOldClosed()
	if removed != 2 || len(s2.Snapshot().Items) != 5003 {
		t.Fatalf("expected 2 closed removed and all 5003 active kept, got removed=%d total=%d", removed, len(s2.Snapshot().Items))
	}
}

func TestFailedOutboxIDsPersistenceAndPruning(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s := NewStore(path)
	nowMs := int64(1700000000000)
	s.now = func() time.Time { return time.UnixMilli(nowMs) }

	// 写入 505 条失败记录（超过 MaxFailedOutboxIDs=500），保存时应裁剪最旧 5 条
	for i := 0; i < MaxFailedOutboxIDs+5; i++ {
		nowMs = int64(1700000000000 + i)
		s.AddFailedOutboxID(fmt.Sprintf("ob-%04d", i))
	}
	s.AddFailedOutboxID("") // 空 ID 忽略

	if err := s.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	reloaded := NewStore(path)
	data, err := reloaded.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(data.FailedOutboxIDs) != MaxFailedOutboxIDs {
		t.Fatalf("expected %d failedOutboxIds after prune, got %d", MaxFailedOutboxIDs, len(data.FailedOutboxIDs))
	}
	for i := 0; i < 5; i++ {
		if reloaded.HasFailedOutboxID(fmt.Sprintf("ob-%04d", i)) {
			t.Fatalf("expected oldest failed outbox id ob-%04d pruned", i)
		}
	}
	for i := 5; i < MaxFailedOutboxIDs+5; i++ {
		if !reloaded.HasFailedOutboxID(fmt.Sprintf("ob-%04d", i)) {
			t.Fatalf("expected newer failed outbox id ob-%04d retained", i)
		}
	}
}

func TestConcurrentStoreOperationsAndSave(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "state.json"))
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := fmt.Sprintf("m-%d", idx)
			s.Set(id, Item{OutlookID: fmt.Sprintf("o-%d", idx), Status: "active", IsRead: idx%2 == 0})
			s.SetLastPollAtForKind("inbox", int64(1000+idx))
			s.AddFailedOutboxID(fmt.Sprintf("ob-%d", idx))
			_ = s.ActiveItems()
			if err := s.Save(); err != nil {
				t.Errorf("concurrent Save failed: %v", err)
			}
		}(i)
	}
	wg.Wait()

	reloaded := NewStore(s.path)
	if _, err := reloaded.Load(); err != nil {
		t.Fatalf("reload after concurrent writes: %v", err)
	}
	if len(reloaded.ActiveItems()) != 16 {
		t.Fatalf("expected 16 items persisted, got %d", len(reloaded.ActiveItems()))
	}
	if len(reloaded.Snapshot().FailedOutboxIDs) != 16 {
		t.Fatalf("expected 16 failedOutboxIds persisted, got %d", len(reloaded.Snapshot().FailedOutboxIDs))
	}
}
