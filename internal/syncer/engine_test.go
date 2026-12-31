package syncer

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"mailcom-outlook-sync/internal/config"
	"mailcom-outlook-sync/internal/graph"
	"mailcom-outlook-sync/internal/mailcom"
	"mailcom-outlook-sync/internal/state"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type fakeMailcom struct {
	folders        []mailcom.Folder
	byFolder       map[string][]mailcom.MailMessage
	attachments    map[string][]byte
	sent           []mailcom.SendMailInput
	trashed        []string
	purged         []string
	moved          [][2]string
	markedRead     []string
	markedUnread   []string
	markedSpam     []string
	markedNotSpam  []string
	createdFolders []string

	sendErr         error
	moveToTrashFn   func(id string) (mailcom.BatchUpdateResult, error)
	deletePermFn    func(id string) error
	listFoldersCall int
}

func (f *fakeMailcom) Login(context.Context) (*mailcom.TokenSession, error) {
	return &mailcom.TokenSession{AccessToken: "at"}, nil
}

func (f *fakeMailcom) ListFolders(context.Context) ([]mailcom.Folder, error) {
	f.listFoldersCall++
	return f.folders, nil
}

func (f *fakeMailcom) CreateFolder(_ context.Context, name, _ string) (*mailcom.Folder, error) {
	f.createdFolders = append(f.createdFolders, name)
	return &mailcom.Folder{FolderIdentifier: "ARCH"}, nil
}

func (f *fakeMailcom) ListByFolder(_ context.Context, folderID string, _ mailcom.ListMailOptions) (*mailcom.MessagesResponse, error) {
	return &mailcom.MessagesResponse{Mail: f.byFolder[folderID]}, nil
}

func (f *fakeMailcom) GetBody(_ context.Context, mailID string) (string, error) {
	return "<p>body of " + mailID + "</p>", nil
}

func (f *fakeMailcom) DownloadAttachment(_ context.Context, _, attID string) (*mailcom.DownloadedAttachment, error) {
	data, ok := f.attachments[attID]
	if !ok {
		data = []byte("hi")
	}
	return &mailcom.DownloadedAttachment{Data: data, ContentType: "application/octet-stream", Filename: "dl.bin"}, nil
}

func (f *fakeMailcom) Send(_ context.Context, input mailcom.SendMailInput) (*mailcom.SubmissionResult, error) {
	if f.sendErr != nil {
		return nil, f.sendErr
	}
	f.sent = append(f.sent, input)
	return &mailcom.SubmissionResult{MessageID: "<sent-new@mail.com>"}, nil
}

func (f *fakeMailcom) MarkRead(_ context.Context, id string) (mailcom.BatchUpdateResult, error) {
	f.markedRead = append(f.markedRead, id)
	return mailcom.BatchUpdateResult{id: {Status: 200}}, nil
}

func (f *fakeMailcom) MarkUnread(_ context.Context, id string) (mailcom.BatchUpdateResult, error) {
	f.markedUnread = append(f.markedUnread, id)
	return mailcom.BatchUpdateResult{id: {Status: 200}}, nil
}

func (f *fakeMailcom) MarkSpam(_ context.Context, id string) (mailcom.BatchUpdateResult, error) {
	f.markedSpam = append(f.markedSpam, id)
	return mailcom.BatchUpdateResult{id: {Status: 200}}, nil
}

func (f *fakeMailcom) MarkNotSpam(_ context.Context, id string) (mailcom.BatchUpdateResult, error) {
	f.markedNotSpam = append(f.markedNotSpam, id)
	return mailcom.BatchUpdateResult{id: {Status: 200}}, nil
}

func (f *fakeMailcom) MoveToTrash(_ context.Context, id string) (mailcom.BatchUpdateResult, error) {
	if f.moveToTrashFn != nil {
		return f.moveToTrashFn(id)
	}
	f.trashed = append(f.trashed, id)
	return mailcom.BatchUpdateResult{id: {Status: 200}}, nil
}

func (f *fakeMailcom) MoveToFolder(_ context.Context, id, folderID string) (mailcom.BatchUpdateResult, error) {
	f.moved = append(f.moved, [2]string{id, folderID})
	return mailcom.BatchUpdateResult{id: {Status: 200}}, nil
}

func (f *fakeMailcom) DeletePermanent(_ context.Context, id string) error {
	if f.deletePermFn != nil {
		return f.deletePermFn(id)
	}
	f.purged = append(f.purged, id)
	return nil
}

type fakeGraph struct {
	folders     graph.StandardFolders
	scanMap     map[string]graph.MessageState
	outbox      []graph.OutboxMessage
	attachments map[string][]graph.MessageAttachment

	listAttErr error
	moveErr    error
	deleteErr  error
	addAttErr  error
	scanErr    error

	created     []graph.CreateReceivedMessageInput
	uploadedAtt []graph.FileAttachmentInput
	moved       [][2]string
	deleted     []string
	readPatches []struct {
		id     string
		isRead bool
	}
}

func (g *fakeGraph) EnsureStandardFolders(context.Context, string) (graph.StandardFolders, error) {
	return g.folders, nil
}

func (g *fakeGraph) ListOutboxMessages(context.Context, string) ([]graph.OutboxMessage, error) {
	return g.outbox, nil
}

func (g *fakeGraph) ListMessageAttachments(_ context.Context, msgID string) ([]graph.MessageAttachment, error) {
	if g.listAttErr != nil {
		return nil, g.listAttErr
	}
	return g.attachments[msgID], nil
}

func (g *fakeGraph) MoveMessage(_ context.Context, msgID, destID string) (*graph.MessageRef, error) {
	if g.moveErr != nil {
		return nil, g.moveErr
	}
	g.moved = append(g.moved, [2]string{msgID, destID})
	return &graph.MessageRef{ID: msgID + "-moved", ParentFolderID: destID}, nil
}

func (g *fakeGraph) DeleteMessage(_ context.Context, msgID string) error {
	if g.deleteErr != nil {
		return g.deleteErr
	}
	g.deleted = append(g.deleted, msgID)
	return nil
}

func (g *fakeGraph) CreateReceivedMessage(_ context.Context, input graph.CreateReceivedMessageInput) (*graph.MessageRef, error) {
	g.created = append(g.created, input)
	return &graph.MessageRef{ID: "out-" + input.MailcomID, ParentFolderID: input.FolderID}, nil
}

