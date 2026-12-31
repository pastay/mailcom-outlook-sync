package graph

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"mailcom-outlook-sync/internal/config"
)

const (
	// MAPI 单值扩展属性：必须与现有 v0.5.0 Outlook 邮件及 state.json 原字一致
	PropMessageFlags = "Integer 0x0E07"
	PropDeliveryTime = "SystemTime 0x0E06"
	PropMailcomID    = "String {a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d} Name mailcom_id"

	BatchChunkSize     = 20
	tokenExpirySkewMs  = 120_000
	drainLimitBytes    = 64 * 1024
	isoMillisLayout    = "2006-01-02T15:04:05.000Z"
	maxThrottleRetries = 3
	minRetryAfterWait  = 500 * time.Millisecond
	maxRetryAfterWait  = 15 * time.Second
)

type APIError struct {
	Status int
	Method string
	Path   string
	Code   string
}

func (e *APIError) Error() string {
	code := e.Code
	if code == "" {
		code = "unknown"
	}
	return fmt.Sprintf("Graph %s %s failed (HTTP %d): %s", e.Method, e.Path, e.Status, code)
}

func IsHTTPStatus(err error, status int) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Status == status
}

type ClientOptions struct {
	ClientID    string
	SessionPath string
	HTTPClient  *http.Client
}

type refreshCall struct {
	done chan struct{}
	sess *Session
	err  error
}

type Client struct {
	clientID    string
	sessionPath string
	httpClient  *http.Client
	now         func() time.Time
	sleep       func(context.Context, time.Duration) error

	mu       sync.RWMutex
	session  *Session
	inFlight *refreshCall
}

func NewClient(opts ClientOptions) (*Client, error) {
	clientID := strings.TrimSpace(opts.ClientID)
	if clientID == "" {
		return nil, errors.New("OUTLOOK_CLIENT_ID is required")
	}
	if strings.TrimSpace(opts.SessionPath) == "" {
		return nil, errors.New("Outlook session path is required")
	}
	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: defaultRequestTimeout}
	}
	return &Client{
		clientID:    clientID,
		sessionPath: opts.SessionPath,
		httpClient:  hc,
		now:         time.Now,
		sleep:       sleepWithContext,
	}, nil
}

func (c *Client) readSessionFromDisk() (*Session, error) {
	var sess Session
	exists, err := config.ReadJSONFile(c.sessionPath, &sess)
	if err != nil {
		return nil, err
	}
	if !exists || sess.RefreshToken == "" {
		return nil, &OAuthError{Message: "Outlook session not found; run setup outlook first"}
	}
	return &sess, nil
}

func (c *Client) LoadSession() (*Session, error) {
	sess, err := c.readSessionFromDisk()
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.session = cloneSession(sess)
	c.mu.Unlock()
	return cloneSession(sess), nil
}

// RefreshToken 主动刷新 Token；并发调用共享同一在途刷新请求（单飞防抖）。
func (c *Client) RefreshToken(ctx context.Context) (*Session, error) {
	return c.doRefresh(ctx, true, "")
}

// EnsureAccessToken 在缺失或距过期不足 120s 时触发单飞刷新。
func (c *Client) EnsureAccessToken(ctx context.Context) (string, error) {
	c.mu.RLock()
	sess := c.session
	if sess != nil && sess.AccessToken != "" && c.now().UnixMilli() <= sess.ExpiresAt-tokenExpirySkewMs {
		token := sess.AccessToken
		c.mu.RUnlock()
		return token, nil
	}
	c.mu.RUnlock()

	refreshed, err := c.doRefresh(ctx, false, "")
	if err != nil {
		return "", err
	}
	return refreshed.AccessToken, nil
}

func (c *Client) refreshAfterUnauthorized(ctx context.Context, failedAccessToken string) error {
	_, err := c.doRefresh(ctx, false, failedAccessToken)
	return err
}

