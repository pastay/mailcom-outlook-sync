package syncer

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"mailcom-outlook-sync/internal/config"
	"mailcom-outlook-sync/internal/graph"
	"mailcom-outlook-sync/internal/mailcom"
	"mailcom-outlook-sync/internal/state"
)

const (
	MaxSimpleAttachmentBytes int64 = 3 * 1024 * 1024
	defaultFolderScanTop           = 100
	defaultMailcomListAmount       = 50
	fileAttachmentODataType        = "#microsoft.graph.fileAttachment"
)

var (
	excludedFolderTypes = map[string]struct{}{
		"TRASH":  {},
		"DRAFTS": {},
		"OUTBOX": {},
		"SENT":   {},
		"SPAM":   {},
	}
	htmlEscaper = strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
	)
	standardSubfolders = []string{"Inbox", "Sent", "Drafts", "Outbox", "Spam", "Archive", "Trash"}
)

type outboxSentDeleteError struct {
	err error
}

func (e *outboxSentDeleteError) Error() string { return e.err.Error() }
func (e *outboxSentDeleteError) Unwrap() error { return e.err }

type MailcomAPI interface {
	Login(ctx context.Context) (*mailcom.TokenSession, error)
	ListFolders(ctx context.Context) ([]mailcom.Folder, error)
	CreateFolder(ctx context.Context, name, folderType string) (*mailcom.Folder, error)
	ListByFolder(ctx context.Context, folderID string, opts mailcom.ListMailOptions) (*mailcom.MessagesResponse, error)
	GetBody(ctx context.Context, mailID string) (string, error)
	DownloadAttachment(ctx context.Context, mailID, attachmentID string) (*mailcom.DownloadedAttachment, error)
	Send(ctx context.Context, input mailcom.SendMailInput) (*mailcom.SubmissionResult, error)
	MarkRead(ctx context.Context, mailID string) (mailcom.BatchUpdateResult, error)
	MarkUnread(ctx context.Context, mailID string) (mailcom.BatchUpdateResult, error)
	MarkSpam(ctx context.Context, mailID string) (mailcom.BatchUpdateResult, error)
	MarkNotSpam(ctx context.Context, mailID string) (mailcom.BatchUpdateResult, error)
	MoveToTrash(ctx context.Context, mailID string) (mailcom.BatchUpdateResult, error)
	MoveToFolder(ctx context.Context, mailID, folderID string) (mailcom.BatchUpdateResult, error)
	DeletePermanent(ctx context.Context, mailID string) error
}

type GraphAPI interface {
	EnsureStandardFolders(ctx context.Context, targetFolderName string) (graph.StandardFolders, error)
	ListOutboxMessages(ctx context.Context, folderID string) ([]graph.OutboxMessage, error)
	ListMessageAttachments(ctx context.Context, messageID string) ([]graph.MessageAttachment, error)
	MoveMessage(ctx context.Context, messageID, destinationFolderID string) (*graph.MessageRef, error)
	DeleteMessage(ctx context.Context, messageID string) error
	CreateReceivedMessage(ctx context.Context, input graph.CreateReceivedMessageInput) (*graph.MessageRef, error)
	AddFileAttachment(ctx context.Context, messageID string, att graph.FileAttachmentInput) error
	SetRead(ctx context.Context, messageID string, isRead bool) error
	ScanTaggedMessagesByFolders(ctx context.Context, folderIDs []string, top int) (map[string]graph.MessageState, error)
}

type StateStore interface {
	Load() (state.Data, error)
	Save() error
	Get(mailcomID string) (state.Item, bool)
	Has(mailcomID string) bool
	Set(mailcomID string, record state.Item)
	ActiveItems() []state.ActiveItem
	HasFailedOutboxID(outlookID string) bool
	AddFailedOutboxID(outlookID string)
	GetLastPollAt() int64
	SetLastPollAt(timestamp int64)
	GetLastPollAtForKind(kind string) int64
	SetLastPollAtForKind(kind string, timestamp int64)
	OverrideLastPollAtForKind(kind string, timestamp int64)
	SetFolderIDs(folders map[string]string)
}

type monitoredSource struct {
	folderID        string
	kind            string
	outlookFolderID string
}

type Engine struct {
	cfg     *config.Config
	mailcom MailcomAPI
	graph   GraphAPI
	store   StateStore
	logger  *slog.Logger
	now     func() time.Time

	folders                graph.StandardFolders
	mailcomInboxFolderID   string
	mailcomSentFolderID    string
	mailcomSpamFolderID    string
	mailcomTrashFolderID   string
	mailcomArchiveFolderID string
	monitoredSources       []monitoredSource
}

func NewEngine(cfg *config.Config, mc MailcomAPI, gc GraphAPI, store StateStore, logger *slog.Logger) *Engine {
	if logger == nil {
		logger = config.NewJSONLogger(cfg.Version)
	}
	return &Engine{
		cfg:     cfg,
		mailcom: mc,
		graph:   gc,
		store:   store,
		logger:  logger,
		now:     time.Now,
	}
}