func (g *fakeGraph) AddFileAttachment(_ context.Context, _ string, att graph.FileAttachmentInput) error {
	if g.addAttErr != nil {
		return g.addAttErr
	}
	g.uploadedAtt = append(g.uploadedAtt, att)
	return nil
}

func (g *fakeGraph) SetRead(_ context.Context, msgID string, isRead bool) error {
	g.readPatches = append(g.readPatches, struct {
		id     string
		isRead bool
	}{msgID, isRead})
	return nil
}

func (g *fakeGraph) ScanTaggedMessagesByFolders(context.Context, []string, int) (map[string]graph.MessageState, error) {
	if g.scanErr != nil {
		return nil, g.scanErr
	}
	cp := make(map[string]graph.MessageState, len(g.scanMap))
	for k, v := range g.scanMap {
		cp[k] = v
	}
	return cp, nil
}

func newTestDeps(t *testing.T) (*Engine, *fakeMailcom, *fakeGraph, *state.Store, *config.Config) {
	t.Helper()
	statePath := filepath.Join(t.TempDir(), "state.json")
	cfg := &config.Config{
		Version:                  "0.6.2",
		StatePath:                statePath,
		MailcomEmail:             "me@mail.com",
		OutlookFolderName:        "mailcom",
		MailcomArchiveFolderName: "Archive",
		SyncInterval:             15 * time.Second,
		Lookback:                 120 * time.Second,
		InitialLookback:          0,
		FolderLookback:           make(map[string]time.Duration),
		IncludeCustomFolders:     false,
		TrashOnOutlookHardDelete: true,
	}
	mc := &fakeMailcom{
		folders: []mailcom.Folder{
			{FolderIdentifier: "INBOX", Attribute: mailcom.FolderAttribute{FolderType: "INBOX", FolderName: "Inbox"}},
			{FolderIdentifier: "SENT", Attribute: mailcom.FolderAttribute{FolderType: "SENT", FolderName: "Sent"}},
			{FolderIdentifier: "SPAM", Attribute: mailcom.FolderAttribute{FolderType: "SPAM", FolderName: "Spam"}},
			{FolderIdentifier: "TRASH", Attribute: mailcom.FolderAttribute{FolderType: "TRASH", FolderName: "Trash"}},
			{FolderIdentifier: "ARCH", Attribute: mailcom.FolderAttribute{FolderType: "CUSTOM", FolderName: "Archive"}},
		},
		byFolder:    make(map[string][]mailcom.MailMessage),
		attachments: make(map[string][]byte),
	}
	gc := &fakeGraph{
		folders: graph.StandardFolders{
			TargetID:       "f-mailcom",
			InboxChildID:   "f-mailcom-inbox",
			SentChildID:    "f-mailcom-sent",
			DraftsChildID:  "f-mailcom-drafts",
			OutboxChildID:  "f-mailcom-outbox",
			SpamID:         "f-mailcom-spam",
			ArchiveChildID: "f-mailcom-archive",
			TrashChildID:   "f-mailcom-trash",
			DeletedID:      "f-deleted",
			ArchiveID:      "f-archive",
		},
		scanMap:     make(map[string]graph.MessageState),
		attachments: make(map[string][]graph.MessageAttachment),
	}
	store := state.NewStore(statePath)
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	eng := NewEngine(cfg, mc, gc, store, logger)
	return eng, mc, gc, store, cfg
}

