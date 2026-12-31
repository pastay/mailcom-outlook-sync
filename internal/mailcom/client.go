package mailcom

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxErrorBodyRunes = 300
	drainLimitBytes   = 64 * 1024
)

var (
	reDispositionUTF8     = regexp.MustCompile(`(?i)filename\*=UTF-8''([^;]+)`)
	reDispositionQuoted   = regexp.MustCompile(`(?i)filename="([^"]+)"`)
	reDispositionUnquoted = regexp.MustCompile(`(?i)(?:^|[;\s])filename=([^;]+)`)
)

// 错误类型体系
type MailComError struct {
	Message string
	Status  int
	Reason  string
}

func (e *MailComError) Error() string { return e.Message }

type ValidationError struct {
	Message string
}

func (e *ValidationError) Error() string { return e.Message }

type AuthError struct {
	Status  int
	Message string
}

func (e *AuthError) Error() string { return e.Message }

type APIError struct {
	Status int
	Method string
	URL    string
	Body   string
}

func (e *APIError) Error() string {
	if snippet := truncateRunes(strings.TrimSpace(e.Body), maxErrorBodyRunes); snippet != "" {
		return fmt.Sprintf("%s %s failed with %d: %s", e.Method, e.URL, e.Status, snippet)
	}
	return fmt.Sprintf("%s %s failed with %d", e.Method, e.URL, e.Status)
}

func IsHTTPStatus(err error, status int) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Status == status
}

// FlexInt64 兼容 Trinity API 中以数字或数字字符串返回的毫秒时间戳与附件大小。
type FlexInt64 int64

func (v *FlexInt64) UnmarshalJSON(data []byte) error {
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
		*v = FlexInt64(i)
		return nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return err
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return fmt.Errorf("invalid non-finite number: %q", s)
	}
	*v = FlexInt64(int64(f))
	return nil
}

// 业务模型
type FolderAttribute struct {
	FolderName     string `json:"folderName,omitempty"`
	FolderFullname string `json:"folderFullname,omitempty"`
	FolderType     string `json:"folderType,omitempty"`
	SystemFolder   bool   `json:"systemFolder,omitempty"`
}

type Folder struct {
	FolderIdentifier string          `json:"folderIdentifier,omitempty"`
	Attribute        FolderAttribute `json:"attribute"`
	Folders          []Folder        `json:"folders,omitempty"`
}

func FlattenFolders(folders []Folder) []Folder {
	var out []Folder
	for _, f := range folders {
		out = append(out, f)
		if len(f.Folders) > 0 {
			out = append(out, FlattenFolders(f.Folders)...)
		}
	}
	return out
}

type MailAttribute struct {
	MailIdentifier             string    `json:"mailIdentifier,omitempty"`
	FolderIdentifier           string    `json:"folderIdentifier,omitempty"`
	FolderType                 string    `json:"folderType,omitempty"`
	InternalDate               FlexInt64 `json:"internalDate,omitempty"`
	Read                       bool      `json:"read,omitempty"`
	Flagged                    bool      `json:"flagged,omitempty"`
	HasDownloadableAttachments bool      `json:"hasDownloadableAttachments,omitempty"`
}

type MailHeader struct {
	From    string    `json:"from,omitempty"`
	To      []string  `json:"to,omitempty"`
	Cc      []string  `json:"cc,omitempty"`
	Bcc     []string  `json:"bcc,omitempty"`
	Subject string    `json:"subject,omitempty"`
	Date    FlexInt64 `json:"date,omitempty"`
}

type MailAttachment struct {
	AttachmentURI  string    `json:"attachmentURI"`
	Filename       string    `json:"filename,omitempty"`
	ContentType    string    `json:"contentType,omitempty"`
	EstimatedSize  FlexInt64 `json:"estimatedSize,omitempty"`
	Size           FlexInt64 `json:"size,omitempty"`
	AttachmentSize FlexInt64 `json:"attachmentSize,omitempty"`
}

// ByteSize 兼容 maildotcom-sdk 的 estimatedSize 及 sync-engine.mjs 使用的 size/attachmentSize 兜底。
func (a MailAttachment) ByteSize() int64 {
	if a.EstimatedSize > 0 {
		return int64(a.EstimatedSize)
	}
	if a.Size > 0 {
		return int64(a.Size)
	}
	return int64(a.AttachmentSize)
}