func (e *Engine) Init(ctx context.Context) error {
	if _, err := e.store.Load(); err != nil {
		return err
	}
	if _, err := e.mailcom.Login(ctx); err != nil {
		return err
	}
	folders, err := e.graph.EnsureStandardFolders(ctx, e.cfg.OutlookFolderName)
	if err != nil {
		return err
	}
	e.folders = folders
	e.store.SetFolderIDs(folders.ToMap())

	if err := e.RefreshMailcomFolders(ctx); err != nil {
		return err
	}

	if e.store.GetLastPollAt() == 0 {
		var startFrom int64
		if e.cfg.InitialLookback > 0 {
			startFrom = clampNonNegative(e.now().UnixMilli() - e.cfg.InitialLookback.Milliseconds())
		}
		e.store.SetLastPollAt(startFrom)
	}
	for kind, lookback := range e.cfg.FolderLookback {
		var overrideCutoff int64
		if lookback > 0 {
			overrideCutoff = clampNonNegative(e.now().UnixMilli() - lookback.Milliseconds())
		}
		e.store.OverrideLastPollAtForKind(kind, overrideCutoff)
	}

	if err := e.store.Save(); err != nil {
		return err
	}

	e.logger.Info("sync-initialized",
		"outlookFolder", e.cfg.OutlookFolderName,
		"outlookSubfolders", standardSubfolders,
		"mailcomArchiveFolder", e.cfg.MailcomArchiveFolderName,
		"monitoredFolders", len(e.monitoredSources),
	)
	return nil
}

func (e *Engine) RefreshMailcomFolders(ctx context.Context) error {
	listed, err := e.mailcom.ListFolders(ctx)
	if err != nil {
		return err
	}
	rawFolders := make([]mailcom.Folder, 0)
	for _, f := range mailcom.FlattenFolders(listed) {
		if f.FolderIdentifier != "" {
			rawFolders = append(rawFolders, f)
		}
	}

	var inboxID, sentID, spamID, trashID, archiveID string
	wantArchive := strings.ToLower(strings.TrimSpace(e.cfg.MailcomArchiveFolderName))

	for _, f := range rawFolders {
		fType := strings.ToUpper(strings.TrimSpace(f.Attribute.FolderType))
		switch fType {
		case "INBOX":
			if inboxID == "" {
				inboxID = f.FolderIdentifier
			}
		case "SENT":
			if sentID == "" {
				sentID = f.FolderIdentifier
			}
		case "SPAM":
			if spamID == "" {
				spamID = f.FolderIdentifier
			}
		case "TRASH":
			if trashID == "" {
				trashID = f.FolderIdentifier
			}
		}

		name := strings.TrimSpace(f.Attribute.FolderName)
		if name == "" {
			name = strings.TrimSpace(f.Attribute.FolderFullname)
		}
		if archiveID == "" && strings.ToLower(name) == wantArchive {
			archiveID = f.FolderIdentifier
		}
	}

	if inboxID == "" {
		return errors.New("mail.com INBOX folder not found")
	}
	if archiveID == "" {
		created, err := e.mailcom.CreateFolder(ctx, e.cfg.MailcomArchiveFolderName, "USER_DEFINED")
		if err != nil {
			return err
		}
		archiveID = created.FolderIdentifier
		e.logger.Info("mailcom-archive-created", "name", e.cfg.MailcomArchiveFolderName)
	}

	e.mailcomInboxFolderID = inboxID
	e.mailcomSentFolderID = sentID
	e.mailcomSpamFolderID = spamID
	e.mailcomTrashFolderID = trashID
	e.mailcomArchiveFolderID = archiveID

	inboxTargetID := e.folders.InboxChildID
	if inboxTargetID == "" {
		inboxTargetID = e.folders.TargetID
	}

	sources := []monitoredSource{
		{folderID: inboxID, kind: "inbox", outlookFolderID: inboxTargetID},
	}
	if sentID != "" && e.folders.SentChildID != "" {
		sources = append(sources, monitoredSource{folderID: sentID, kind: "sent", outlookFolderID: e.folders.SentChildID})
	}
	if spamID != "" && e.folders.SpamID != "" {
		sources = append(sources, monitoredSource{folderID: spamID, kind: "spam", outlookFolderID: e.folders.SpamID})
	}
	if archiveID != "" && e.folders.ArchiveChildID != "" {
		sources = append(sources, monitoredSource{folderID: archiveID, kind: "archive", outlookFolderID: e.folders.ArchiveChildID})
	}
	if trashID != "" && e.folders.TrashChildID != "" {
		sources = append(sources, monitoredSource{folderID: trashID, kind: "trash", outlookFolderID: e.folders.TrashChildID})
	}

	if e.cfg.IncludeCustomFolders {
		for _, f := range rawFolders {
			id := f.FolderIdentifier
			if id == inboxID || id == sentID || id == archiveID || id == spamID || id == trashID {
				continue
			}
			fType := strings.ToUpper(strings.TrimSpace(f.Attribute.FolderType))
			if _, excluded := excludedFolderTypes[fType]; excluded {
				continue
			}
			sources = append(sources, monitoredSource{folderID: id, kind: "inbox", outlookFolderID: inboxTargetID})
		}
	}

	e.monitoredSources = sources
	return nil
}