func TestInitAppliesLookbackOverridesAndCreatesArchiveFolder(t *testing.T) {
	eng, mc, _, store, cfg := newTestDeps(t)
	now := time.UnixMilli(1_700_000_000_000)
	eng.now = func() time.Time { return now }
	cfg.InitialLookback = 24 * time.Hour
	cfg.FolderLookback = map[string]time.Duration{
		"sent":    7 * 24 * time.Hour,
		"archive": 0, // 显式 0 = 不按时间过滤
	}
	cfg.IncludeCustomFolders = true
	mc.folders = []mailcom.Folder{
		{FolderIdentifier: "INBOX", Attribute: mailcom.FolderAttribute{FolderType: "INBOX", FolderName: "Inbox"}},
		{FolderIdentifier: "CUSTOM1", Attribute: mailcom.FolderAttribute{FolderType: "USER_DEFINED", FolderName: "Receipts"}},
		{FolderIdentifier: "DRAFTS", Attribute: mailcom.FolderAttribute{FolderType: "DRAFTS", FolderName: "Drafts"}},
	}

	if err := eng.Init(context.Background()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if !reflect.DeepEqual(mc.createdFolders, []string{"Archive"}) {
		t.Fatalf("expected Archive folder created, got %v", mc.createdFolders)
	}
	if got := store.GetLastPollAt(); got != now.UnixMilli()-(24*time.Hour).Milliseconds() {
		t.Fatalf("unexpected global lastPollAt: %d", got)
	}
	if got := store.GetLastPollAtForKind("sent"); got != now.UnixMilli()-(7*24*time.Hour).Milliseconds() {
		t.Fatalf("unexpected sent cursor: %d", got)
	}
	if got := store.GetLastPollAtForKind("archive"); got != 0 {
		t.Fatalf("expected explicit 0 archive override, got %d", got)
	}
	// INBOX + Archive + CUSTOM1 (排除 DRAFTS)
	if len(eng.monitoredSources) != 3 {
		t.Fatalf("expected 3 monitored sources, got %+v", eng.monitoredSources)
	}
}

func TestSyncNewMailcomMessagePreservesAliasAndFiltersAttachments(t *testing.T) {
	eng, mc, gc, store, _ := newTestDeps(t)
	if err := eng.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	var logBuf bytes.Buffer
	eng.logger = slog.New(slog.NewJSONHandler(&logBuf, nil))
	store.SetLastPollAt(1_700_000_000_000)

	mc.attachments["ok-att"] = []byte("hello")
	mc.attachments["post-big"] = make([]byte, MaxSimpleAttachmentBytes+1)
	mc.byFolder["INBOX"] = []mailcom.MailMessage{
		{
			Attribute:  mailcom.MailAttribute{MailIdentifier: "m-new", InternalDate: 1_700_000_010_000, Read: false},
			MailHeader: mailcom.MailHeader{From: "Sender <s@example.com>", To: []string{"myalias@email.com"}, Subject: "Hello"},
			Attachments: mailcom.MailAttachments{
				Attachment: []mailcom.MailAttachment{
					{AttachmentURI: "pre-big", Filename: "huge.bin", EstimatedSize: mailcom.FlexInt64(MaxSimpleAttachmentBytes + 1)},
					{AttachmentURI: "post-big", Filename: "surprise.bin"},
					{AttachmentURI: "ok-att", Filename: "small.txt", ContentType: "text/plain", EstimatedSize: 5},
				},
			},
		},
		{
			Attribute: mailcom.MailAttribute{MailIdentifier: "m-old", InternalDate: 1_699_999_000_000, Read: false},
		},
	}

	if err := eng.RunCycle(context.Background()); err != nil {
		t.Fatalf("RunCycle: %v", err)
	}
	if len(gc.created) != 1 || gc.created[0].FolderID != "f-mailcom-inbox" || gc.created[0].To[0] != "myalias@email.com" {
		t.Fatalf("unexpected created messages: %+v", gc.created)
	}
	if len(gc.uploadedAtt) != 1 || gc.uploadedAtt[0].Name != "small.txt" || gc.uploadedAtt[0].ContentBytes != base64.StdEncoding.EncodeToString([]byte("hello")) {
		t.Fatalf("expected only small.txt uploaded, got %+v", gc.uploadedAtt)
	}
	if store.GetLastPollAtForKind("inbox") != 1_700_000_010_000 || store.GetLastPollAt() != 1_700_000_010_000 {
		t.Fatalf("cursors not advanced: inbox=%d global=%d", store.GetLastPollAtForKind("inbox"), store.GetLastPollAt())
	}

	var foundLog bool
	for _, line := range strings.Split(strings.TrimSpace(logBuf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("invalid log json %q: %v", line, err)
		}
		if rec["msg"] == "synced-new-mail" {
			foundLog = true
			if rec["attachments"].(float64) != 1 || rec["attachmentsSkipped"].(float64) != 2 {
				t.Fatalf("expected attachments=1 attachmentsSkipped=2, got %+v", rec)
			}
		}
	}
	if !foundLog {
		t.Fatalf("expected synced-new-mail log, got: %s", logBuf.String())
	}
}

func TestSyncFromMailcomPersistsBeforeAttachmentFailure(t *testing.T) {
	eng, mc, gc, store, _ := newTestDeps(t)
	if err := eng.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	gc.addAttErr = errors.New("graph 500")
	mc.byFolder["INBOX"] = []mailcom.MailMessage{
		{
			Attribute:  mailcom.MailAttribute{MailIdentifier: "m-att-fail", InternalDate: 1_700_000_020_000},
			MailHeader: mailcom.MailHeader{Subject: "With att"},
			Attachments: mailcom.MailAttachments{
				Attachment: []mailcom.MailAttachment{
					{AttachmentURI: "att-1", Filename: "a.txt", EstimatedSize: 2},
				},
			},
		},
	}

	if err := eng.RunCycle(context.Background()); err == nil || !strings.Contains(err.Error(), "graph 500") {
		t.Fatalf("expected graph 500 error, got %v", err)
	}
	if len(gc.created) != 1 || !store.Has("m-att-fail") {
		t.Fatalf("expected message persisted despite attachment error: created=%d has=%v", len(gc.created), store.Has("m-att-fail"))
	}

	// 下一轮恢复后不应重复创建 Outlook 邮件
	gc.addAttErr = nil
	if err := eng.RunCycle(context.Background()); err != nil {
		t.Fatalf("Cycle 2: %v", err)
	}
	if len(gc.created) != 1 {
		t.Fatalf("expected no duplicate creation on retry, got created=%d", len(gc.created))
	}
}

func TestSyncFromMailcomAdvancesCursorForPriorSuccessOnAttachmentFailure(t *testing.T) {
	eng, mc, gc, store, cfg := newTestDeps(t)
	if err := eng.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	store.SetLastPollAt(1_700_000_000_000)

	// 列表按 INTERNALDATE desc 返回，引擎逆序处理：先处理较旧的 m-ok (无附件，成功)，再处理较新的 m-fail (附件上传失败)
	gc.addAttErr = errors.New("graph 503")
	mc.byFolder["INBOX"] = []mailcom.MailMessage{
		{
			Attribute:  mailcom.MailAttribute{MailIdentifier: "m-fail", InternalDate: 1_700_000_020_000},
			MailHeader: mailcom.MailHeader{Subject: "Newer with att"},
			Attachments: mailcom.MailAttachments{
				Attachment: []mailcom.MailAttachment{
					{AttachmentURI: "att-1", Filename: "a.txt", EstimatedSize: 2},
				},
			},
		},
		{
			Attribute:  mailcom.MailAttribute{MailIdentifier: "m-ok", InternalDate: 1_700_000_010_000},
			MailHeader: mailcom.MailHeader{Subject: "Older no att"},
		},
	}

	if err := eng.RunCycle(context.Background()); err == nil || !strings.Contains(err.Error(), "graph 503") {
		t.Fatalf("expected graph 503 error, got %v", err)
	}

	// 前置成功邮件 m-ok 的游标应推进并落盘，同时失败邮件 m-fail 自身已入库但未推进其时间戳
	if got := store.GetLastPollAtForKind("inbox"); got != 1_700_000_010_000 {
		t.Fatalf("expected inbox cursor advanced to 1700000010000, got %d", got)
	}
	if got := store.GetLastPollAt(); got != 1_700_000_010_000 {
		t.Fatalf("expected global cursor advanced to 1700000010000, got %d", got)
	}
	if !store.Has("m-ok") || !store.Has("m-fail") {
		t.Fatalf("expected both messages recorded in state")
	}

	diskStore := state.NewStore(cfg.StatePath)
	if _, err := diskStore.Load(); err != nil {
		t.Fatalf("reload disk state: %v", err)
	}
	if diskStore.GetLastPollAtForKind("inbox") != 1_700_000_010_000 || diskStore.GetLastPollAt() != 1_700_000_010_000 {
		t.Fatalf("expected advanced cursors persisted on disk, got inbox=%d global=%d",
			diskStore.GetLastPollAtForKind("inbox"), diskStore.GetLastPollAt())
	}
}

func TestSyncOutlookDeleteArchiveSpamRestoreAndRead(t *testing.T) {
	eng, mc, gc, store, _ := newTestDeps(t)
	if err := eng.Init(context.Background()); err != nil {
		t.Fatal(err)
	}

	store.Set("m-del", state.Item{OutlookID: "o-del", Status: "active", SourceKind: "inbox", IsRead: false})
	store.Set("m-arch", state.Item{OutlookID: "o-arch", Status: "active", SourceKind: "inbox", IsRead: false})
	store.Set("m-to-spam", state.Item{OutlookID: "o-spam", Status: "active", SourceKind: "inbox", IsRead: false})
	store.Set("m-not-spam", state.Item{OutlookID: "o-nospam", Status: "active", SourceKind: "spam", IsRead: false})
	store.Set("m-restore", state.Item{OutlookID: "o-rest", Status: "active", SourceKind: "trash", IsRead: true})
	store.Set("m-read", state.Item{OutlookID: "o-read", Status: "active", SourceKind: "inbox", IsRead: false})

	gc.scanMap = map[string]graph.MessageState{
		"m-del":      {Status: 200, OutlookID: "o-del", ParentFolderID: "f-deleted", IsRead: true},
		"m-arch":     {Status: 200, OutlookID: "o-arch", ParentFolderID: "f-archive", IsRead: true},
		"m-to-spam":  {Status: 200, OutlookID: "o-spam", ParentFolderID: "f-mailcom-spam", IsRead: false},
		"m-not-spam": {Status: 200, OutlookID: "o-nospam", ParentFolderID: "f-mailcom-inbox", IsRead: false},
		"m-restore":  {Status: 200, OutlookID: "o-rest", ParentFolderID: "f-mailcom-inbox", IsRead: true},
		"m-read":     {Status: 200, OutlookID: "o-read", ParentFolderID: "f-mailcom-inbox", IsRead: true},
	}

	if err := eng.RunCycle(context.Background()); err != nil {
		t.Fatalf("Cycle 1: %v", err)
	}
	if !reflect.DeepEqual(mc.trashed, []string{"m-del"}) {
		t.Fatalf("expected trashed [m-del], got %v", mc.trashed)
	}
	if !reflect.DeepEqual(mc.moved, [][2]string{{"m-arch", "ARCH"}, {"m-restore", "INBOX"}}) {
		t.Fatalf("unexpected mailcom moved: %v", mc.moved)
	}
	if !reflect.DeepEqual(mc.markedSpam, []string{"m-to-spam"}) || !reflect.DeepEqual(mc.markedNotSpam, []string{"m-not-spam"}) {
		t.Fatalf("unexpected spam calls: spam=%v notSpam=%v", mc.markedSpam, mc.markedNotSpam)
	}
	if !reflect.DeepEqual(mc.markedRead, []string{"m-read", "m-restore"}) {
		t.Fatalf("expected markedRead [m-read m-restore], got %v", mc.markedRead)
	}
	if !reflect.DeepEqual(gc.moved, [][2]string{{"o-arch", "f-mailcom-archive"}, {"o-del", "f-mailcom-trash"}}) {
		t.Fatalf("unexpected graph moved: %v", gc.moved)
	}

	delRec, _ := store.Get("m-del")
	if delRec.Status != "active" || delRec.SourceKind != "trash" || delRec.OutlookID != "o-del-moved" {
		t.Fatalf("unexpected m-del state: %+v", delRec)
	}
	archRec, _ := store.Get("m-arch")
	if archRec.Status != "active" || archRec.SourceKind != "archive" || archRec.OutlookID != "o-arch-moved" {
		t.Fatalf("unexpected m-arch state: %+v", archRec)
	}

	// Cycle 2：从 mailcom/Trash 再次删除 -> 双端彻底删除
	gc.scanMap["m-del"] = graph.MessageState{Status: 200, OutlookID: "o-del-moved", ParentFolderID: "f-deleted", IsRead: true}
	if err := eng.RunCycle(context.Background()); err != nil {
		t.Fatalf("Cycle 2: %v", err)
	}
	if !reflect.DeepEqual(mc.purged, []string{"m-del"}) || !reflect.DeepEqual(gc.deleted, []string{"o-del-moved"}) {
		t.Fatalf("permanent delete mismatch: purged=%v deleted=%v", mc.purged, gc.deleted)
	}
	if got, _ := store.Get("m-del"); got.Status != "purged" {
		t.Fatalf("expected m-del status purged, got %+v", got)
	}
}

func TestRestoreFromTrashRestoresReadFlagOnlyWhenRead(t *testing.T) {
	eng, mc, gc, store, _ := newTestDeps(t)
	if err := eng.Init(context.Background()); err != nil {
		t.Fatal(err)
	}

	store.Set("m-trash-read", state.Item{OutlookID: "o-tr-1", Status: "active", SourceKind: "trash", IsRead: true})
	store.Set("m-trash-unread", state.Item{OutlookID: "o-tr-2", Status: "active", SourceKind: "trash", IsRead: false})

	gc.scanMap = map[string]graph.MessageState{
		"m-trash-read":   {Status: 200, OutlookID: "o-tr-1", ParentFolderID: "f-mailcom-inbox", IsRead: true},
		"m-trash-unread": {Status: 200, OutlookID: "o-tr-2", ParentFolderID: "f-mailcom-inbox", IsRead: false},
	}

	if err := eng.RunCycle(context.Background()); err != nil {
		t.Fatalf("RunCycle: %v", err)
	}
	if !reflect.DeepEqual(mc.moved, [][2]string{{"m-trash-read", "INBOX"}, {"m-trash-unread", "INBOX"}}) {
		t.Fatalf("expected both messages restored to INBOX, got %v", mc.moved)
	}
	if !reflect.DeepEqual(mc.markedRead, []string{"m-trash-read"}) {
		t.Fatalf("expected MarkRead called only for read restored item, got %v", mc.markedRead)
	}
}

func TestFolderScanByMailcomIDSurvivesIDRotationAndHealsDeletedItems(t *testing.T) {
	eng, mc, gc, store, _ := newTestDeps(t)
	if err := eng.Init(context.Background()); err != nil {
		t.Fatal(err)
	}

	store.Set("m-rot-arch", state.Item{OutlookID: "old-stale-1", Status: "deleted", SourceKind: "inbox", IsRead: false})
	store.Set("m-rot-del", state.Item{OutlookID: "old-stale-2", Status: "deleted", SourceKind: "inbox", IsRead: false})
	store.Set("m-purged", state.Item{OutlookID: "old-purged", Status: "purged", SourceKind: "trash", IsRead: true})
	store.Set("m-rot-read", state.Item{OutlookID: "old-read", Status: "active", SourceKind: "inbox", IsRead: true})

	gc.scanMap = map[string]graph.MessageState{
		"m-rot-arch": {Status: 200, OutlookID: "new-arch-id", ParentFolderID: "f-archive", IsRead: true},
		"m-rot-del":  {Status: 200, OutlookID: "new-del-id", ParentFolderID: "f-deleted", IsRead: true},
		"m-purged":   {Status: 200, OutlookID: "still-in-del", ParentFolderID: "f-deleted", IsRead: true},
		"m-rot-read": {Status: 200, OutlookID: "new-read-id", ParentFolderID: "f-mailcom-inbox", IsRead: true},
		"m-orphan":   {Status: 200, OutlookID: "orphan-id", ParentFolderID: "f-mailcom-inbox", IsRead: false},
	}

	if err := eng.RunCycle(context.Background()); err != nil {
		t.Fatalf("RunCycle: %v", err)
	}
	if !reflect.DeepEqual(mc.moved, [][2]string{{"m-rot-arch", "ARCH"}}) {
		t.Fatalf("expected archived move, got %v", mc.moved)
	}
	if !reflect.DeepEqual(mc.trashed, []string{"m-rot-del"}) {
		t.Fatalf("expected trashed [m-rot-del], got %v", mc.trashed)
	}
	if len(mc.purged) != 0 {
		t.Fatalf("purged item must not be resurrected, got %v", mc.purged)
	}
	if len(mc.markedRead) != 0 {
		t.Fatalf("rotated ID with unchanged isRead must not call MarkRead, got %v", mc.markedRead)
	}
	if !reflect.DeepEqual(gc.moved, [][2]string{{"new-arch-id", "f-mailcom-archive"}, {"new-del-id", "f-mailcom-trash"}}) {
		t.Fatalf("unexpected graph moved: %v", gc.moved)
	}
	if got, _ := store.Get("m-rot-arch"); got.Status != "active" || got.SourceKind != "archive" || got.OutlookID != "new-arch-id-moved" {
		t.Fatalf("unexpected m-rot-arch: %+v", got)
	}
	if got, _ := store.Get("m-rot-del"); got.Status != "active" || got.SourceKind != "trash" || got.OutlookID != "new-del-id-moved" {
		t.Fatalf("unexpected m-rot-del: %+v", got)
	}
	if got, _ := store.Get("m-rot-read"); got.OutlookID != "new-read-id" {
		t.Fatalf("expected rotated outlookId healed, got %+v", got)
	}
}

func TestSyncMailcomReadFlagBackToOutlookRespectsOutlookPrecedence(t *testing.T) {
	eng, mc, gc, store, _ := newTestDeps(t)
	if err := eng.Init(context.Background()); err != nil {
		t.Fatal(err)
	}

	store.Set("m1", state.Item{OutlookID: "o1", Status: "active", SourceKind: "inbox", IsRead: false})
	store.Set("m2", state.Item{OutlookID: "o2", Status: "active", SourceKind: "inbox", IsRead: true})
	gc.scanMap = map[string]graph.MessageState{
		"m1": {Status: 200, OutlookID: "o1", ParentFolderID: "f-mailcom-inbox", IsRead: false},
		"m2": {Status: 200, OutlookID: "o2", ParentFolderID: "f-mailcom-inbox", IsRead: false}, // Outlook 刚改未读，应优先
	}
	mc.byFolder["INBOX"] = []mailcom.MailMessage{
		{Attribute: mailcom.MailAttribute{MailIdentifier: "m1", Read: true}},
		{Attribute: mailcom.MailAttribute{MailIdentifier: "m2", Read: true}},
	}

	if err := eng.RunCycle(context.Background()); err != nil {
		t.Fatalf("RunCycle: %v", err)
	}
	if !reflect.DeepEqual(mc.markedUnread, []string{"m2"}) {
		t.Fatalf("expected m2 marked unread on mail.com, got %v", mc.markedUnread)
	}
	if len(gc.readPatches) != 1 || gc.readPatches[0].id != "o1" || !gc.readPatches[0].isRead {
		t.Fatalf("expected only o1 patched read on Outlook, got %+v", gc.readPatches)
	}
}

func TestSyncFromMailcomSkipsReverseReadSyncForTrash(t *testing.T) {
	eng, mc, gc, store, _ := newTestDeps(t)
	if err := eng.Init(context.Background()); err != nil {
		t.Fatal(err)
	}

	// 已读邮件在 Trash 内；mail.com MoveToTrash 后服务端返回 read=false，不应反向将 Outlook 标回未读
	store.Set("m-trash-read", state.Item{
		OutlookID:      "o-trash-1",
		Status:         "active",
		SourceKind:     "trash",
		SourceFolderID: "TRASH",
		IsRead:         true,
	})
	gc.scanMap = map[string]graph.MessageState{
		"m-trash-read": {Status: 200, OutlookID: "o-trash-1", ParentFolderID: "f-mailcom-trash", IsRead: true},
	}
	mc.byFolder["TRASH"] = []mailcom.MailMessage{
		{Attribute: mailcom.MailAttribute{MailIdentifier: "m-trash-read", Read: false}},
	}

	if err := eng.RunCycle(context.Background()); err != nil {
		t.Fatalf("RunCycle: %v", err)
	}
	if len(gc.readPatches) != 0 {
		t.Fatalf("expected no reverse SetRead for trash items, got %+v", gc.readPatches)
	}
	if got, _ := store.Get("m-trash-read"); !got.IsRead {
		t.Fatalf("expected trash item IsRead to remain true, got %+v", got)
	}
}

func TestProcessOutboxRelayEscapeAndBounce(t *testing.T) {
	eng, mc, gc, store, cfg := newTestDeps(t)
	if err := eng.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	var logBuf bytes.Buffer
	eng.logger = slog.New(slog.NewJSONHandler(&logBuf, nil))

	gc.outbox = []graph.OutboxMessage{
		{
			ID:             "outbox-ok",
			Subject:        "Test",
			Body:           graph.MessageBody{ContentType: "html", Content: "<p>Hello</p>"},
			ToRecipients:   []graph.Recipient{{EmailAddress: graph.EmailAddress{Address: "dest@example.com"}}},
			HasAttachments: true,
		},
		{
			ID:           "outbox-text",
			Subject:      "Plain",
			Body:         graph.MessageBody{ContentType: "text", Content: "a < b & c > d"},
			ToRecipients: []graph.Recipient{{EmailAddress: graph.EmailAddress{Address: "plain@example.com"}}},
		},
		{
			ID:           "outbox-empty",
			Subject:      "No To",
			Body:         graph.MessageBody{ContentType: "text", Content: "oops"},
			ToRecipients: []graph.Recipient{},
		},
	}
	gc.attachments["outbox-ok"] = []graph.MessageAttachment{
		{ODataType: "#microsoft.graph.fileAttachment", Name: "a.txt", ContentType: "text/plain", ContentBytes: base64.StdEncoding.EncodeToString([]byte("abc"))},
		{ODataType: "#microsoft.graph.itemAttachment", Name: "ignored", ContentBytes: "YWJj"},
	}

	if err := eng.RunCycle(context.Background()); err != nil {
		t.Fatalf("Cycle 1: %v", err)
	}
	if len(mc.sent) != 2 {
		t.Fatalf("expected 2 sent emails, got %d", len(mc.sent))
	}
	if mc.sent[0].From != "me@mail.com" || len(mc.sent[0].Attachments) != 1 || string(mc.sent[0].Attachments[0].Data) != "abc" {
		t.Fatalf("unexpected first sent payload: %+v", mc.sent[0])
	}
	if mc.sent[1].HTMLBody != "<pre>a &lt; b &amp; c &gt; d</pre>" {
		t.Fatalf("plain body not HTML-escaped: %q", mc.sent[1].HTMLBody)
	}
	if !reflect.DeepEqual(gc.deleted, []string{"outbox-ok", "outbox-text"}) {
		t.Fatalf("expected sent outbox items deleted, got %v", gc.deleted)
	}
	if !reflect.DeepEqual(gc.moved, [][2]string{{"outbox-empty", "f-mailcom-drafts"}}) {
		t.Fatalf("expected empty draft bounced to Drafts, got %v", gc.moved)
	}
	if store.HasFailedOutboxID("outbox-empty") || store.HasFailedOutboxID("outbox-empty-moved") {
		t.Fatalf("draft successfully moved back to Drafts must not be recorded in failedOutboxIds")
	}

	// Send 失败但成功退回 Drafts 时：不写入 failedOutboxIds，且记录 Graph error code
	gc.listAttErr = &graph.APIError{
		Status: http.StatusTooManyRequests,
		Method: http.MethodGet,
		Path:   "/me/messages/outbox-fail/attachments",
		Code:   "ApplicationThrottled",
	}
	gc.outbox = []graph.OutboxMessage{
		{
			ID:             "outbox-fail",
			HasAttachments: true,
			ToRecipients:   []graph.Recipient{{EmailAddress: graph.EmailAddress{Address: "x@example.com"}}},
		},
	}
	if err := eng.RunCycle(context.Background()); err != nil {
		t.Fatalf("Cycle 2: %v", err)
	}
	if store.HasFailedOutboxID("outbox-fail") || store.HasFailedOutboxID("outbox-fail-moved") {
		t.Fatalf("successfully bounced draft must not be recorded in failedOutboxIds")
	}
	if !strings.Contains(logBuf.String(), `"msg":"outbox-send-failed"`) || !strings.Contains(logBuf.String(), `"code":"ApplicationThrottled"`) {
		t.Fatalf("expected outbox-send-failed log with Graph error code, got: %s", logBuf.String())
	}

	// 移回 Drafts 也失败（草稿滞留 Outbox）时：写入 failedOutboxIds 并持久化，重启后仍跳过
	gc.listAttErr = nil
	mc.sendErr = errors.New("smtp relay down")
	gc.moveErr = errors.New("graph move failed")
	gc.outbox = []graph.OutboxMessage{
		{
			ID:           "outbox-stuck",
			ToRecipients: []graph.Recipient{{EmailAddress: graph.EmailAddress{Address: "x@example.com"}}},
		},
	}
	if err := eng.RunCycle(context.Background()); err != nil {
		t.Fatalf("Cycle 3: %v", err)
	}
	if !store.HasFailedOutboxID("outbox-stuck") {
		t.Fatalf("expected stuck outbox draft recorded in persisted skip set")
	}

	// 模拟进程重启：重新加载 state.json 并构造新 Engine
	reloadedStore := state.NewStore(cfg.StatePath)
	restartedEng := NewEngine(cfg, mc, gc, reloadedStore, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	if err := restartedEng.Init(context.Background()); err != nil {
		t.Fatalf("restarted Init: %v", err)
	}
	mc.sendErr = nil
	prevSent := len(mc.sent)
	if err := restartedEng.RunCycle(context.Background()); err != nil {
		t.Fatalf("Cycle 4 after restart: %v", err)
	}
	if len(mc.sent) != prevSent {
		t.Fatalf("persisted stuck outbox draft must not be re-processed after restart")
	}
}

func TestOutboxSentButDeleteFailedLogsDistinctEventAndBounces(t *testing.T) {
	eng, mc, gc, store, _ := newTestDeps(t)
	if err := eng.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	var logBuf bytes.Buffer
	eng.logger = slog.New(slog.NewJSONHandler(&logBuf, nil))

	gc.deleteErr = &graph.APIError{
		Status: http.StatusServiceUnavailable,
		Method: http.MethodDelete,
		Path:   "/me/messages/ob-del-fail",
		Code:   "ServiceUnavailable",
	}
	gc.outbox = []graph.OutboxMessage{
		{
			ID:           "ob-del-fail",
			ToRecipients: []graph.Recipient{{EmailAddress: graph.EmailAddress{Address: "to@example.com"}}},
		},
	}

	if err := eng.RunCycle(context.Background()); err != nil {
		t.Fatalf("RunCycle: %v", err)
	}
	if len(mc.sent) != 1 {
		t.Fatalf("expected 1 sent email, got %d", len(mc.sent))
	}
	if !reflect.DeepEqual(gc.moved, [][2]string{{"ob-del-fail", "f-mailcom-drafts"}}) {
		t.Fatalf("expected bounced to Drafts, got %v", gc.moved)
	}
	if store.HasFailedOutboxID("ob-del-fail") || store.HasFailedOutboxID("ob-del-fail-moved") {
		t.Fatalf("draft successfully moved out of Outbox must not be recorded in failedOutboxIds")
	}
	if !strings.Contains(logBuf.String(), `"msg":"outbox-sent-delete-failed"`) ||
		!strings.Contains(logBuf.String(), `"code":"ServiceUnavailable"`) {
		t.Fatalf("expected outbox-sent-delete-failed log with code, got: %s", logBuf.String())
	}
	if strings.Contains(logBuf.String(), `"msg":"outbox-send-failed"`) {
		t.Fatalf("must not log outbox-send-failed when Send succeeded: %s", logBuf.String())
	}
}

func TestOutboxSentDeleteAndMoveFailedPersistsImmediately(t *testing.T) {
	eng, mc, gc, _, cfg := newTestDeps(t)
	if err := eng.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	var logBuf bytes.Buffer
	eng.logger = slog.New(slog.NewJSONHandler(&logBuf, nil))

	gc.deleteErr = &graph.APIError{
		Status: http.StatusServiceUnavailable,
		Method: http.MethodDelete,
		Path:   "/me/messages/ob-stuck-sent",
		Code:   "ServiceUnavailable",
	}
	gc.moveErr = errors.New("graph move 503")
	gc.scanErr = errors.New("simulated mid-cycle failure before RunCycle end")
	gc.outbox = []graph.OutboxMessage{
		{
			ID:           "ob-stuck-sent",
			ToRecipients: []graph.Recipient{{EmailAddress: graph.EmailAddress{Address: "to@example.com"}}},
		},
	}

	if err := eng.RunCycle(context.Background()); err == nil || !strings.Contains(err.Error(), "simulated mid-cycle failure") {
		t.Fatalf("expected mid-cycle scan error, got %v", err)
	}
	if len(mc.sent) != 1 {
		t.Fatalf("expected 1 sent email, got %d", len(mc.sent))
	}

	// 验证在 processOutbox 内已立即原子落盘，而非依赖 RunCycle 末尾保存
	diskStore := state.NewStore(cfg.StatePath)
	if _, err := diskStore.Load(); err != nil {
		t.Fatalf("reload disk state: %v", err)
	}
	if !diskStore.HasFailedOutboxID("ob-stuck-sent") {
		t.Fatalf("expected ob-stuck-sent persisted immediately to state.json")
	}
	if !strings.Contains(logBuf.String(), `"msg":"outbox-sent-delete-failed"`) ||
		!strings.Contains(logBuf.String(), `"code":"ServiceUnavailable"`) {
		t.Fatalf("expected outbox-sent-delete-failed log with code, got: %s", logBuf.String())
	}
}

func TestSafePrefixUTF8(t *testing.T) {
	if got := safePrefix("你好世界测试邮件", 3); got != "你好世" {
		t.Fatalf("expected 3 runes '你好世', got %q", got)
	}
	if got := safePrefix("abcdef1234", 8); got != "abcdef12" {
		t.Fatalf("expected ASCII prefix 'abcdef12', got %q", got)
	}
	if got := safePrefix("abc", 0); got != "" {
		t.Fatalf("expected empty string for n=0, got %q", got)
	}
}

func TestSafeTrashAndPermanentDeleteTolerate404(t *testing.T) {
	eng, mc, _, _, _ := newTestDeps(t)
	ctx := context.Background()

	mc.moveToTrashFn = func(id string) (mailcom.BatchUpdateResult, error) {
		return mailcom.BatchUpdateResult{id: {Status: 404}}, nil
	}
	if err := eng.safeTrashOnMailcom(ctx, "gone-map"); err != nil {
		t.Fatalf("expected map 404 tolerated, got %v", err)
	}
	mc.moveToTrashFn = func(string) (mailcom.BatchUpdateResult, error) {
		return nil, &mailcom.APIError{Status: 404, Method: "POST", URL: "/MailBatchUpdate"}
	}
	if err := eng.safeTrashOnMailcom(ctx, "gone-http"); err != nil {
		t.Fatalf("expected HTTP 404 tolerated, got %v", err)
	}
	mc.moveToTrashFn = func(string) (mailcom.BatchUpdateResult, error) {
		return nil, &mailcom.APIError{Status: 500, Method: "POST", URL: "/MailBatchUpdate"}
	}
	if err := eng.safeTrashOnMailcom(ctx, "err-500"); err == nil {
		t.Fatal("expected 500 error propagated")
	}

	mc.deletePermFn = func(string) error {
		return &mailcom.APIError{Status: 404, Method: "POST", URL: "/MailBatchDelete"}
	}
	if err := eng.safePermanentDeleteOnMailcom(ctx, "gone-perm"); err != nil {
		t.Fatalf("expected permanent delete 404 tolerated, got %v", err)
	}
}

func TestRunMailcomBatchActionTolerates404AndPropagatesOthers(t *testing.T) {
	eng, _, _, _, _ := newTestDeps(t)
	ctx := context.Background()

	// per-item 404 should be tolerated (e.g. archived in Outlook after deleted on mail.com)
	if err := eng.runMailcomBatchAction(ctx, "17981980", "archive", "inbox", func(_ context.Context, id string) (mailcom.BatchUpdateResult, error) {
		return mailcom.BatchUpdateResult{id: {Status: 404}}, nil
	}); err != nil {
		t.Fatalf("expected per-item 404 tolerated, got %v", err)
	}

	// HTTP 404 should be tolerated
	if err := eng.runMailcomBatchAction(ctx, "17981981", "mark-read", "inbox", func(context.Context, string) (mailcom.BatchUpdateResult, error) {
		return nil, &mailcom.APIError{Status: 404, Method: "POST", URL: "/MailBatchUpdate"}
	}); err != nil {
		t.Fatalf("expected HTTP 404 tolerated, got %v", err)
	}

	// per-item 500 must still fail with Status populated
	err := eng.runMailcomBatchAction(ctx, "17981982", "mark-spam", "inbox", func(_ context.Context, id string) (mailcom.BatchUpdateResult, error) {
		return mailcom.BatchUpdateResult{id: {Status: 500}}, nil
	})
	var mcErr *mailcom.MailComError
	if !errors.As(err, &mcErr) || mcErr.Status != 500 || errorStatus(err) != 500 {
		t.Fatalf("expected *mailcom.MailComError with Status=500, got %v", err)
	}

	// key mismatch must still fail loudly
	err = eng.runMailcomBatchAction(ctx, "17981983", "archive", "inbox", func(context.Context, string) (mailcom.BatchUpdateResult, error) {
		return mailcom.BatchUpdateResult{"other": {Status: 404}}, nil
	})
	if err == nil {
		t.Fatal("expected key mismatch with status 404 to fail")
	}
}

func TestArchiveAlreadyArchivedRedirectsOutOfBuiltinArchive(t *testing.T) {
	eng, mc, gc, store, _ := newTestDeps(t)
	if err := eng.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	store.Set("m-arch-again", state.Item{
		OutlookID:      "o-arch-old",
		Status:         "active",
		SourceKind:     "archive",
		SourceFolderID: "ARCH",
		IsRead:         true,
	})
	gc.scanMap["m-arch-again"] = graph.MessageState{
		Status:         200,
		OutlookID:      "o-arch-builtin",
		ParentFolderID: "f-archive",
		IsRead:         true,
	}

	if err := eng.RunCycle(context.Background()); err != nil {
		t.Fatalf("RunCycle: %v", err)
	}
	if len(mc.moved) != 0 {
		t.Fatalf("must not call mailcom MoveToFolder again when already archive, got %+v", mc.moved)
	}
	if !reflect.DeepEqual(gc.moved, [][2]string{{"o-arch-builtin", "f-mailcom-archive"}}) {
		t.Fatalf("expected redirect to mailcom/Archive, got %v", gc.moved)
	}
	got, _ := store.Get("m-arch-again")
	if got.OutlookID != "o-arch-builtin-moved" || got.SourceKind != "archive" {
		t.Fatalf("unexpected updated item: %+v", got)
	}
}

// --- runner.go ---

type fakeRunner struct {
	errs      []error
	calls     int
	refreshes int
	saved     int
	cancelAt  int
	cancel    context.CancelFunc
}

func (r *fakeRunner) Init(context.Context) error                  { return nil }
func (r *fakeRunner) RefreshMailcomFolders(context.Context) error { r.refreshes++; return nil }
func (r *fakeRunner) SaveState() error                            { r.saved++; return nil }
func (r *fakeRunner) RunCycle(context.Context) error {
	idx := r.calls
	r.calls++
	if r.cancelAt > 0 && r.calls == r.cancelAt && r.cancel != nil {
		r.cancel()
	}
	if idx < len(r.errs) {
		return r.errs[idx]
	}
	return nil
}

func TestCalcBackoffBounds(t *testing.T) {
	if got := calcBackoff(15*time.Second, 0, -10*time.Second); got != 10*time.Second {
		t.Fatalf("floor failed: %v", got)
	}
	if got := calcBackoff(15*time.Second, 1, 0); got != 30*time.Second {
		t.Fatalf("exp 1 failed: %v", got)
	}
	if got := calcBackoff(15*time.Second, 6, 0); got != 240*time.Second {
		t.Fatalf("exponent clamped at 4 failed: %v", got)
	}
	if got := calcBackoff(30*time.Second, 4, 0); got != 300*time.Second {
		t.Fatalf("300s cap failed: %v", got)
	}
}

func TestRunnerAlertsRecoveryFolderRefreshAndGracefulShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var alerts []alertPayload
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var p alertPayload
		_ = json.NewDecoder(r.Body).Decode(&p)
		alerts = append(alerts, p)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("ok"))}, nil
	})}

	cfg := &config.Config{
		Version:              "0.6.2",
		SyncInterval:         15 * time.Second,
		IncludeCustomFolders: true,
		AlertWebhookURL:      "https://hooks.example.com/alert",
	}
	fr := &fakeRunner{
		errs: []error{
			errors.New("err1"),
			errors.New("err2"),
			errors.New("err3"),                               // 连续 3 次 -> 触发异常告警
			&graph.APIError{Status: http.StatusUnauthorized}, // 已 alerted -> 去重不重复发
			nil,                                              // 恢复 -> 发送恢复通知
			context.Canceled,                                 // 退出时 cancel -> 不计失败不告警
		},
		cancelAt: 6,
		cancel:   cancel,
	}

	var waits []time.Duration
	now := time.Unix(1_700_000_000, 0)
	nowFn := func() time.Time {
		now = now.Add(6 * time.Minute) // 每轮推进 6 分钟，触发自定义文件夹刷新
		return now
	}
	sleepFn := func(c context.Context, d time.Duration) error {
		waits = append(waits, d)
		return c.Err()
	}

	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	if err := runLoop(ctx, cfg, logger, fr, hc, nowFn, sleepFn, func() time.Duration { return 0 }); err != nil {
		t.Fatalf("runLoop: %v", err)
	}

	if len(alerts) != 2 || alerts[0].Source != "mailcom-outlook-sync" || !strings.Contains(alerts[0].Title, "异常") || !strings.Contains(alerts[1].Title, "恢复") {
		t.Fatalf("unexpected alerts: %+v", alerts)
	}
	if fr.refreshes < 5 || fr.saved != 1 {
		t.Fatalf("expected refreshes>=5 and saved=1, got refreshes=%d saved=%d", fr.refreshes, fr.saved)
	}
	wantWaits := []time.Duration{
		30 * time.Second,
		60 * time.Second,
		120 * time.Second,
		240 * time.Second,
		15 * time.Second,
	}
	if !reflect.DeepEqual(waits, wantWaits) {
		t.Fatalf("unexpected backoff waits: got %v want %v", waits, wantWaits)
	}
}

func TestRunnerSyncCycleFailedLogsGraphErrorCode(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := &config.Config{
		Version:      "0.6.2",
		SyncInterval: 15 * time.Second,
	}
	fr := &fakeRunner{
		errs: []error{
			&graph.APIError{
				Status: http.StatusTooManyRequests,
				Method: http.MethodPost,
				Path:   "/$batch",
				Code:   "ApplicationThrottled",
			},
		},
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	sleepFn := func(context.Context, time.Duration) error {
		cancel()
		return context.Canceled
	}

	if err := runLoop(ctx, cfg, logger, fr, nil, time.Now, sleepFn, func() time.Duration { return 0 }); err != nil {
		t.Fatalf("runLoop: %v", err)
	}

	var found bool
	for _, line := range strings.Split(strings.TrimSpace(logBuf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("invalid log json %q: %v", line, err)
		}
		if rec["msg"] == "sync-cycle-failed" {
			found = true
			if rec["status"].(float64) != http.StatusTooManyRequests || rec["code"] != "ApplicationThrottled" {
				t.Fatalf("expected status=429 and code=ApplicationThrottled, got %+v", rec)
			}
		}
	}
	if !found {
		t.Fatalf("expected sync-cycle-failed log, got: %s", logBuf.String())
	}
}
