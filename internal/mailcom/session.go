package mailcom

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type TokenSession struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	AccountEmail string `json:"accountEmail,omitempty"`
	CreatedAt    int64  `json:"createdAt"`
	UpdatedAt    int64  `json:"updatedAt"`
	ExpiresAt    int64  `json:"expiresAt,omitempty"`
}

type SessionStore interface {
	Load(email string) (*TokenSession, error)
	Save(email string, session TokenSession) error
	Delete(email string) error
}

func accountKey(email string) string {
	return strings.TrimSpace(strings.ToLower(email))
}

func bindSessionToEmail(email string, session TokenSession) TokenSession {
	session.AccountEmail = accountKey(email)
	return session
}

// FileSessionStore 兼容 maildotcom-sdk v2.0.0 的落盘格式与权限约束。
type FileSessionStore struct {
	dir string
	now func() time.Time
}

func NewFileSessionStore(dir string) *FileSessionStore {
	return &FileSessionStore{
		dir: dir,
		now: time.Now,
	}
}

func (s *FileSessionStore) Load(email string) (*TokenSession, error) {
	latest, err := s.latestPathFor(email)
	if err != nil || latest == "" {
		return nil, err
	}
	return s.readSession(latest)
}

func (s *FileSessionStore) Save(email string, session TokenSession) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(s.dir, 0o700)

	bound := bindSessionToEmail(email, session)
	target := s.pathFor(email, bound)

	payload, err := json.MarshalIndent(bound, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')

	var randBuf [6]byte
	if _, err := rand.Read(randBuf[:]); err != nil {
		return err
	}
	tmpPath := fmt.Sprintf("%s.%d.%s.tmp", target, os.Getpid(), hex.EncodeToString(randBuf[:]))

	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()

	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(payload); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return err
	}
	committed = true

	return s.deleteMatching(email, filepath.Base(target))
}

func (s *FileSessionStore) Delete(email string) error {
	return s.deleteMatching(email, "")
}

func (s *FileSessionStore) filePrefix(email string) string {
	sum := sha256.Sum256([]byte(accountKey(email)))
	return "acct-" + hex.EncodeToString(sum[:])[:12]
}

func (s *FileSessionStore) pathFor(email string, session TokenSession) string {
	ts := session.CreatedAt
	if ts == 0 {
		ts = session.UpdatedAt
	}
	if ts == 0 {
		ts = s.now().UnixMilli()
	}
	return filepath.Join(s.dir, fmt.Sprintf("%s-%d.json", s.filePrefix(email), ts))
}

func (s *FileSessionStore) latestPathFor(email string) (string, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", err
	}

	prefix := s.filePrefix(email) + "-"
	type candidate struct {
		name string
		ts   int64
	}
	var matches []candidate
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".json") {
			continue
		}
		rawTS := strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".json")
		ts, err := strconv.ParseInt(rawTS, 10, 64)
		if err != nil || ts < 0 {
			continue
		}
		matches = append(matches, candidate{name: name, ts: ts})
	}
	if len(matches) == 0 {
		return "", nil
	}
	sort.Slice(matches, func(i, j int) bool {
		return matches[i].ts > matches[j].ts
	})
	return filepath.Join(s.dir, matches[0].name), nil
}

func (s *FileSessionStore) deleteMatching(email, exceptBase string) error {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	prefix := s.filePrefix(email) + "-"
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".json") {
			continue
		}
		rawTS := strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".json")
		if ts, err := strconv.ParseInt(rawTS, 10, 64); err != nil || ts < 0 {
			continue
		}
		if exceptBase != "" && name == exceptBase {
			continue
		}
		if err := os.Remove(filepath.Join(s.dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (s *FileSessionStore) readSession(path string) (*TokenSession, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	trimmed := bytes.TrimSpace(data)
	// 非 JSON 对象或解析失败视为损坏文件，清理后返回 nil 以便重新授权恢复
	if len(trimmed) == 0 || trimmed[0] != '{' {
		_ = os.Remove(path)
		return nil, nil
	}
	var session TokenSession
	if err := json.Unmarshal(trimmed, &session); err != nil {
		_ = os.Remove(path)
		return nil, nil
	}
	return &session, nil
}

// MemorySessionStore 供单元测试使用的线程安全内存存储。
type MemorySessionStore struct {
	mu       sync.RWMutex
	sessions map[string]TokenSession
}

func NewMemorySessionStore() *MemorySessionStore {
	return &MemorySessionStore{sessions: make(map[string]TokenSession)}
}

func (m *MemorySessionStore) Load(email string) (*TokenSession, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	sess, ok := m.sessions[accountKey(email)]
	if !ok {
		return nil, nil
	}
	cp := sess
	return &cp, nil
}

func (m *MemorySessionStore) Save(email string, session TokenSession) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[accountKey(email)] = bindSessionToEmail(email, session)
	return nil
}

func (m *MemorySessionStore) Delete(email string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sessions, accountKey(email))
	return nil
}