func (e *Engine) SaveState() error {
	return e.store.Save()
}

// RunCycle 单轮同步顺序：Outbox 代发 -> Outlook 回写 mail.com -> mail.com 拉取至 Outlook。
func (e *Engine) RunCycle(ctx context.Context) error {
	dirty := false

	// 0. 显式 Outbox 代发队列（由用户从 mailcom/Drafts 移入 mailcom/Outbox 触发）
	outboxDirty, err := e.processOutbox(ctx)
	dirty = dirty || outboxDirty
	if err != nil {
		if dirty {
			_ = e.store.Save()
		}
		return err
	}

	outlookChangedIDs := make(map[string]struct{})

	// 1. Outlook -> mail.com（删除重定向/彻底删除、归档、Spam、恢复、已读、ID 轮换自愈）
	outlookDirty, err := e.syncFromOutlook(ctx, outlookChangedIDs)
	dirty = dirty || outlookDirty
	if err != nil {
		if dirty {
			_ = e.store.Save()
		}
		return err
	}

	// 2. mail.com -> Outlook（新邮件及附件 + 反向已读状态）
	mailcomDirty, err := e.syncFromMailcom(ctx, outlookChangedIDs)
	dirty = dirty || mailcomDirty
	if err != nil {
		if dirty {
			_ = e.store.Save()
		}
		return err
	}

	if dirty {
		return e.store.Save()
	}
	return nil
}

func (e *Engine) processOutbox(ctx context.Context) (bool, error) {
	if e.folders.OutboxChildID == "" {
		return false, nil
	}
	messages, err := e.graph.ListOutboxMessages(ctx, e.folders.OutboxChildID)
	if err != nil {
		return false, err
	}
	if len(messages) == 0 {
		return false, nil
	}

	dirty := false
	for _, msg := range messages {
		if msg.ID == "" {
			continue
		}
		if e.store.HasFailedOutboxID(msg.ID) {
			continue
		}

		to := extractRecipientEmails(msg.ToRecipients)
		cc := extractRecipientEmails(msg.CcRecipients)
		bcc := extractRecipientEmails(msg.BccRecipients)

		if len(to) == 0 && len(cc) == 0 && len(bcc) == 0 {
			e.logger.Warn("outbox-skipped-no-recipient", "outlookIdPrefix", safePrefix(msg.ID, 8))
			if e.bounceOutboxToDrafts(ctx, msg.ID) {
				dirty = true
			}
			continue
		}

		if err := e.relayOutboxMessage(ctx, msg, to, cc, bcc); err != nil {
			var delErr *outboxSentDeleteError
			isSentDeleteErr := errors.As(err, &delErr)
			logErr := err
			eventName := "outbox-send-failed"
			if isSentDeleteErr {
				logErr = delErr.err
				eventName = "outbox-sent-delete-failed"
			}
			attrs := []any{
				"outlookIdPrefix", safePrefix(msg.ID, 8),
				"errorType", errorType(logErr),
				"status", errorStatus(logErr),
			}
			if code := errorCode(logErr); code != "" {
				attrs = append(attrs, "code", code)
			}
			e.logger.Error(eventName, attrs...)

			// 无论 Send 失败还是发后删草稿失败，均尝试退回 Drafts；仅当移回失败（仍滞留 Outbox）时写入跳过集。
			if e.bounceOutboxToDrafts(ctx, msg.ID) {
				dirty = true
				if isSentDeleteErr {
					// 邮件已发出但删草稿和移回 Drafts 均失败：立即落盘，缩小强杀/OOM 导致重启重发的窗口。
					if saveErr := e.store.Save(); saveErr != nil {
						e.logger.Error("outbox-failed-state-save-failed",
							"outlookIdPrefix", safePrefix(msg.ID, 8),
							"errorType", errorType(saveErr),
						)
					} else {
						dirty = false
					}
				}
			}
			continue
		}
	}
	return dirty, nil
}