func (c *Client) doRefresh(ctx context.Context, force bool, failedAccessToken string) (*Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	c.mu.Lock()
	// 1. 已有在途刷新：复用同一结果，避免并发顶掉微软轮换的 refresh_token
	if call := c.inFlight; call != nil {
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-call.done:
			if call.err != nil {
				return nil, call.err
			}
			return cloneSession(call.sess), nil
		}
	}

	// 2. 锁内二次检查：若其他 goroutine 刚刷新完成，直接复用新 Token
	if !force && c.session != nil && c.session.AccessToken != "" {
		if failedAccessToken != "" {
			if c.session.AccessToken != failedAccessToken {
				cp := cloneSession(c.session)
				c.mu.Unlock()
				return cp, nil
			}
		} else if c.now().UnixMilli() <= c.session.ExpiresAt-tokenExpirySkewMs {
			cp := cloneSession(c.session)
			c.mu.Unlock()
			return cp, nil
		}
	}

	// 3. 成为本次刷新执行者
	call := &refreshCall{done: make(chan struct{})}
	c.inFlight = call
	existing := cloneSession(c.session)
	c.mu.Unlock()

	var (
		next *Session
		err  error
	)
	defer func() {
		call.sess = cloneSession(next)
		call.err = err
		c.mu.Lock()
		c.inFlight = nil
		c.mu.Unlock()
		close(call.done)
	}()

	// 使用 WithoutCancel 防止单个调用方取消 ctx 中断所有等待者共享的刷新
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultRequestTimeout)
	defer cancel()

	if existing == nil || existing.RefreshToken == "" {
		existing, err = c.readSessionFromDisk()
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		c.session = cloneSession(existing)
		c.mu.Unlock()
		// 冷启动场景：若磁盘会话本身仍在有效期内且并非刚报 401 的 Token，直接复用不打 /token
		if !force && existing.AccessToken != "" && c.now().UnixMilli() <= existing.ExpiresAt-tokenExpirySkewMs {
			if failedAccessToken == "" || existing.AccessToken != failedAccessToken {
				next = cloneSession(existing)
				return next, nil
			}
		}
	}

	next, err = c.exchangeRefreshToken(refreshCtx, existing)
	if err != nil {
		return nil, err
	}

	// 先更新内存态，避免临时写盘失败丢失已轮换的 refreshToken
	c.mu.Lock()
	c.session = cloneSession(next)
	c.mu.Unlock()

	if err = config.WriteJSONAtomic(c.sessionPath, next); err != nil {
		return nil, err
	}
	return cloneSession(next), nil
}

func (c *Client) exchangeRefreshToken(ctx context.Context, existing *Session) (*Session, error) {
	form := url.Values{}
	form.Set("client_id", c.clientID)
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", existing.RefreshToken)
	form.Set("scope", GraphScopes)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, OAuthBase+"/token", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, drainLimitBytes))
	if err != nil {
		return nil, err
	}
	var body oauthTokenResponse
	_ = json.Unmarshal(raw, &body)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 || body.AccessToken == "" {
		code := body.Error
		if code == "" {
			code = "unknown"
		}
		return nil, &OAuthError{
			Status:  resp.StatusCode,
			Code:    code,
			Message: fmt.Sprintf("Outlook token refresh failed (HTTP %d): %s", resp.StatusCode, code),
		}
	}

	nowMs := c.now().UnixMilli()
	expSec := body.ExpiresIn
	if expSec <= 0 {
		expSec = defaultExpiresInSec
	}
	nextRT := body.RefreshToken
	if nextRT == "" {
		nextRT = existing.RefreshToken
	}
	nextScope := body.Scope
	if nextScope == "" {
		nextScope = existing.Scope
	}
	if nextScope == "" {
		nextScope = GraphScopes
	}
	return &Session{
		AccessToken:  body.AccessToken,
		RefreshToken: nextRT,
		ExpiresAt:    nowMs + expSec*1000,
		Scope:        nextScope,
		UpdatedAt:    nowMs,
	}, nil
}

// --- 文件夹管理 ---

type Folder struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
}

type StandardFolders struct {
	TargetID       string `json:"targetId"`
	InboxChildID   string `json:"inboxChildId"`
	SentChildID    string `json:"sentChildId"`
	DraftsChildID  string `json:"draftsChildId"`
	OutboxChildID  string `json:"outboxChildId"`
	SpamID         string `json:"spamId"`
	ArchiveChildID string `json:"archiveChildId"`
	TrashChildID   string `json:"trashChildId"`
	DeletedID      string `json:"deletedId"`
	ArchiveID      string `json:"archiveId"`
}