type MailAttachments struct {
	Attachment []MailAttachment `json:"attachment,omitempty"`
}

type MailMessage struct {
	MailURI     string          `json:"mailURI"`
	Attribute   MailAttribute   `json:"attribute"`
	MailHeader  MailHeader      `json:"mailHeader"`
	Attachments MailAttachments `json:"attachments"`
}

func (m MailMessage) ID() string {
	if id := strings.TrimSpace(m.Attribute.MailIdentifier); id != "" {
		return id
	}
	if m.MailURI == "" {
		return ""
	}
	id, err := NormalizeMailID(m.MailURI)
	if err != nil {
		return ""
	}
	return id
}

func (m MailMessage) TimestampMs() int64 {
	if m.Attribute.InternalDate > 0 {
		return int64(m.Attribute.InternalDate)
	}
	if m.MailHeader.Date > 0 {
		return int64(m.MailHeader.Date)
	}
	return 0
}

type MessagesResponse struct {
	Mail        []MailMessage `json:"mail"`
	TotalCount  int           `json:"totalCount"`
	UnreadCount int           `json:"unreadCount"`
}

type ListMailOptions struct {
	Amount      int
	OrderBy     string
	Condition   string
	TagsShowAll *bool
}

type AttachmentInput struct {
	ContentType string
	Filename    string
	Data        []byte // 必须非 nil；空附件传 []byte{}
}

type SendMailInput struct {
	From                      string
	To                        []string
	Cc                        []string
	Bcc                       []string
	Subject                   string
	HTMLBody                  string
	Attachments               []AttachmentInput
	Priority                  string
	DateMs                    int64
	DispositionNotificationTo []string
	UUID                      string
}

type DownloadedAttachment struct {
	Data        []byte
	ContentType string
	Filename    string
}

type BatchUpdateItem struct {
	Status int    `json:"status"`
	Detail string `json:"detail,omitempty"`
}

type BatchUpdateResult map[string]BatchUpdateItem

func AssertBatchSuccess(result BatchUpdateResult, mailID string) error {
	if len(result) != 1 {
		return &MailComError{
			Message: fmt.Sprintf("mail.com action response did not match target message (entries=%d)", len(result)),
			Reason:  fmt.Sprintf("entry-count-mismatch:%d", len(result)),
		}
	}
	normTarget, err := NormalizeMailID(mailID)
	if err != nil {
		return err
	}
	for k, item := range result {
		normKey, err := NormalizeMailID(k)
		if err != nil || normKey != normTarget {
			return &MailComError{
				Message: fmt.Sprintf("mail.com action response did not match target message (status %d)", item.Status),
				Status:  item.Status,
				Reason:  fmt.Sprintf("key-mismatch:err=%t:status=%d", err != nil, item.Status),
			}
		}
		if item.Status < 200 || item.Status >= 300 {
			return &MailComError{
				Message: fmt.Sprintf("mail.com action rejected (status %d)", item.Status),
				Status:  item.Status,
				Reason:  fmt.Sprintf("item-rejected:status=%d", item.Status),
			}
		}
	}
	return nil
}

func BatchItemNotFound(result BatchUpdateResult, mailID string) bool {
	if len(result) != 1 {
		return false
	}
	normTarget, err := NormalizeMailID(mailID)
	if err != nil {
		return false
	}
	for k, item := range result {
		normKey, err := NormalizeMailID(k)
		return err == nil && normKey == normTarget && item.Status == http.StatusNotFound
	}
	return false
}

// Client 实现
type ClientOptions struct {
	Email      string
	Store      SessionStore
	HTTPClient *http.Client
}

type Client struct {
	email      string
	store      SessionStore
	httpClient *http.Client
	now        func() time.Time

	mu      sync.RWMutex
	session *TokenSession

	refreshMu sync.Mutex // 串行化 Login / Refresh，避免并发顶掉轮换 Refresh Token
}