func (e *Engine) relayOutboxMessage(ctx context.Context, msg graph.OutboxMessage, to, cc, bcc []string) error {
	attachments := make([]mailcom.AttachmentInput, 0)
	if msg.HasAttachments {
		rawAtts, err := e.graph.ListMessageAttachments(ctx, msg.ID)
		if err != nil {
			return err
		}
		for _, att := range rawAtts {
			if att.ODataType != "" && att.ODataType != fileAttachmentODataType {
				continue
			}
			if att.ContentBytes == "" {
				continue
			}
			decoded, err := base64.StdEncoding.DecodeString(att.ContentBytes)
			if err != nil {
				return fmt.Errorf("decode attachment base64: %w", err)
			}
			name := att.Name
			if name == "" {
				name = "attachment"
			}
			contentType := att.ContentType
			if contentType == "" {
				contentType = "application/octet-stream"
			}
			attachments = append(attachments, mailcom.AttachmentInput{
				Filename:    name,
				ContentType: contentType,
				Data:        decoded,
			})
		}
	}

	ct := strings.ToLower(strings.TrimSpace(msg.Body.ContentType))
	if ct == "" {
		ct = "html"
	}
	htmlBody := msg.Body.Content
	if ct != "html" {
		htmlBody = "<pre>" + htmlEscaper.Replace(msg.Body.Content) + "</pre>"
	}

	if _, err := e.mailcom.Send(ctx, mailcom.SendMailInput{
		From:        e.cfg.MailcomEmail,
		To:          to,
		Cc:          cc,
		Bcc:         bcc,
		Subject:     msg.Subject,
		HTMLBody:    htmlBody,
		Attachments: attachments,
	}); err != nil {
		return err
	}

	if err := e.graph.DeleteMessage(ctx, msg.ID); err != nil {
		return &outboxSentDeleteError{err: err}
	}

	e.logger.Info("outbox-sent",
		"toCount", len(to),
		"ccCount", len(cc),
		"bccCount", len(bcc),
		"attachments", len(attachments),
	)
	return nil
}

// bounceOutboxToDrafts 尝试将失败/无收件人草稿移回 Drafts；仅当移回失败（草稿仍滞留 Outbox）时
// 写入 failedOutboxIds 并返回 true，避免启用 ImmutableId 时修正后再次移入 Outbox 被永久跳过。
func (e *Engine) bounceOutboxToDrafts(ctx context.Context, msgID string) bool {
	if e.folders.DraftsChildID != "" {
		if _, err := e.graph.MoveMessage(ctx, msgID, e.folders.DraftsChildID); err == nil {
			return false
		}
	}
	e.store.AddFailedOutboxID(msgID)
	return true
}