// ToMap 输出与 state.json folders 完全一致的键值映射。
func (f StandardFolders) ToMap() map[string]string {
	return map[string]string{
		"targetId":       f.TargetID,
		"inboxChildId":   f.InboxChildID,
		"sentChildId":    f.SentChildID,
		"draftsChildId":  f.DraftsChildID,
		"outboxChildId":  f.OutboxChildID,
		"spamId":         f.SpamID,
		"archiveChildId": f.ArchiveChildID,
		"trashChildId":   f.TrashChildID,
		"deletedId":      f.DeletedID,
		"archiveId":      f.ArchiveID,
	}
}

func (c *Client) GetWellKnownFolderID(ctx context.Context, name string) (string, error) {
	path := fmt.Sprintf("/me/mailFolders/%s?$select=id,displayName", encodeURIComponent(name))
	data, err := c.doJSON(ctx, requestOptions{method: http.MethodGet, path: path})
	if err != nil {
		return "", err
	}
	var folder Folder
	if err := json.Unmarshal(data, &folder); err != nil {
		return "", err
	}
	return folder.ID, nil
}

func (c *Client) EnsureFolder(ctx context.Context, displayName string) (string, error) {
	filter := fmt.Sprintf("displayName eq '%s'", strings.ReplaceAll(displayName, "'", "''"))
	path := fmt.Sprintf("/me/mailFolders?$filter=%s&$select=id,displayName", encodeURIComponent(filter))
	data, err := c.doJSON(ctx, requestOptions{method: http.MethodGet, path: path})
	if err != nil {
		return "", err
	}
	var list struct {
		Value []Folder `json:"value"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return "", err
	}
	if len(list.Value) > 0 {
		return list.Value[0].ID, nil
	}
	createdData, err := c.doJSON(ctx, requestOptions{
		method:  http.MethodPost,
		path:    "/me/mailFolders",
		payload: map[string]string{"displayName": displayName},
	})
	if err != nil {
		return "", err
	}
	var created Folder
	if err := json.Unmarshal(createdData, &created); err != nil {
		return "", err
	}
	return created.ID, nil
}

func (c *Client) listChildFolders(ctx context.Context, parentFolderID string) ([]Folder, bool, error) {
	path := fmt.Sprintf("/me/mailFolders/%s/childFolders?$top=100&$select=id,displayName", encodeURIComponent(parentFolderID))
	data, err := c.doJSON(ctx, requestOptions{method: http.MethodGet, path: path})
	if err != nil {
		return nil, false, err
	}
	var list struct {
		Value    []Folder `json:"value"`
		NextLink string   `json:"@odata.nextLink"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, false, err
	}
	return list.Value, list.NextLink != "", nil
}

func (c *Client) createChildFolder(ctx context.Context, parentFolderID, displayName string) (string, error) {
	createdData, err := c.doJSON(ctx, requestOptions{
		method:  http.MethodPost,
		path:    fmt.Sprintf("/me/mailFolders/%s/childFolders", encodeURIComponent(parentFolderID)),
		payload: map[string]string{"displayName": displayName},
	})
	if err != nil {
		return "", err
	}
	var created Folder
	if err := json.Unmarshal(createdData, &created); err != nil {
		return "", err
	}
	return created.ID, nil
}