func NewClient(opts ClientOptions) (*Client, error) {
	email := accountKey(opts.Email)
	if email == "" || !strings.Contains(email, "@") {
		return nil, &ValidationError{Message: "valid mail.com email is required"}
	}
	if opts.Store == nil {
		return nil, &ValidationError{Message: "session store is required"}
	}
	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{
		email:      email,
		store:      opts.Store,
		httpClient: hc,
		now:        time.Now,
	}, nil
}

func (c *Client) currentSession() *TokenSession {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.session == nil {
		return nil
	}
	cp := *c.session
	return &cp
}

func (c *Client) setSession(sess *TokenSession) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if sess == nil {
		c.session = nil
		return
	}
	cp := *sess
	c.session = &cp
}

// Login 加载本地会话并校验有效性；仅当服务端明确拒绝 refresh_token（*AuthError）时清除会话文件。
func (c *Client) Login(ctx context.Context) (*TokenSession, error) {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()

	cached, err := c.store.Load(c.email)
	if err != nil {
		return nil, err
	}
	if cached != nil && accountKey(cached.AccountEmail) != c.email {
		_ = c.store.Delete(c.email)
		cached = nil
	}
	if cached != nil && cached.AccessToken != "" && c.ValidateToken(ctx, cached.AccessToken) {
		c.setSession(cached)
		return c.currentSession(), nil
	}
	if cached != nil && cached.RefreshToken != "" {
		c.setSession(cached)
		sess, err := c.refreshLocked(ctx, cached.RefreshToken)
		if err == nil {
			return sess, nil
		}
		var authErr *AuthError
		if errors.As(err, &authErr) {
			c.setSession(nil)
			_ = c.store.Delete(c.email)
		}
		return nil, err
	}
	return nil, &AuthError{Message: "no valid cached mail.com session; run setup mailcom first"}
}

// Refresh 主动刷新当前 refresh token。
func (c *Client) Refresh(ctx context.Context) (*TokenSession, error) {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()

	cur := c.currentSession()
	if cur == nil || cur.RefreshToken == "" {
		return nil, &AuthError{Message: "no refresh token available"}
	}
	sess, err := c.refreshLocked(ctx, cur.RefreshToken)
	if err != nil {
		var authErr *AuthError
		if errors.As(err, &authErr) {
			c.setSession(nil)
			_ = c.store.Delete(c.email)
		}
		return nil, err
	}
	return sess, nil
}

func (c *Client) refreshAfterUnauthorized(ctx context.Context, failedAccessToken string) error {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()

	cur := c.currentSession()
	// 并发防抖：其他 goroutine 已完成刷新并换发新 access token，直接跳过
	if cur != nil && cur.AccessToken != "" && cur.AccessToken != failedAccessToken {
		return nil
	}
	if cur == nil || cur.RefreshToken == "" {
		return &AuthError{Message: "no refresh token available"}
	}
	if _, err := c.refreshLocked(ctx, cur.RefreshToken); err != nil {
		var authErr *AuthError
		if errors.As(err, &authErr) {
			c.setSession(nil)
			_ = c.store.Delete(c.email)
		}
		return err
	}
	return nil
}