func (e *Engine) syncFromOutlook(ctx context.Context, outlookChangedIDs map[string]struct{}) (bool, error) {
	scanFolderIDs := []string{
		e.folders.TargetID,
		e.folders.InboxChildID,
		e.folders.SentChildID,
		e.folders.SpamID,
		e.folders.ArchiveChildID,
		e.folders.TrashChildID,
		e.folders.ArchiveID,
		e.folders.DeletedID,
	}
	byMailcomID, err := e.graph.ScanTaggedMessagesByFolders(ctx, scanFolderIDs, defaultFolderScanTop)
	if err != nil {
		return false, err
	}

	// 候选集 = 所有 active 条目 + 物理仍存在于 Outlook 的未入库/曾误标 deleted 条目（跳过 purged）
	candidates := make(map[string]state.ActiveItem)
	for _, item := range e.store.ActiveItems() {
		candidates[item.MailcomID] = item
	}
	for mailcomID, remote := range byMailcomID {
		if _, exists := candidates[mailcomID]; exists {
			continue
		}
		existing, found := e.store.Get(mailcomID)
		if !found || existing.Status == "deleted" {
			sourceKind := existing.SourceKind
			if sourceKind == "" {
				sourceKind = "inbox"
			}
			sourceFolderID := existing.SourceFolderID
			if sourceFolderID == "" {
				sourceFolderID = e.mailcomInboxFolderID
			}
			candidates[mailcomID] = state.ActiveItem{
				MailcomID: mailcomID,
				Item: state.Item{
					OutlookID:      remote.OutlookID,
					Status:         "active",
					SourceKind:     sourceKind,
					SourceFolderID: sourceFolderID,
					IsRead:         remote.IsRead,
				},
			}
		}
	}
	if len(candidates) == 0 {
		return false, nil
	}

	keys := make([]string, 0, len(candidates))
	for k := range candidates {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	inboxFolderID := e.folders.InboxChildID
	if inboxFolderID == "" {
		inboxFolderID = e.folders.TargetID
	}

	dirty := false
	for _, mailcomID := range keys {
		item := candidates[mailcomID]
		remote, ok := byMailcomID[mailcomID]
		if !ok {
			remote = graph.MessageState{Status: http.StatusNotFound}
		}
		currentOutlookID := remote.OutlookID
		if currentOutlookID == "" {
			currentOutlookID = item.OutlookID
		}
		currentKind := item.SourceKind
		if currentKind == "" {
			currentKind = "inbox"
		}

		// 1. 远端彻底不存在（404）
		if remote.Status == http.StatusNotFound {
			if currentKind == "trash" {
				if err := e.safePermanentDeleteOnMailcom(ctx, mailcomID); err != nil {
					return dirty, err
				}
				rec := item.Item
				rec.OutlookID = currentOutlookID
				rec.Status = "purged"
				e.store.Set(mailcomID, rec)
				e.logger.Info("synced-permanent-delete-404", "mailcomIdPrefix", safePrefix(mailcomID, 8))
			} else {
				if e.cfg.TrashOnOutlookHardDelete {
					if err := e.safeTrashOnMailcom(ctx, mailcomID); err != nil {
						return dirty, err
					}
				}
				rec := item.Item
				rec.OutlookID = currentOutlookID
				rec.Status = "deleted"
				e.store.Set(mailcomID, rec)
				e.logger.Info("synced-hard-delete-to-trash", "mailcomIdPrefix", safePrefix(mailcomID, 8))
			}
			outlookChangedIDs[mailcomID] = struct{}{}
			dirty = true
			continue
		}

		// 2. 被移入 Outlook 内置「已删除邮件」
		if e.folders.DeletedID != "" && remote.ParentFolderID == e.folders.DeletedID {
			if currentKind == "trash" {
				if err := e.safePermanentDeleteOnMailcom(ctx, mailcomID); err != nil {
					return dirty, err
				}
				if err := e.graph.DeleteMessage(ctx, currentOutlookID); err != nil {
					return dirty, err
				}
				rec := item.Item
				rec.OutlookID = currentOutlookID
				rec.Status = "purged"
				rec.IsRead = remote.IsRead
				e.store.Set(mailcomID, rec)
				e.logger.Info("synced-permanent-delete", "mailcomIdPrefix", safePrefix(mailcomID, 8))
			} else {
				if err := e.safeTrashOnMailcom(ctx, mailcomID); err != nil {
					return dirty, err
				}
				nextOutlookID := currentOutlookID
				nextStatus := "deleted"
				eventName := "synced-delete-to-trash"
				if e.folders.TrashChildID != "" {
					moved, err := e.graph.MoveMessage(ctx, currentOutlookID, e.folders.TrashChildID)
					if err != nil {
						return dirty, err
					}
					if moved != nil && moved.ID != "" {
						nextOutlookID = moved.ID
					}
					nextStatus = "active"
					eventName = "synced-delete-redirected"
				}
				rec := item.Item
				rec.OutlookID = nextOutlookID
				rec.SourceKind = "trash"
				rec.SourceFolderID = e.mailcomTrashFolderID
				rec.Status = nextStatus
				rec.IsRead = remote.IsRead
				e.store.Set(mailcomID, rec)
				e.logger.Info(eventName, "mailcomIdPrefix", safePrefix(mailcomID, 8))
			}
			outlookChangedIDs[mailcomID] = struct{}{}
			dirty = true
			continue
		}

		// 3. 手动拖入 mailcom/Trash
		if e.folders.TrashChildID != "" && remote.ParentFolderID == e.folders.TrashChildID && currentKind != "trash" {
			if err := e.safeTrashOnMailcom(ctx, mailcomID); err != nil {
				return dirty, err
			}
			rec := item.Item
			rec.OutlookID = currentOutlookID
			rec.SourceKind = "trash"
			rec.SourceFolderID = e.mailcomTrashFolderID
			rec.Status = "active"
			rec.IsRead = remote.IsRead
			e.store.Set(mailcomID, rec)
			outlookChangedIDs[mailcomID] = struct{}{}
			dirty = true
			e.logger.Info("synced-move-to-trash", "mailcomIdPrefix", safePrefix(mailcomID, 8))
			continue
		}

		// 4. 归档（内置 Archive 始终重定向到 mailcom/Archive，避免滞留在内置目录）
		movedToBuiltinArchive := e.folders.ArchiveID != "" && remote.ParentFolderID == e.folders.ArchiveID
		movedToMailcomArchive := e.folders.ArchiveChildID != "" && remote.ParentFolderID == e.folders.ArchiveChildID
		if (movedToBuiltinArchive && e.folders.ArchiveChildID != "") || ((movedToBuiltinArchive || movedToMailcomArchive) && currentKind != "archive") {
			if currentKind != "archive" {
				if err := e.runMailcomBatchAction(ctx, mailcomID, "archive", currentKind, func(ctx context.Context, id string) (mailcom.BatchUpdateResult, error) {
					return e.mailcom.MoveToFolder(ctx, id, e.mailcomArchiveFolderID)
				}); err != nil {
					return dirty, err
				}
			}
			nextOutlookID := currentOutlookID
			eventName := "synced-archive-mailcom"
			if movedToBuiltinArchive && e.folders.ArchiveChildID != "" {
				moved, err := e.graph.MoveMessage(ctx, currentOutlookID, e.folders.ArchiveChildID)
				if err != nil {
					return dirty, err
				}
				if moved != nil && moved.ID != "" {
					nextOutlookID = moved.ID
				}
				eventName = "synced-archive-redirected"
			}
			rec := item.Item
			rec.OutlookID = nextOutlookID
			rec.SourceKind = "archive"
			rec.SourceFolderID = e.mailcomArchiveFolderID
			rec.Status = "active"
			rec.IsRead = remote.IsRead
			e.store.Set(mailcomID, rec)
			outlookChangedIDs[mailcomID] = struct{}{}
			dirty = true
			e.logger.Info(eventName, "mailcomIdPrefix", safePrefix(mailcomID, 8))
			continue
		}

		// 5. 标记为垃圾邮件（拖入 mailcom/Spam）
		if e.folders.SpamID != "" && remote.ParentFolderID == e.folders.SpamID && currentKind != "spam" {
			if err := e.runMailcomBatchAction(ctx, mailcomID, "mark-spam", currentKind, e.mailcom.MarkSpam); err != nil {
				return dirty, err
			}
			rec := item.Item
			rec.OutlookID = currentOutlookID
			rec.SourceKind = "spam"
			rec.SourceFolderID = e.mailcomSpamFolderID
			rec.Status = "active"
			rec.IsRead = remote.IsRead
			e.store.Set(mailcomID, rec)
			outlookChangedIDs[mailcomID] = struct{}{}
			dirty = true
			e.logger.Info("synced-move-to-spam", "mailcomIdPrefix", safePrefix(mailcomID, 8))
			continue
		}

		// 6. 从 Spam 或 Trash 拖回 mailcom/Inbox（取消垃圾 / 还原）
		if inboxFolderID != "" && remote.ParentFolderID == inboxFolderID && (currentKind == "spam" || currentKind == "trash") {
			action := "mark-not-spam"
			eventName := "synced-not-spam-to-inbox"
			fn := e.mailcom.MarkNotSpam
			if currentKind != "spam" {
				action = "restore-from-trash"
				eventName = "synced-restore-from-trash"
				fn = func(ctx context.Context, id string) (mailcom.BatchUpdateResult, error) {
					return e.mailcom.MoveToFolder(ctx, id, e.mailcomInboxFolderID)
				}
			}
			if err := e.runMailcomBatchAction(ctx, mailcomID, action, currentKind, fn); err != nil {
				return dirty, err
			}
			// mail.com MoveToTrash 会将服务端 read 置为 false；从 Trash 还原时若 Outlook 侧为已读，
			// 补调一次 MarkRead，避免下一轮 syncFromMailcom 按服务端 read=false 反向标回未读。
			if currentKind == "trash" && remote.IsRead {
				if err := e.runMailcomBatchAction(ctx, mailcomID, "mark-read", "inbox", e.mailcom.MarkRead); err != nil {
					return dirty, err
				}
			}
			rec := item.Item
			rec.OutlookID = currentOutlookID
			rec.SourceKind = "inbox"
			rec.SourceFolderID = e.mailcomInboxFolderID
			rec.Status = "active"
			rec.IsRead = remote.IsRead
			e.store.Set(mailcomID, rec)
			outlookChangedIDs[mailcomID] = struct{}{}
			dirty = true
			e.logger.Info(eventName, "mailcomIdPrefix", safePrefix(mailcomID, 8))
			continue
		}

		// 7. 已读/未读状态同步，或仅因 Outlook ID 轮换而自愈本地 outlookId
		if remote.IsRead != item.IsRead || currentOutlookID != item.OutlookID {
			if remote.IsRead != item.IsRead {
				action := "mark-unread"
				fn := e.mailcom.MarkUnread
				if remote.IsRead {
					action = "mark-read"
					fn = e.mailcom.MarkRead
				}
				if err := e.runMailcomBatchAction(ctx, mailcomID, action, currentKind, fn); err != nil {
					return dirty, err
				}
				e.logger.Info("synced-read-to-mailcom",
					"mailcomIdPrefix", safePrefix(mailcomID, 8),
					"isRead", remote.IsRead,
				)
			}
			rec := item.Item
			rec.OutlookID = currentOutlookID
			rec.IsRead = remote.IsRead
			e.store.Set(mailcomID, rec)
			outlookChangedIDs[mailcomID] = struct{}{}
			dirty = true
		}
	}

	return dirty, nil
}

func (e *Engine) safeTrashOnMailcom(ctx context.Context, mailcomID string) error {
	res, err := e.mailcom.MoveToTrash(ctx, mailcomID)
	if err != nil {
		if mailcom.IsHTTPStatus(err, http.StatusNotFound) {
			e.logger.Warn("mailcom-trash-already-missing",
				"mailcomIdPrefix", safePrefix(mailcomID, 8),
				"status", http.StatusNotFound,
			)
			return nil
		}
		e.logger.Error("mailcom-trash-failed",
			"mailcomIdPrefix", safePrefix(mailcomID, 8),
			"errorType", errorType(err),
			"status", errorStatus(err),
		)
		return err
	}
	if mailcom.BatchItemNotFound(res, mailcomID) {
		e.logger.Warn("mailcom-trash-already-missing",
			"mailcomIdPrefix", safePrefix(mailcomID, 8),
			"status", http.StatusNotFound,
		)
		return nil
	}
	if err := mailcom.AssertBatchSuccess(res, mailcomID); err != nil {
		e.logger.Error("mailcom-trash-failed",
			"mailcomIdPrefix", safePrefix(mailcomID, 8),
			"errorType", errorType(err),
			"status", errorStatus(err),
		)
		return err
	}
	return nil
}

func (e *Engine) safePermanentDeleteOnMailcom(ctx context.Context, mailcomID string) error {
	err := e.mailcom.DeletePermanent(ctx, mailcomID)
	if err == nil {
		return nil
	}
	if mailcom.IsHTTPStatus(err, http.StatusNotFound) {
		e.logger.Warn("mailcom-permanent-delete-already-missing",
			"mailcomIdPrefix", safePrefix(mailcomID, 8),
		)
		return nil
	}
	e.logger.Error("mailcom-permanent-delete-failed",
		"mailcomIdPrefix", safePrefix(mailcomID, 8),
		"errorType", errorType(err),
		"status", errorStatus(err),
	)
	return err
}

func (e *Engine) syncFromMailcom(ctx context.Context, outlookChangedIDs map[string]struct{}) (dirty bool, err error) {
	globalMaxSeen := e.store.GetLastPollAt()
	tagsAll := true

	// 退出时（含中途报错提前返回）统一推进全局游标，既保留前置成功邮件进度，又避免污染同轮后续未初始化目录的基线。
	defer func() {
		if globalMaxSeen > e.store.GetLastPollAt() {
			e.store.SetLastPollAt(globalMaxSeen)
			dirty = true
		}
	}()

	for _, source := range e.monitoredSources {
		kindPollAt := e.store.GetLastPollAtForKind(source.kind)
		var cutoff int64
		if kindPollAt > 0 {
			cutoff = clampNonNegative(kindPollAt - e.cfg.Lookback.Milliseconds())
		}
		kindMaxSeen := kindPollAt

		resp, err := e.mailcom.ListByFolder(ctx, source.folderID, mailcom.ListMailOptions{
			Amount:      defaultMailcomListAmount,
			OrderBy:     "INTERNALDATE desc",
			TagsShowAll: &tagsAll,
		})
		if err != nil {
			return dirty, err
		}

		// 逆序遍历（先旧后新）
		for i := len(resp.Mail) - 1; i >= 0; i-- {
			msg := resp.Mail[i]
			mailcomID := msg.ID()
			if mailcomID == "" {
				continue
			}
			msgTime := msg.TimestampMs()
			msgRead := msg.Attribute.Read

			if existing, exists := e.store.Get(mailcomID); exists {
				// mail.com MoveToTrash 会将服务端 read 置为 false，忽略 trash 方向的反向已读回写，
				// 避免将 Outlook Mailcom/Trash 内已读邮件标回未读。
				if existing.Status == "active" && existing.OutlookID != "" &&
					source.kind != "trash" && existing.SourceKind != "trash" {
					if _, changed := outlookChangedIDs[mailcomID]; !changed && msgRead != existing.IsRead {
						if err := e.graph.SetRead(ctx, existing.OutlookID, msgRead); err != nil {
							return dirty, err
						}
						existing.IsRead = msgRead
						e.store.Set(mailcomID, existing)
						dirty = true
						e.logger.Info("synced-read-to-outlook",
							"mailcomIdPrefix", safePrefix(mailcomID, 8),
							"isRead", msgRead,
						)
					}
				}
				continue
			}

			if cutoff > 0 && msgTime > 0 && msgTime < cutoff {
				continue
			}

			htmlBody, err := e.mailcom.GetBody(ctx, mailcomID)
			if err != nil {
				return dirty, err
			}

			receivedAtMs := msgTime
			if receivedAtMs <= 0 {
				receivedAtMs = e.now().UnixMilli()
			}
			var from []string
			if strings.TrimSpace(msg.MailHeader.From) != "" {
				from = []string{msg.MailHeader.From}
			}

			created, err := e.graph.CreateReceivedMessage(ctx, graph.CreateReceivedMessageInput{
				FolderID:     source.outlookFolderID,
				MailcomID:    mailcomID,
				From:         from,
				To:           msg.MailHeader.To,
				Cc:           msg.MailHeader.Cc,
				Subject:      msg.MailHeader.Subject,
				HTMLBody:     htmlBody,
				ReceivedAtMs: receivedAtMs,
				IsRead:       msgRead,
			})
			if err != nil {
				return dirty, err
			}

			// 建信成功后立即写入 state 并标记 dirty，避免后续下载/上传附件失败导致下轮重复建信。
			e.store.Set(mailcomID, state.Item{
				OutlookID:      created.ID,
				Status:         "active",
				IsRead:         msgRead,
				SourceKind:     source.kind,
				SourceFolderID: source.folderID,
			})
			dirty = true

			attCount := 0
			attSkipped := 0
			for _, att := range msg.Attachments.Attachment {
				if att.AttachmentURI == "" {
					continue
				}
				if size := att.ByteSize(); size > MaxSimpleAttachmentBytes {
					attSkipped++
					e.logger.Warn("attachment-skipped-too-large",
						"mailcomIdPrefix", safePrefix(mailcomID, 8),
						"size", size,
					)
					continue
				}
				dl, err := e.mailcom.DownloadAttachment(ctx, mailcomID, att.AttachmentURI)
				if err != nil {
					return dirty, err
				}
				if int64(len(dl.Data)) > MaxSimpleAttachmentBytes {
					attSkipped++
					e.logger.Warn("attachment-skipped-too-large",
						"mailcomIdPrefix", safePrefix(mailcomID, 8),
						"size", len(dl.Data),
					)
					continue
				}
				name := att.Filename
				if name == "" {
					name = dl.Filename
				}
				if name == "" {
					name = "attachment"
				}
				contentType := att.ContentType
				if contentType == "" {
					contentType = dl.ContentType
				}
				if contentType == "" {
					contentType = "application/octet-stream"
				}
				if err := e.graph.AddFileAttachment(ctx, created.ID, graph.FileAttachmentInput{
					Name:         name,
					ContentType:  contentType,
					ContentBytes: base64.StdEncoding.EncodeToString(dl.Data),
				}); err != nil {
					return dirty, err
				}
				attCount++
			}

			// 每封邮件完整同步（含附件）后即时推进目录游标，避免后续邮件报错丢弃前面已成功邮件的进度。
			if msgTime > kindMaxSeen {
				kindMaxSeen = msgTime
				e.store.SetLastPollAtForKind(source.kind, kindMaxSeen)
				dirty = true
			}
			if msgTime > globalMaxSeen {
				globalMaxSeen = msgTime
			}
			e.logger.Info("synced-new-mail",
				"mailcomIdPrefix", safePrefix(mailcomID, 8),
				"source", source.kind,
				"attachments", attCount,
				"attachmentsSkipped", attSkipped,
			)
		}
	}

	return dirty, nil
}

func extractRecipientEmails(list []graph.Recipient) []string {
	out := make([]string, 0, len(list))
	for _, r := range list {
		if addr := strings.TrimSpace(r.EmailAddress.Address); addr != "" {
			out = append(out, addr)
		}
	}
	return out
}

func safePrefix(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func clampNonNegative(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

// runMailcomBatchAction 校验 MailBatchUpdate 结果；若远端 mail.com 返回 404（邮件已在服务端删除），
// 记录告警并放行，避免单封失联邮件永久阻塞后续整个同步循环。
func (e *Engine) runMailcomBatchAction(
	ctx context.Context,
	mailcomID string,
	action string,
	sourceKind string,
	fn func(context.Context, string) (mailcom.BatchUpdateResult, error),
) error {
	res, err := fn(ctx, mailcomID)
	if err != nil {
		if mailcom.IsHTTPStatus(err, http.StatusNotFound) {
			e.logger.Warn("mailcom-action-already-missing",
				"action", action,
				"sourceKind", sourceKind,
				"mailcomIdPrefix", safePrefix(mailcomID, 8),
				"status", http.StatusNotFound,
			)
			return nil
		}
		e.logger.Error("mailcom-action-failed",
			"action", action,
			"sourceKind", sourceKind,
			"mailcomIdPrefix", safePrefix(mailcomID, 8),
			"errorType", errorType(err),
			"status", errorStatus(err),
		)
		return err
	}
	if mailcom.BatchItemNotFound(res, mailcomID) {
		e.logger.Warn("mailcom-action-already-missing",
			"action", action,
			"sourceKind", sourceKind,
			"mailcomIdPrefix", safePrefix(mailcomID, 8),
			"status", http.StatusNotFound,
		)
		return nil
	}
	return e.assertMailcomBatch(res, mailcomID, action, sourceKind)
}

func (e *Engine) assertMailcomBatch(res mailcom.BatchUpdateResult, mailcomID, action, sourceKind string) error {
	err := mailcom.AssertBatchSuccess(res, mailcomID)
	if err == nil {
		return nil
	}
	var mcErr *mailcom.MailComError
	reason := ""
	if errors.As(err, &mcErr) {
		reason = mcErr.Reason
	}
	e.logger.Error("mailcom-action-failed",
		"action", action,
		"sourceKind", sourceKind,
		"mailcomIdPrefix", safePrefix(mailcomID, 8),
		"errorType", errorType(err),
		"status", errorStatus(err),
		"reason", reason,
		"resultCount", len(res),
	)
	return err
}

func errorStatus(err error) int {
	if err == nil {
		return 0
	}
	var mcErr *mailcom.MailComError
	if errors.As(err, &mcErr) {
		return mcErr.Status
	}
	var mcAPI *mailcom.APIError
	if errors.As(err, &mcAPI) {
		return mcAPI.Status
	}
	var mcAuth *mailcom.AuthError
	if errors.As(err, &mcAuth) {
		return mcAuth.Status
	}
	var gAPI *graph.APIError
	if errors.As(err, &gAPI) {
		return gAPI.Status
	}
	var gAuth *graph.OAuthError
	if errors.As(err, &gAuth) {
		return gAuth.Status
	}
	return 0
}

func errorCode(err error) string {
	if err == nil {
		return ""
	}
	var gAPI *graph.APIError
	if errors.As(err, &gAPI) {
		return gAPI.Code
	}
	var gAuth *graph.OAuthError
	if errors.As(err, &gAuth) {
		return gAuth.Code
	}
	return ""
}

func errorType(err error) string {
	if err == nil {
		return ""
	}
	return strings.TrimPrefix(fmt.Sprintf("%T", err), "*")
}