func (c *Client) EnsureChildFolder(ctx context.Context, parentFolderID, displayName string) (string, error) {
	filter := fmt.Sprintf("displayName eq '%s'", strings.ReplaceAll(displayName, "'", "''"))
	path := fmt.Sprintf(
		"/me/mailFolders/%s/childFolders?$filter=%s&$select=id,displayName",
		encodeURIComponent(parentFolderID),
		encodeURIComponent(filter),
	)
	data, err := c.doJSON(ctx, requestOptions{method: http.MethodGet, path: path})
	if err != nil {
		return "", err
	}
	var list struct {
		Value []Folder `json:"value"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return "", err
	}
	if len(list.Value) > 0 {
		return list.Value[0].ID, nil
	}
	return c.createChildFolder(ctx, parentFolderID, displayName)
}

// EnsureStandardFolders 顺序拉取根目录与单次 childFolders 列表（避免并发 7 路请求触发 Outlook Graph 429 ApplicationThrottled）。
func (c *Client) EnsureStandardFolders(ctx context.Context, targetFolderName string) (StandardFolders, error) {
	var out StandardFolders
	var err error

	if out.TargetID, err = c.EnsureFolder(ctx, targetFolderName); err != nil {
		return StandardFolders{}, err
	}
	if out.DeletedID, err = c.GetWellKnownFolderID(ctx, "deleteditems"); err != nil {
		return StandardFolders{}, err
	}
	if out.ArchiveID, err = c.GetWellKnownFolderID(ctx, "archive"); err != nil {
		return StandardFolders{}, err
	}

	children, hasMore, err := c.listChildFolders(ctx, out.TargetID)
	if err != nil {
		return StandardFolders{}, err
	}
	byName := make(map[string]string, len(children))
	for _, f := range children {
		key := strings.ToLower(strings.TrimSpace(f.DisplayName))
		if key != "" && f.ID != "" {
			if _, exists := byName[key]; !exists {
				byName[key] = f.ID
			}
		}
	}

	resolveChild := func(displayName string) (string, error) {
		if id, ok := byName[strings.ToLower(displayName)]; ok {
			return id, nil
		}
		if hasMore {
			return c.EnsureChildFolder(ctx, out.TargetID, displayName)
		}
		return c.createChildFolder(ctx, out.TargetID, displayName)
	}

	specs := []struct {
		name string
		dst  *string
	}{
		{"Inbox", &out.InboxChildID},
		{"Sent", &out.SentChildID},
		{"Drafts", &out.DraftsChildID},
		{"Outbox", &out.OutboxChildID},
		{"Spam", &out.SpamID},
		{"Archive", &out.ArchiveChildID},
		{"Trash", &out.TrashChildID},
	}
	for _, s := range specs {
		id, err := resolveChild(s.name)
		if err != nil {
			return StandardFolders{}, err
		}
		*s.dst = id
	}
	return out, nil
}

// --- 邮件读写与附件 ---

type MessageBody struct {
	ContentType string `json:"contentType"`
	Content     string `json:"content"`
}

type SingleValueExtendedProperty struct {
	ID    string `json:"id"`
	Value string `json:"value"`
}

type MessageRef struct {
	ID             string `json:"id"`
	ParentFolderID string `json:"parentFolderId,omitempty"`
}

type OutboxMessage struct {
	ID             string      `json:"id"`
	Subject        string      `json:"subject"`
	Body           MessageBody `json:"body"`
	From           *Recipient  `json:"from,omitempty"`
	ToRecipients   []Recipient `json:"toRecipients"`
	CcRecipients   []Recipient `json:"ccRecipients"`
	BccRecipients  []Recipient `json:"bccRecipients"`
	HasAttachments bool        `json:"hasAttachments"`
	IsDraft        bool        `json:"isDraft"`
}

type MessageAttachment struct {
	ODataType    string `json:"@odata.type,omitempty"`
	Name         string `json:"name"`
	ContentType  string `json:"contentType"`
	ContentBytes string `json:"contentBytes"`
	Size         int64  `json:"size"`
}

type CreateReceivedMessageInput struct {
	FolderID     string
	MailcomID    string
	From         []string
	To           []string
	Cc           []string
	Subject      string
	HTMLBody     string
	ReceivedAtMs int64
	IsRead       bool
}

type FileAttachmentInput struct {
	Name         string
	ContentType  string
	ContentBytes string
}

type createMessagePayload struct {
	Subject                       string                        `json:"subject"`
	Body                          MessageBody                   `json:"body"`
	IsRead                        bool                          `json:"isRead"`
	ToRecipients                  []Recipient                   `json:"toRecipients"`
	CcRecipients                  []Recipient                   `json:"ccRecipients"`
	From                          *Recipient                    `json:"from,omitempty"`
	Sender                        *Recipient                    `json:"sender,omitempty"`
	SingleValueExtendedProperties []SingleValueExtendedProperty `json:"singleValueExtendedProperties"`
}

func (c *Client) ListOutboxMessages(ctx context.Context, folderID string) ([]OutboxMessage, error) {
	path := fmt.Sprintf(
		"/me/mailFolders/%s/messages?$top=20&$select=id,subject,body,from,toRecipients,ccRecipients,bccRecipients,hasAttachments,isDraft",
		encodeURIComponent(folderID),
	)
	data, err := c.doJSON(ctx, requestOptions{method: http.MethodGet, path: path})
	if err != nil {
		return nil, err
	}
	var res struct {
		Value []OutboxMessage `json:"value"`
	}
	if err := json.Unmarshal(data, &res); err != nil {
		return nil, err
	}
	if res.Value == nil {
		return []OutboxMessage{}, nil
	}
	return res.Value, nil
}

func (c *Client) ListMessageAttachments(ctx context.Context, messageID string) ([]MessageAttachment, error) {
	path := fmt.Sprintf(
		"/me/messages/%s/attachments?$select=name,contentType,contentBytes,size",
		encodeURIComponent(messageID),
	)
	data, err := c.doJSON(ctx, requestOptions{method: http.MethodGet, path: path})
	if err != nil {
		return nil, err
	}
	var res struct {
		Value []MessageAttachment `json:"value"`
	}
	if err := json.Unmarshal(data, &res); err != nil {
		return nil, err
	}
	if res.Value == nil {
		return []MessageAttachment{}, nil
	}
	return res.Value, nil
}

func (c *Client) MoveMessage(ctx context.Context, messageID, destinationFolderID string) (*MessageRef, error) {
	path := fmt.Sprintf("/me/messages/%s/move", encodeURIComponent(messageID))
	data, err := c.doJSON(ctx, requestOptions{
		method:   http.MethodPost,
		path:     path,
		payload:  map[string]string{"destinationId": destinationFolderID},
		allow404: true,
	})
	if err != nil || len(data) == 0 {
		return nil, err
	}
	var ref MessageRef
	if err := json.Unmarshal(data, &ref); err != nil {
		return nil, err
	}
	return &ref, nil
}

func (c *Client) DeleteMessage(ctx context.Context, messageID string) error {
	path := fmt.Sprintf("/me/messages/%s", encodeURIComponent(messageID))
	_, err := c.doJSON(ctx, requestOptions{
		method:   http.MethodDelete,
		path:     path,
		allow404: true,
	})
	return err
}

func (c *Client) CreateReceivedMessage(ctx context.Context, input CreateReceivedMessageInput) (*MessageRef, error) {
	if strings.TrimSpace(input.FolderID) == "" {
		return nil, errors.New("folderId is required")
	}
	if strings.TrimSpace(input.MailcomID) == "" {
		return nil, errors.New("mailcomId is required")
	}

	receivedMs := input.ReceivedAtMs
	if receivedMs <= 0 {
		receivedMs = c.now().UnixMilli()
	}
	flagsVal := "0" // 0 = 未读接收邮件（非草稿）
	if input.IsRead {
		flagsVal = "1" // 1 = 已读接收邮件（非草稿）
	}

	payload := createMessagePayload{
		Subject: input.Subject,
		Body: MessageBody{
			ContentType: "HTML",
			Content:     input.HTMLBody,
		},
		IsRead:       input.IsRead,
		ToRecipients: ParseAddressList(input.To),
		CcRecipients: ParseAddressList(input.Cc),
		SingleValueExtendedProperties: []SingleValueExtendedProperty{
			{ID: PropMessageFlags, Value: flagsVal},
			{ID: PropDeliveryTime, Value: time.UnixMilli(receivedMs).UTC().Format(isoMillisLayout)},
			{ID: PropMailcomID, Value: input.MailcomID},
		},
	}
	if fromEntries := ParseAddressList(input.From); len(fromEntries) > 0 {
		first := fromEntries[0]
		payload.From = &first
		payload.Sender = &first
	}

	path := fmt.Sprintf("/me/mailFolders/%s/messages", encodeURIComponent(input.FolderID))
	data, err := c.doJSON(ctx, requestOptions{
		method:  http.MethodPost,
		path:    path,
		payload: payload,
	})
	if err != nil {
		return nil, err
	}
	var ref MessageRef
	if err := json.Unmarshal(data, &ref); err != nil {
		return nil, err
	}
	return &ref, nil
}

func (c *Client) AddFileAttachment(ctx context.Context, messageID string, att FileAttachmentInput) error {
	name := att.Name
	if name == "" {
		name = "attachment"
	}
	contentType := att.ContentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	path := fmt.Sprintf("/me/messages/%s/attachments", encodeURIComponent(messageID))
	_, err := c.doJSON(ctx, requestOptions{
		method: http.MethodPost,
		path:   path,
		payload: struct {
			ODataType    string `json:"@odata.type"`
			Name         string `json:"name"`
			ContentType  string `json:"contentType"`
			ContentBytes string `json:"contentBytes"`
		}{
			ODataType:    "#microsoft.graph.fileAttachment",
			Name:         name,
			ContentType:  contentType,
			ContentBytes: att.ContentBytes,
		},
	})
	return err
}

func (c *Client) SetRead(ctx context.Context, messageID string, isRead bool) error {
	path := fmt.Sprintf("/me/messages/%s", encodeURIComponent(messageID))
	_, err := c.doJSON(ctx, requestOptions{
		method:   http.MethodPatch,
		path:     path,
		payload:  map[string]bool{"isRead": isRead},
		allow404: true,
	})
	return err
}

// --- $batch 批量扫描与状态查询（严格 20 条上限） ---

type MessageState struct {
	Status         int
	OutlookID      string
	ParentFolderID string
	IsRead         bool
}

type batchRequestItem struct {
	ID     string `json:"id"`
	Method string `json:"method"`
	URL    string `json:"url"`
}

type batchResponseEnvelope struct {
	Responses []struct {
		ID     string          `json:"id"`
		Status int             `json:"status"`
		Body   json.RawMessage `json:"body"`
	} `json:"responses"`
}

const maxScanPagesPerFolder = 50

type taggedMessagesPage struct {
	Value []struct {
		ID                            string                        `json:"id"`
		ParentFolderID                string                        `json:"parentFolderId"`
		IsRead                        bool                          `json:"isRead"`
		SingleValueExtendedProperties []SingleValueExtendedProperty `json:"singleValueExtendedProperties"`
	} `json:"value"`
	NextLink string `json:"@odata.nextLink"`
}

func collectTaggedMessages(page taggedMessagesPage, dst map[string]MessageState) {
	for _, msg := range page.Value {
		if msg.ID == "" {
			continue
		}
		var mailcomID string
		for _, prop := range msg.SingleValueExtendedProperties {
			if prop.Value == "" {
				continue
			}
			if prop.ID == "" || prop.ID == PropMailcomID {
				mailcomID = prop.Value
				break
			}
		}
		if mailcomID == "" {
			continue
		}
		dst[mailcomID] = MessageState{
			Status:         http.StatusOK,
			OutlookID:      msg.ID,
			ParentFolderID: msg.ParentFolderID,
			IsRead:         msg.IsRead,
		}
	}
}

// ScanTaggedMessagesByFolders 按 MAPI 扩展属性 mailcom_id 扫描指定文件夹（含 @odata.nextLink 分页），
// 用于在 Outlook 移动/删除触发 Message ID 轮换后重新定位邮件。
// 若 $batch 子请求出现非 2xx/404 错误（如 429 限流或 5xx）或返回缺失，立即报错中止本轮，
// 避免下游将未扫到的邮件误判为 404 永久删除或漏掉重定向。
func (c *Client) ScanTaggedMessagesByFolders(ctx context.Context, folderIDs []string, top int) (map[string]MessageState, error) {
	if top <= 0 {
		top = 100
	}
	seen := make(map[string]struct{}, len(folderIDs))
	validIDs := make([]string, 0, len(folderIDs))
	for _, id := range folderIDs {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		validIDs = append(validIDs, id)
	}

	byMailcomID := make(map[string]MessageState)
	if len(validIDs) == 0 {
		return byMailcomID, nil
	}

	filterExpr := fmt.Sprintf("id eq '%s'", PropMailcomID)
	encFilter := encodeURIComponent(filterExpr)
	var nextLinks []string

	for i := 0; i < len(validIDs); i += BatchChunkSize {
		end := i + BatchChunkSize
		if end > len(validIDs) {
			end = len(validIDs)
		}
		chunk := validIDs[i:end]
		requests := make([]batchRequestItem, len(chunk))
		for idx, folderID := range chunk {
			requests[idx] = batchRequestItem{
				ID:     strconv.Itoa(idx),
				Method: http.MethodGet,
				URL: fmt.Sprintf(
					"/me/mailFolders/%s/messages?$top=%d&$select=id,parentFolderId,isRead&$expand=singleValueExtendedProperties($filter=%s)",
					encodeURIComponent(folderID),
					top,
					encFilter,
				),
			}
		}

		data, err := c.doJSON(ctx, requestOptions{
			method:  http.MethodPost,
			path:    "/$batch",
			payload: map[string][]batchRequestItem{"requests": requests},
		})
		if err != nil {
			return nil, err
		}
		var env batchResponseEnvelope
		if err := json.Unmarshal(data, &env); err != nil {
			return nil, err
		}
		seenRespIDs := make(map[string]struct{}, len(chunk))
		for _, item := range env.Responses {
			seenRespIDs[item.ID] = struct{}{}
			if item.Status == http.StatusNotFound {
				continue
			}
			if item.Status < 200 || item.Status >= 300 {
				var errEnv struct {
					Error struct {
						Code string `json:"code"`
					} `json:"error"`
				}
				if len(item.Body) > 0 {
					_ = json.Unmarshal(item.Body, &errEnv)
				}
				return nil, &APIError{
					Status: item.Status,
					Method: http.MethodGet,
					Path:   "/$batch/mailFolders/messages",
					Code:   errEnv.Error.Code,
				}
			}
			if len(item.Body) == 0 {
				continue
			}
			var page taggedMessagesPage
			if err := json.Unmarshal(item.Body, &page); err != nil {
				return nil, err
			}
			collectTaggedMessages(page, byMailcomID)
			if page.NextLink != "" {
				nextLinks = append(nextLinks, page.NextLink)
			}
		}
		if len(seenRespIDs) < len(chunk) {
			return nil, fmt.Errorf("Graph /$batch scan returned %d/%d folder responses", len(seenRespIDs), len(chunk))
		}
	}

	for _, startLink := range nextLinks {
		link := startLink
		for pageNum := 1; link != "" && pageNum < maxScanPagesPerFolder; pageNum++ {
			if !strings.HasPrefix(link, GraphBase+"/") {
				return nil, errors.New("unexpected Graph @odata.nextLink origin")
			}
			data, err := c.doJSON(ctx, requestOptions{
				method: http.MethodGet,
				path:   strings.ReplaceAll(link, " ", "%20"),
			})
			if err != nil {
				return nil, err
			}
			if len(data) == 0 {
				break
			}
			var page taggedMessagesPage
			if err := json.Unmarshal(data, &page); err != nil {
				return nil, err
			}
			collectTaggedMessages(page, byMailcomID)
			link = page.NextLink
		}
	}
	return byMailcomID, nil
}

// BatchGetMessageStates 按 20 条上限分批查询消息状态，并通过响应 id 字段还原映射（不依赖返回顺序）。
func (c *Client) BatchGetMessageStates(ctx context.Context, outlookIDs []string) (map[string]MessageState, error) {
	results := make(map[string]MessageState, len(outlookIDs))
	if len(outlookIDs) == 0 {
		return results, nil
	}

	for i := 0; i < len(outlookIDs); i += BatchChunkSize {
		end := i + BatchChunkSize
		if end > len(outlookIDs) {
			end = len(outlookIDs)
		}
		chunk := outlookIDs[i:end]
		requests := make([]batchRequestItem, len(chunk))
		for idx, id := range chunk {
			requests[idx] = batchRequestItem{
				ID:     strconv.Itoa(idx),
				Method: http.MethodGet,
				URL:    fmt.Sprintf("/me/messages/%s?$select=id,parentFolderId,isRead", encodeURIComponent(id)),
			}
		}

		data, err := c.doJSON(ctx, requestOptions{
			method:  http.MethodPost,
			path:    "/$batch",
			payload: map[string][]batchRequestItem{"requests": requests},
		})
		if err != nil {
			return nil, err
		}
		var env batchResponseEnvelope
		if err := json.Unmarshal(data, &env); err != nil {
			return nil, err
		}
		for _, item := range env.Responses {
			idx, convErr := strconv.Atoi(item.ID)
			if convErr != nil || idx < 0 || idx >= len(chunk) {
				continue
			}
			outlookID := chunk[idx]
			if item.Status == http.StatusNotFound {
				results[outlookID] = MessageState{Status: http.StatusNotFound}
				continue
			}
			if item.Status >= 200 && item.Status < 300 && len(item.Body) > 0 {
				var msg struct {
					ID             string `json:"id"`
					ParentFolderID string `json:"parentFolderId"`
					IsRead         bool   `json:"isRead"`
				}
				if err := json.Unmarshal(item.Body, &msg); err != nil {
					continue
				}
				id := msg.ID
				if id == "" {
					id = outlookID
				}
				results[outlookID] = MessageState{
					Status:         item.Status,
					OutlookID:      id,
					ParentFolderID: msg.ParentFolderID,
					IsRead:         msg.IsRead,
				}
			}
		}
	}
	return results, nil
}

// --- 内部 HTTP 请求层 ---

type requestOptions struct {
	method   string
	path     string
	payload  any
	allow404 bool
}

func (c *Client) doJSON(ctx context.Context, opts requestOptions) ([]byte, error) {
	var bodyBytes []byte
	if opts.payload != nil {
		var err error
		bodyBytes, err = json.Marshal(opts.payload)
		if err != nil {
			return nil, err
		}
	}
	return c.doRequest(ctx, opts.method, opts.path, bodyBytes, opts.allow404, false, 0)
}

func (c *Client) doRequest(
	ctx context.Context,
	method string,
	path string,
	bodyBytes []byte,
	allow404 bool,
	retried bool,
	throttleAttempt int,
) ([]byte, error) {
	token, err := c.EnsureAccessToken(ctx)
	if err != nil {
		return nil, err
	}

	targetURL := path
	if !strings.HasPrefix(path, "https://") {
		targetURL = GraphBase + path
	}

	var reader io.Reader
	if bodyBytes != nil {
		reader = bytes.NewReader(bodyBytes)
	}
	req, err := http.NewRequestWithContext(ctx, method, targetURL, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if bodyBytes != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode == http.StatusUnauthorized && !retried {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, drainLimitBytes))
		_ = resp.Body.Close()

		if err := c.refreshAfterUnauthorized(ctx, token); err != nil {
			return nil, err
		}
		return c.doRequest(ctx, method, path, bodyBytes, allow404, true, throttleAttempt)
	}

	if (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable) &&
		throttleAttempt < maxThrottleRetries {
		wait := parseRetryAfter(resp.Header.Get("Retry-After"), c.now(), throttleAttempt)
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, drainLimitBytes))
		_ = resp.Body.Close()

		sleepFn := c.sleep
		if sleepFn == nil {
			sleepFn = sleepWithContext
		}
		if err := sleepFn(ctx, wait); err != nil {
			return nil, err
		}
		return c.doRequest(ctx, method, path, bodyBytes, allow404, retried, throttleAttempt+1)
	}

	if allow404 && resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, drainLimitBytes))
		_ = resp.Body.Close()
		return nil, nil
	}
	if resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, drainLimitBytes))
		_ = resp.Body.Close()
		return nil, nil
	}

	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return nil, err
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errEnv struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &errEnv)
		return nil, &APIError{
			Status: resp.StatusCode,
			Method: method,
			Path:   redactPathQuery(path),
			Code:   errEnv.Error.Code,
		}
	}

	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	return raw, nil
}

// encodeURIComponent 等价 ECMA-262 encodeURIComponent：空格编为 %20，保留 -_.!~*'()，其余 UTF-8 字节 %XX。
func encodeURIComponent(s string) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if (ch >= 'a' && ch <= 'z') ||
			(ch >= 'A' && ch <= 'Z') ||
			(ch >= '0' && ch <= '9') ||
			ch == '-' || ch == '_' || ch == '.' || ch == '!' ||
			ch == '~' || ch == '*' || ch == '\'' || ch == '(' || ch == ')' {
			b.WriteByte(ch)
		} else {
			b.WriteByte('%')
			b.WriteByte(hexDigits[ch>>4])
			b.WriteByte(hexDigits[ch&0x0F])
		}
	}
	return b.String()
}

func redactPathQuery(path string) string {
	if i := strings.IndexByte(path, '?'); i != -1 {
		return path[:i] + "?[redacted]"
	}
	return path
}

func parseRetryAfter(header string, now time.Time, attempt int) time.Duration {
	fallback := time.Duration(1<<attempt) * time.Second
	raw := strings.TrimSpace(header)
	if raw == "" {
		return clampRetryWait(fallback)
	}
	if sec, err := strconv.Atoi(raw); err == nil {
		if sec <= 0 {
			return minRetryAfterWait
		}
		return clampRetryWait(time.Duration(sec) * time.Second)
	}
	if t, err := http.ParseTime(raw); err == nil {
		return clampRetryWait(t.Sub(now))
	}
	return clampRetryWait(fallback)
}

func clampRetryWait(d time.Duration) time.Duration {
	if d < minRetryAfterWait {
		return minRetryAfterWait
	}
	if d > maxRetryAfterWait {
		return maxRetryAfterWait
	}
	return d
}