type oauthTokenResponse struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	ExpiresIn        int64  `json:"expires_in"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

func (c *Client) refreshLocked(ctx context.Context, refreshToken string) (*TokenSession, error) {
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("scope", FullAccessScope)

	tok, err := c.oauthToken(ctx, form)
	if err != nil {
		return nil, err
	}
	if tok.AccessToken == "" {
		return nil, &AuthError{Message: "OAuth response did not include access_token"}
	}

	nowMs := c.now().UnixMilli()
	prev := c.currentSession()
	createdAt := nowMs
	if prev != nil && prev.CreatedAt > 0 {
		createdAt = prev.CreatedAt
	}
	nextRT := tok.RefreshToken
	if nextRT == "" {
		nextRT = refreshToken
	}

	next := TokenSession{
		AccessToken:  tok.AccessToken,
		RefreshToken: nextRT,
		AccountEmail: c.email,
		CreatedAt:    createdAt,
		UpdatedAt:    nowMs,
	}
	if tok.ExpiresIn > 0 {
		next.ExpiresAt = nowMs + tok.ExpiresIn*1000
	}

	c.setSession(&next)
	if err := c.store.Save(c.email, next); err != nil {
		return nil, err
	}
	return &next, nil
}

// ExchangeAuthCode 供 setup mailcom (browser/cli) 使用 PKCE code 换取 OAuth Token。
func (c *Client) ExchangeAuthCode(ctx context.Context, code, codeVerifier string) (*TokenSession, error) {
	code = strings.TrimSpace(code)
	codeVerifier = strings.TrimSpace(codeVerifier)
	if code == "" || codeVerifier == "" {
		return nil, &ValidationError{Message: "authorization code and code_verifier are required"}
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", AndroidRedirectURI)
	form.Set("client_id", AndroidClientID)
	form.Set("code_verifier", codeVerifier)

	tok, err := c.oauthToken(ctx, form)
	if err != nil {
		return nil, err
	}
	if tok.AccessToken == "" || tok.RefreshToken == "" {
		return nil, &AuthError{Message: "OAuth token exchange missing access_token or refresh_token"}
	}

	nowMs := c.now().UnixMilli()
	sess := TokenSession{
		AccessToken:  tok.AccessToken,
		RefreshToken: tok.RefreshToken,
		AccountEmail: c.email,
		CreatedAt:    nowMs,
		UpdatedAt:    nowMs,
	}
	if tok.ExpiresIn > 0 {
		sess.ExpiresAt = nowMs + tok.ExpiresIn*1000
	}
	return &sess, nil
}

func (c *Client) oauthToken(ctx context.Context, form url.Values) (*oauthTokenResponse, error) {
	return postAndroidOAuthToken(ctx, c.httpClient, form)
}

// ValidateToken 使用只读 GET folders 替代不稳定的 HEAD MobSI/UserData。
func (c *Client) ValidateToken(ctx context.Context, token string) bool {
	if token == "" {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, MailboxBase+"/folders?absoluteURI=false", nil)
	if err != nil {
		return false
	}
	ApplyAppHeaders(req.Header.Set)
	req.Header.Set("Accept", MIMEFolders)
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, drainLimitBytes))
		_ = resp.Body.Close()
	}()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

// 文件夹接口
func (c *Client) ListFolders(ctx context.Context) ([]Folder, error) {
	res, err := c.doRequest(ctx, requestOptions{
		method: http.MethodGet,
		url:    MailboxBase + "/folders?absoluteURI=false",
		accept: MIMEFolders,
		auth:   true,
	}, false)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Folders []Folder `json:"folders"`
	}
	if err := json.Unmarshal(res.body, &payload); err != nil {
		return nil, err
	}
	if payload.Folders == nil {
		return []Folder{}, nil
	}
	return payload.Folders, nil
}

func (c *Client) CreateFolder(ctx context.Context, name, folderType string) (*Folder, error) {
	if strings.TrimSpace(name) == "" {
		return nil, &ValidationError{Message: "folder name is required"}
	}
	if folderType == "" {
		folderType = "USER_DEFINED"
	}
	raw, err := json.Marshal(struct {
		FolderName string `json:"folderName"`
		FolderType string `json:"folderType"`
	}{
		FolderName: name,
		FolderType: folderType,
	})
	if err != nil {
		return nil, err
	}
	res, err := c.doRequest(ctx, requestOptions{
		method:      http.MethodPost,
		url:         MailboxBase + "/Folder?absoluteURI=false",
		accept:      MIMEFolder,
		contentType: MIMEFolderCreate,
		body:        raw,
		auth:        true,
	}, false)
	if err != nil {
		return nil, err
	}
	var folder Folder
	if err := json.Unmarshal(res.body, &folder); err != nil {
		return nil, err
	}
	return &folder, nil
}

// 邮件读取与附件下载
func (c *Client) ListByFolder(ctx context.Context, folderID string, opts ListMailOptions) (*MessagesResponse, error) {
	normID, err := NormalizeFolderID(folderID)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("absoluteURI", "false")
	orderBy := opts.OrderBy
	if orderBy == "" {
		orderBy = "INTERNALDATE desc"
	}
	q.Set("orderBy", orderBy)
	if opts.Amount > 0 {
		q.Set("amount", strconv.Itoa(opts.Amount))
	}
	if opts.Condition != "" {
		q.Set("condition", opts.Condition)
	}
	if opts.TagsShowAll != nil {
		q.Set("tagsShowAll", strconv.FormatBool(*opts.TagsShowAll))
	}

	endpoint := fmt.Sprintf("%s/Folder/%s/Mail?%s", MailboxBase, url.PathEscape(normID), q.Encode())
	res, err := c.doRequest(ctx, requestOptions{
		method: http.MethodGet,
		url:    endpoint,
		accept: MIMEMessages,
		auth:   true,
	}, false)
	if err != nil {
		return nil, err
	}
	var msgResp MessagesResponse
	if err := json.Unmarshal(res.body, &msgResp); err != nil {
		return nil, err
	}
	if msgResp.Mail == nil {
		msgResp.Mail = []MailMessage{}
	}
	return &msgResp, nil
}

// GetBody 读取 HTML 正文，绝不自动触发 markRead。
func (c *Client) GetBody(ctx context.Context, mailID string) (string, error) {
	normID, err := NormalizeMailID(mailID)
	if err != nil {
		return "", err
	}
	endpoint := fmt.Sprintf("%s/Mail/%s/Body?absoluteURI=false", MailboxBase, url.PathEscape(normID))
	res, err := c.doRequest(ctx, requestOptions{
		method: http.MethodGet,
		url:    endpoint,
		accept: MIMEBodyHTML,
		auth:   true,
	}, false)
	if err != nil {
		return "", err
	}
	return string(res.body), nil
}

func (c *Client) DownloadAttachment(ctx context.Context, mailID, attachmentID string) (*DownloadedAttachment, error) {
	normMailID, err := NormalizeMailID(mailID)
	if err != nil {
		return nil, err
	}
	normAttID, err := NormalizeAttachmentID(attachmentID)
	if err != nil {
		return nil, err
	}
	endpoint := fmt.Sprintf("%s/Mail/%s/Attachment/%s", MailboxBase, url.PathEscape(normMailID), url.PathEscape(normAttID))
	res, err := c.doRequest(ctx, requestOptions{
		method: http.MethodGet,
		url:    endpoint,
		auth:   true,
	}, false)
	if err != nil {
		return nil, err
	}
	return &DownloadedAttachment{
		Data:        res.body,
		ContentType: res.headers.Get("Content-Type"),
		Filename:    filenameFromContentDisposition(res.headers.Get("Content-Disposition")),
	}, nil
}

// 发件接口（SSE）
type encodedAttachment struct {
	ContentType string `json:"contentType"`
	Filename    string `json:"filename"`
	Base64Data  string `json:"base64data"` // 不可加 omitempty，空附件须显式序列化为 ""
}

type minimalMailHeader struct {
	From                      string   `json:"from"`
	To                        []string `json:"to"`
	Cc                        []string `json:"cc"`
	Bcc                       []string `json:"bcc"`
	Subject                   string   `json:"subject"`
	Date                      int64    `json:"date"`
	Priority                  string   `json:"priority"`
	DispositionNotificationTo []string `json:"dispositionNotificationTo,omitempty"`
}

type minimalMailPayload struct {
	MailHeader  minimalMailHeader   `json:"mailHeader"`
	HTMLBody    string              `json:"htmlBody"`
	Attachments []encodedAttachment `json:"attachments"`
}

func (c *Client) Send(ctx context.Context, input SendMailInput) (*SubmissionResult, error) {
	var totalBytes int64
	encodedAtts := make([]encodedAttachment, 0, len(input.Attachments))
	for _, att := range input.Attachments {
		if att.Data == nil {
			return nil, &ValidationError{Message: fmt.Sprintf("attachment %q requires data", att.Filename)}
		}
		totalBytes += int64(len(att.Data))
		if totalBytes > MaxTotalAttachmentBytes {
			return nil, &ValidationError{
				Message: fmt.Sprintf("attachments exceed the 25 MB limit (%d bytes > %d bytes)", totalBytes, MaxTotalAttachmentBytes),
			}
		}
		encodedAtts = append(encodedAtts, encodedAttachment{
			ContentType: att.ContentType,
			Filename:    att.Filename,
			Base64Data:  base64.StdEncoding.EncodeToString(att.Data),
		})
	}

	from := strings.TrimSpace(input.From)
	if from == "" {
		from = c.email
	}
	priority := input.Priority
	if priority == "" {
		priority = "3"
	}
	dateMs := input.DateMs
	if dateMs == 0 {
		dateMs = c.now().UnixMilli()
	}
	txUUID := input.UUID
	if txUUID == "" {
		var err error
		txUUID, err = newUUIDv4()
		if err != nil {
			return nil, err
		}
	}

	payload := minimalMailPayload{
		MailHeader: minimalMailHeader{
			From:                      from,
			To:                        nonNilSlice(input.To),
			Cc:                        nonNilSlice(input.Cc),
			Bcc:                       nonNilSlice(input.Bcc),
			Subject:                   input.Subject,
			Date:                      dateMs,
			Priority:                  priority,
			DispositionNotificationTo: input.DispositionNotificationTo,
		},
		HTMLBody:    input.HTMLBody,
		Attachments: encodedAtts,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	q := url.Values{}
	q.Set("@SUBMISSION-TRANSIENT-UUID", txUUID)
	q.Set("MailSizeLimitExceededExceptionMapper.explicitCode", "true")
	endpoint := fmt.Sprintf("%s/Mailsubmission?%s", MailboxBase, q.Encode())

	res, err := c.doRequest(ctx, requestOptions{
		method:      http.MethodPost,
		url:         endpoint,
		accept:      MIMEEventStream,
		contentType: MIMEMinimalMailMessage,
		body:        raw,
		auth:        true,
	}, false)
	if err != nil {
		return nil, err
	}

	parsed, err := ParseMailSubmissionResult(string(res.body))
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

// 邮件操作与永久删除
func (c *Client) MarkRead(ctx context.Context, mailID string) (BatchUpdateResult, error) {
	return c.batchUpdate(ctx, mailID, map[string]any{"read": true})
}

func (c *Client) MarkUnread(ctx context.Context, mailID string) (BatchUpdateResult, error) {
	return c.batchUpdate(ctx, mailID, map[string]any{"read": false})
}

func (c *Client) MarkSpam(ctx context.Context, mailID string) (BatchUpdateResult, error) {
	return c.batchUpdate(ctx, mailID, map[string]any{"folderType": "SPAM", "flagged": false})
}

func (c *Client) MarkNotSpam(ctx context.Context, mailID string) (BatchUpdateResult, error) {
	return c.batchUpdate(ctx, mailID, map[string]any{"folderType": "INBOX", "flagged": false})
}

func (c *Client) MoveToTrash(ctx context.Context, mailID string) (BatchUpdateResult, error) {
	return c.batchUpdate(ctx, mailID, map[string]any{"folderType": "TRASH", "flagged": false})
}

func (c *Client) MoveToFolder(ctx context.Context, mailID, folderID string) (BatchUpdateResult, error) {
	fURI, err := FolderURI(folderID)
	if err != nil {
		return nil, err
	}
	return c.batchUpdate(ctx, mailID, map[string]any{"folderURI": fURI})
}

func (c *Client) batchUpdate(ctx context.Context, mailID string, patch map[string]any) (BatchUpdateResult, error) {
	uri, err := MailURI(mailID)
	if err != nil {
		return nil, err
	}
	bodyMap := make(map[string]any, len(patch)+1)
	for k, v := range patch {
		bodyMap[k] = v
	}
	bodyMap["mailURIs"] = []string{uri}

	raw, err := json.Marshal(bodyMap)
	if err != nil {
		return nil, err
	}
	res, err := c.doRequest(ctx, requestOptions{
		method:      http.MethodPost,
		url:         MailboxBase + "/MailBatchUpdate",
		accept:      MIMEBatchUpdateResult,
		contentType: MIMEBatchUpdate,
		body:        raw,
		auth:        true,
	}, false)
	if err != nil {
		return nil, err
	}
	var out BatchUpdateResult
	if err := json.Unmarshal(res.body, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) DeletePermanent(ctx context.Context, mailID string) error {
	uri, err := MailURI(mailID)
	if err != nil {
		return err
	}
	form := url.Values{}
	form.Add("mailURI", uri)
	form.Set("moveToTrash", "false")

	_, err = c.doRequest(ctx, requestOptions{
		method:      http.MethodPost,
		url:         MailboxBase + "/MailBatchDelete",
		accept:      "*/*",
		contentType: MIMEFormURLEncoded,
		body:        []byte(form.Encode()),
		auth:        true,
		voidBody:    true,
	}, false)
	return err
}

// 内部 HTTP 传输层（含 401 并发防抖刷新与请求体重建）
type requestOptions struct {
	method      string
	url         string
	accept      string
	contentType string
	body        []byte
	auth        bool
	voidBody    bool
}

type httpResponse struct {
	body    []byte
	headers http.Header
}

func (c *Client) ensureAccessToken(ctx context.Context) (string, error) {
	if cur := c.currentSession(); cur != nil && cur.AccessToken != "" {
		return cur.AccessToken, nil
	}
	sess, err := c.Login(ctx)
	if err != nil {
		return "", err
	}
	return sess.AccessToken, nil
}

func (c *Client) doRequest(ctx context.Context, opts requestOptions, retried bool) (*httpResponse, error) {
	var usedToken string
	if opts.auth {
		var err error
		usedToken, err = c.ensureAccessToken(ctx)
		if err != nil {
			return nil, err
		}
	}

	var bodyReader io.Reader
	if opts.body != nil {
		bodyReader = bytes.NewReader(opts.body)
	}
	req, err := http.NewRequestWithContext(ctx, opts.method, opts.url, bodyReader)
	if err != nil {
		return nil, err
	}
	ApplyAppHeaders(req.Header.Set)
	if opts.accept != "" {
		req.Header.Set("Accept", opts.accept)
	}
	if opts.contentType != "" {
		req.Header.Set("Content-Type", opts.contentType)
	}
	if opts.auth && usedToken != "" {
		req.Header.Set("Authorization", "Bearer "+usedToken)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode == http.StatusUnauthorized && opts.auth && !retried {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, drainLimitBytes))
		_ = resp.Body.Close()

		if err := c.refreshAfterUnauthorized(ctx, usedToken); err != nil {
			return nil, err
		}
		return c.doRequest(ctx, opts, true)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, drainLimitBytes))
		_ = resp.Body.Close()
		return nil, &APIError{
			Status: resp.StatusCode,
			Method: opts.method,
			URL:    redactURLQuery(opts.url),
			Body:   string(errBody),
		}
	}

	if opts.voidBody || resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, drainLimitBytes))
		_ = resp.Body.Close()
		return &httpResponse{headers: resp.Header}, nil
	}

	data, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return nil, err
	}
	return &httpResponse{body: data, headers: resp.Header}, nil
}

// 辅助工具函数
func nonNilSlice(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func newUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}

func redactURLQuery(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		if i := strings.IndexByte(rawURL, '?'); i != -1 {
			return rawURL[:i] + "?[redacted]"
		}
		return rawURL
	}
	if parsed.RawQuery == "" {
		return rawURL
	}
	return parsed.Scheme + "://" + parsed.Host + parsed.EscapedPath() + "?[redacted]"
}

func filenameFromContentDisposition(value string) string {
	if value == "" {
		return ""
	}
	if m := reDispositionUTF8.FindStringSubmatch(value); len(m) == 2 {
		decoded, err := url.PathUnescape(strings.TrimSpace(m[1]))
		if err != nil {
			decoded = strings.TrimSpace(m[1])
		}
		return safeAttachmentFilename(decoded)
	}
	if m := reDispositionQuoted.FindStringSubmatch(value); len(m) == 2 {
		return safeAttachmentFilename(m[1])
	}
	if m := reDispositionUnquoted.FindStringSubmatch(value); len(m) == 2 {
		return safeAttachmentFilename(strings.TrimSpace(m[1]))
	}
	return ""
}

func safeAttachmentFilename(value string) string {
	cleaned := strings.ReplaceAll(value, "\x00", "")
	cleaned = strings.TrimSpace(cleaned)
	cleaned = strings.ReplaceAll(cleaned, "\\", "/")
	parts := strings.Split(cleaned, "/")
	for i := len(parts) - 1; i >= 0; i-- {
		seg := strings.TrimSpace(parts[i])
		if seg == "" {
			continue
		}
		if seg == "." || seg == ".." {
			return ""
		}
		return seg
	}
	return ""
}
