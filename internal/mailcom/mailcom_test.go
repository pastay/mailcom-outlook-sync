package mailcom

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func makeResp(status int, contentType, body string) *http.Response {
	h := make(http.Header)
	if contentType != "" {
		h.Set("Content-Type", contentType)
	}
	return &http.Response{
		StatusCode: status,
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func readReqBody(t *testing.T, r *http.Request) []byte {
	t.Helper()
	if r.Body == nil {
		return nil
	}
	b, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatalf("read request body: %v", err)
	}
	return b
}

func newTestClient(t *testing.T, store SessionStore, fn roundTripFunc) *Client {
	t.Helper()
	c, err := NewClient(ClientOptions{
		Email:      "User@Mail.com",
		Store:      store,
		HTTPClient: &http.Client{Transport: fn},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return c
}

func seedSession(t *testing.T, store SessionStore, access, refresh string) {
	t.Helper()
	err := store.Save("user@mail.com", TokenSession{
		AccessToken:  access,
		RefreshToken: refresh,
		CreatedAt:    1700000000000,
		UpdatedAt:    1700000000000,
	})
	if err != nil {
		t.Fatalf("seedSession: %v", err)
	}
}

// --- id.go ---

func TestIDNormalizationAndValidation(t *testing.T) {
	got, err := NormalizeMailID("1779827702348204390")
	if err != nil || got != "1779827702348204390" {
		t.Fatalf("plain mail id: %q %v", got, err)
	}
	got, err = NormalizeMailID("../../Mail/abc+def%201?x=1")
	if err != nil || got != "abc+def 1" {
		t.Fatalf("uri mail id (must preserve +): %q %v", got, err)
	}
	got, err = NormalizeAttachmentID("../../Mail/1/Attachment/MF8x")
	if err != nil || got != "MF8x" {
		t.Fatalf("attachment id: %q %v", got, err)
	}
	got, err = NormalizeFolderID("/Folder/1779585431329104530")
	if err != nil || got != "1779585431329104530" {
		t.Fatalf("folder id: %q %v", got, err)
	}
	mURI, err := MailURI("../../Mail/123")
	if err != nil || mURI != "../../Mail/123" {
		t.Fatalf("MailURI: %q %v", mURI, err)
	}
	fURI, err := FolderURI("456")
	if err != nil || fURI != "/Folder/456" {
		t.Fatalf("FolderURI: %q %v", fURI, err)
	}

	for _, bad := range []string{"", "   ", "../../Mail/", "/Mail/"} {
		if _, err := NormalizeMailID(bad); err == nil {
			t.Fatalf("expected ValidationError for %q", bad)
		} else {
			var vErr *ValidationError
			if !errors.As(err, &vErr) {
				t.Fatalf("expected *ValidationError, got %T", err)
			}
		}
	}
	for _, bad := range []string{"/Folder/", "../../Folder/"} {
		if _, err := NormalizeFolderID(bad); err == nil {
			t.Fatalf("expected ValidationError for folder %q", bad)
		}
	}
	for _, bad := range []string{"/Attachment/", "../../Attachment/"} {
		if _, err := NormalizeAttachmentID(bad); err == nil {
			t.Fatalf("expected ValidationError for attachment %q", bad)
		}
	}
}

func TestFlexInt64ParsingAndNonFiniteRejection(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want FlexInt64
	}{
		{`1700000000123`, 1700000000123},
		{`"1700000000123"`, 1700000000123},
		{`"42.0"`, 42},
		{`""`, 0},
		{`null`, 0},
	} {
		var got FlexInt64
		if err := json.Unmarshal([]byte(tc.raw), &got); err != nil || got != tc.want {
			t.Errorf("Unmarshal(%s): got=%d err=%v, want=%d", tc.raw, got, err, tc.want)
		}
	}
	for _, bad := range []string{`"NaN"`, `"Inf"`, `"-Inf"`, `"+Inf"`, `"Infinity"`, `"-Infinity"`} {
		var got FlexInt64
		if err := json.Unmarshal([]byte(bad), &got); err == nil {
			t.Errorf("Unmarshal(%s): expected error for non-finite number, got %d", bad, got)
		}
	}
}

// --- sse.go ---

func TestSSEParsingAndSubmissionResult(t *testing.T) {
	okSSE := ": keepalive\r\nid: 1\r\nevent: success\r\ndata: ../uas/Mailsubmission/-1/%3Ctrinity-id%40host%3E\r\n\r\n"
	res, err := ParseMailSubmissionResult(okSSE)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if res.MessageID != "<trinity-id@host>" {
		t.Fatalf("unexpected messageId: %q", res.MessageID)
	}

	errSSE := "id: 1\nevent: error\ndata: 400\ndata: BAD_REQ\n\n"
	_, err = ParseMailSubmissionResult(errSSE)
	var mcErr *MailComError
	if !errors.As(err, &mcErr) || !strings.Contains(mcErr.Error(), "400\nBAD_REQ") {
		t.Fatalf("expected *MailComError with error data, got: %v", err)
	}

	_, err = ParseMailSubmissionResult("id: 1\nevent: update\ndata: pending\n\n")
	if !errors.As(err, &mcErr) || !strings.Contains(mcErr.Error(), "did not return a success event") {
		t.Fatalf("expected missing success *MailComError, got: %v", err)
	}
}

// --- session.go ---

func TestFileSessionStoreCompatibilityAndRecovery(t *testing.T) {
	dir := t.TempDir()
	store := NewFileSessionStore(dir)

	// 1. 格式、权限、email 绑定与原子替换
	seedSession(t, store, "access-1", "refresh-1")
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 file, got %d (%v)", len(entries), err)
	}
	reName := regexp.MustCompile(`^acct-[a-f0-9]{12}-1700000000000\.json$`)
	if !reName.MatchString(entries[0].Name()) {
		t.Fatalf("filename mismatch: %s", entries[0].Name())
	}
	dInfo, _ := os.Stat(dir)
	fInfo, _ := os.Stat(filepath.Join(dir, entries[0].Name()))
	if dInfo.Mode().Perm() != 0o700 || fInfo.Mode().Perm() != 0o600 {
		t.Fatalf("unexpected perms: dir=%o file=%o", dInfo.Mode().Perm(), fInfo.Mode().Perm())
	}

	// 新时间戳覆盖后应只保留最新文件且无 .tmp 残留
	if err := store.Save("user@mail.com", TokenSession{
		AccessToken:  "access-2",
		RefreshToken: "refresh-2",
		CreatedAt:    1700000005000,
		UpdatedAt:    1700000005000,
	}); err != nil {
		t.Fatalf("Save overwrite: %v", err)
	}
	entries, _ = os.ReadDir(dir)
	if len(entries) != 1 || !strings.HasSuffix(entries[0].Name(), "-1700000005000.json") {
		t.Fatalf("expected single latest file, got %+v", entries)
	}
	loaded, err := store.Load("USER@mail.com")
	if err != nil || loaded == nil || loaded.AccessToken != "access-2" || loaded.AccountEmail != "user@mail.com" {
		t.Fatalf("unexpected loaded session: %+v %v", loaded, err)
	}

	// 2. 防止可读字符碰撞（a+b vs a_b）
	if err := store.Save("a+b@mail.com", TokenSession{AccessToken: "plus", RefreshToken: "r", CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if err := store.Save("a_b@mail.com", TokenSession{AccessToken: "under", RefreshToken: "r", CreatedAt: 2}); err != nil {
		t.Fatal(err)
	}
	lp, _ := store.Load("a+b@mail.com")
	lu, _ := store.Load("a_b@mail.com")
	if lp == nil || lp.AccessToken != "plus" || lu == nil || lu.AccessToken != "under" {
		t.Fatalf("hash prefix collision: %+v %+v", lp, lu)
	}

	// 3. 损坏 JSON / 非对象 JSON 自动删除并返回 nil
	corruptDir := t.TempDir()
	cStore := NewFileSessionStore(corruptDir)
	seedSession(t, cStore, "a", "r")
	cEntries, _ := os.ReadDir(corruptDir)
	badPath := filepath.Join(corruptDir, cEntries[0].Name())
	if err := os.WriteFile(badPath, []byte(`{"accessToken":`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := cStore.Load("user@mail.com")
	if err != nil || got != nil {
		t.Fatalf("expected nil recovery for corrupt json, got %+v %v", got, err)
	}
	cEntries, _ = os.ReadDir(corruptDir)
	if len(cEntries) != 0 {
		t.Fatalf("expected corrupt file removed, got %+v", cEntries)
	}
}

// --- client.go auth & recovery ---

func TestLoginUsesFoldersValidationAndHandlesErrors(t *testing.T) {
	ctx := context.Background()

	// A. 有效缓存直接通过 GET folders 校验（不访问 MobSI）
	t.Run("valid-cache", func(t *testing.T) {
		store := NewMemorySessionStore()
		seedSession(t, store, "good-at", "good-rt")
		var seenMethod, seenURL, seenAccept, seenApp string
		c := newTestClient(t, store, func(r *http.Request) (*http.Response, error) {
			seenMethod = r.Method
			seenURL = r.URL.String()
			seenAccept = r.Header.Get("Accept")
			seenApp = r.Header.Get("X-Ui-App")
			return makeResp(200, "application/json", `{"folders":[]}`), nil
		})
		sess, err := c.Login(ctx)
		if err != nil || sess.AccessToken != "good-at" {
			t.Fatalf("Login: %+v %v", sess, err)
		}
		if seenMethod != http.MethodGet || !strings.HasSuffix(seenURL, "/folders?absoluteURI=false") ||
			seenAccept != MIMEFolders || seenApp != XUiAppHeader {
			t.Fatalf("unexpected validation request: %s %s accept=%s app=%s", seenMethod, seenURL, seenAccept, seenApp)
		}
	})

	// B. accountEmail 不匹配时立即清除且不发起网络请求
	t.Run("email-mismatch", func(t *testing.T) {
		store := NewMemorySessionStore()
		store.sessions["user@mail.com"] = TokenSession{AccessToken: "x", RefreshToken: "y", AccountEmail: "other@mail.com"}
		called := false
		c := newTestClient(t, store, func(r *http.Request) (*http.Response, error) {
			called = true
			return nil, errors.New("should not be called")
		})
		_, err := c.Login(ctx)
		var authErr *AuthError
		if !errors.As(err, &authErr) || called {
			t.Fatalf("expected AuthError without HTTP call, err=%v called=%v", err, called)
		}
		if left, _ := store.Load("user@mail.com"); left != nil {
			t.Fatalf("expected mismatched session deleted")
		}
	})

	// C. refresh 遇网络错误保留本地会话
	t.Run("refresh-network-error-keeps-session", func(t *testing.T) {
		store := NewMemorySessionStore()
		seedSession(t, store, "expired-at", "keep-rt")
		c := newTestClient(t, store, func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/token" {
				return nil, errors.New("dial tcp timeout")
			}
			return makeResp(401, "application/json", `{}`), nil
		})
		if _, err := c.Login(ctx); err == nil || !strings.Contains(err.Error(), "timeout") {
			t.Fatalf("expected timeout error, got %v", err)
		}
		if kept, _ := store.Load("user@mail.com"); kept == nil || kept.RefreshToken != "keep-rt" {
			t.Fatalf("session must be kept on network error, got %+v", kept)
		}
	})

	// D. refresh 遇 503 保留本地会话
	t.Run("refresh-503-keeps-session", func(t *testing.T) {
		store := NewMemorySessionStore()
		seedSession(t, store, "expired-at", "keep-rt")
		c := newTestClient(t, store, func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/token" {
				return makeResp(503, "application/json", `{"error":"unavailable"}`), nil
			}
			return makeResp(401, "application/json", `{}`), nil
		})
		_, err := c.Login(ctx)
		if !IsHTTPStatus(err, http.StatusServiceUnavailable) {
			t.Fatalf("expected 503 APIError, got %v", err)
		}
		if kept, _ := store.Load("user@mail.com"); kept == nil || kept.RefreshToken != "keep-rt" {
			t.Fatalf("session must be kept on 503, got %+v", kept)
		}
	})

	// E. refresh 遇 400 invalid_grant 清除会话并返回 AuthError
	t.Run("refresh-400-clears-session", func(t *testing.T) {
		store := NewMemorySessionStore()
		seedSession(t, store, "expired-at", "revoked-rt")
		c := newTestClient(t, store, func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/token" {
				return makeResp(400, "application/json", `{"error":"invalid_grant","error_description":"revoked"}`), nil
			}
			return makeResp(401, "application/json", `{}`), nil
		})
		_, err := c.Login(ctx)
		var authErr *AuthError
		if !errors.As(err, &authErr) {
			t.Fatalf("expected AuthError, got %v", err)
		}
		if left, _ := store.Load("user@mail.com"); left != nil {
			t.Fatalf("expected revoked session deleted")
		}
	})
}

func TestExchangeAuthCode(t *testing.T) {
	store := NewMemorySessionStore()
	c := newTestClient(t, store, func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != OAuthBaseURL+"/token" {
			t.Fatalf("unexpected url: %s", r.URL.String())
		}
		if r.Header.Get("Authorization") != AndroidOAuthBasicAuth {
			t.Fatalf("unexpected auth header: %s", r.Header.Get("Authorization"))
		}
		form, _ := url.ParseQuery(string(readReqBody(t, r)))
		if form.Get("grant_type") != "authorization_code" ||
			form.Get("code") != "code123" ||
			form.Get("code_verifier") != "ver456" ||
			form.Get("client_id") != AndroidClientID ||
			form.Get("redirect_uri") != AndroidRedirectURI {
			t.Fatalf("unexpected form: %+v", form)
		}
		return makeResp(200, "application/json", `{"access_token":"at","refresh_token":"rt","expires_in":3600}`), nil
	})

	sess, err := c.ExchangeAuthCode(context.Background(), "code123", "ver456")
	if err != nil || sess.AccessToken != "at" || sess.RefreshToken != "rt" || sess.ExpiresAt == 0 {
		t.Fatalf("ExchangeAuthCode: %+v %v", sess, err)
	}
}

func TestConcurrent401RefreshAndPostBodyRetry(t *testing.T) {
	ctx := context.Background()
	store := NewMemorySessionStore()
	seedSession(t, store, "stale-at", "valid-rt")

	var tokenCalls atomic.Int32
	var retriedBodies sync.Map

	c := newTestClient(t, store, func(r *http.Request) (*http.Response, error) {
		if r.URL.String() == OAuthBaseURL+"/token" {
			tokenCalls.Add(1)
			form, _ := url.ParseQuery(string(readReqBody(t, r)))
			if form.Get("grant_type") != "refresh_token" || form.Get("refresh_token") != "valid-rt" {
				t.Errorf("bad refresh form: %+v", form)
			}
			// 人为拉长刷新耗时以放大并发竞争，验证锁与防抖
			time.Sleep(25 * time.Millisecond)
			return makeResp(200, "application/json", `{"access_token":"fresh-at","expires_in":3600}`), nil
		}

		body := string(readReqBody(t, r))
		if r.Header.Get("Authorization") != "Bearer fresh-at" {
			return makeResp(401, "application/json", `{"error":"expired"}`), nil
		}
		if strings.HasSuffix(r.URL.Path, "/MailBatchUpdate") {
			var parsed map[string]any
			if err := json.Unmarshal([]byte(body), &parsed); err != nil {
				t.Errorf("retry body corrupted: %q (%v)", body, err)
			}
			uris, _ := parsed["mailURIs"].([]any)
			if len(uris) != 1 {
				t.Errorf("expected mailURIs in retried POST body, got %s", body)
			}
			id, _ := NormalizeMailID(uris[0].(string))
			retriedBodies.Store(id, body)
			return makeResp(200, "application/json", `{"`+id+`":{"status":204,"detail":"SUCCESS"}}`), nil
		}
		return makeResp(200, "application/json", `{"folders":[]}`), nil
	})
	c.setSession(&TokenSession{AccessToken: "stale-at", RefreshToken: "valid-rt", AccountEmail: "user@mail.com", CreatedAt: 1})

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := "msg-" + string(rune('a'+idx))
			res, err := c.MarkRead(ctx, id)
			if err != nil {
				errs <- err
				return
			}
			if err := AssertBatchSuccess(res, id); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent MarkRead failed: %v", err)
	}

	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 token refresh across %d concurrent 401s, got %d", workers, got)
	}
	saved, _ := store.Load("user@mail.com")
	if saved == nil || saved.AccessToken != "fresh-at" || saved.RefreshToken != "valid-rt" {
		t.Fatalf("expected updated access token with retained refresh token, got %+v", saved)
	}
}

// --- endpoints ---

func TestAllEndpointsHeadersAndPayloads(t *testing.T) {
	ctx := context.Background()
	store := NewMemorySessionStore()
	seedSession(t, store, "at", "rt")

	var mu sync.Mutex
	var recorded []struct {
		method string
		url    string
		header http.Header
		body   string
	}

	c := newTestClient(t, store, func(r *http.Request) (*http.Response, error) {
		body := string(readReqBody(t, r))
		mu.Lock()
		recorded = append(recorded, struct {
			method string
			url    string
			header http.Header
			body   string
		}{r.Method, r.URL.String(), r.Header.Clone(), body})
		mu.Unlock()

		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/folders"):
			return makeResp(200, "application/json", `{"folders":[{"folderIdentifier":"INBOX","attribute":{"folderType":"INBOX"},"folders":[{"folderIdentifier":"SUB","attribute":{"folderName":"Sub"}}]}]}`), nil
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/Folder"):
			return makeResp(201, "application/json", `{"folderIdentifier":"ARCH","attribute":{"folderName":"Archive","folderType":"USER_DEFINED"}}`), nil
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/Folder/INBOX/Mail"):
			return makeResp(200, "application/json", `{"mail":[{"mailURI":"../../Mail/m1","attribute":{"internalDate":"1700000000123","read":false},"mailHeader":{"from":"a@b.com","subject":"Hi"},"attachments":{"attachment":[{"attachmentURI":"../../Mail/m1/Attachment/att1","filename":"x.txt","estimatedSize":"42"}]}}],"totalCount":1}`), nil
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/Mail/m1/Body"):
			return makeResp(200, "text/html", `<p>Hello</p>`), nil
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/Mail/m1/Attachment/att1"):
			resp := makeResp(200, "text/plain", "file-bytes")
			resp.Header.Set("Content-Disposition", `attachment; filename="../../secret.txt"`)
			return resp, nil
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/Mailsubmission"):
			return makeResp(200, MIMEEventStream, "id: 1\nevent: success\ndata: ../uas/Mailsubmission/-1/%3Cok%40mail.com%3E\n\n"), nil
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/MailBatchUpdate"):
			return makeResp(200, "application/json", `{"m1":{"status":204,"detail":"SUCCESS"}}`), nil
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/MailBatchDelete"):
			return makeResp(204, "", ""), nil
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
			return nil, nil
		}
	})
	c.setSession(&TokenSession{AccessToken: "at", RefreshToken: "rt", AccountEmail: "user@mail.com", CreatedAt: 1})

	// 1. ListFolders + FlattenFolders
	folders, err := c.ListFolders(ctx)
	if err != nil || len(FlattenFolders(folders)) != 2 {
		t.Fatalf("ListFolders/Flatten: %+v %v", folders, err)
	}

	// 2. CreateFolder
	created, err := c.CreateFolder(ctx, "Archive", "")
	if err != nil || created.FolderIdentifier != "ARCH" {
		t.Fatalf("CreateFolder: %+v %v", created, err)
	}

	// 3. ListByFolder + FlexInt64 + ID fallback from mailURI
	tagsAll := true
	msgs, err := c.ListByFolder(ctx, "/Folder/INBOX", ListMailOptions{Amount: 50, TagsShowAll: &tagsAll})
	if err != nil || len(msgs.Mail) != 1 || msgs.Mail[0].ID() != "m1" || msgs.Mail[0].TimestampMs() != 1700000000123 {
		t.Fatalf("ListByFolder: %+v %v", msgs, err)
	}
	if msgs.Mail[0].Attachments.Attachment[0].ByteSize() != 42 {
		t.Fatalf("expected attachment ByteSize 42")
	}

	// 4. GetBody（不得触发 markRead）
	beforeBody := len(recorded)
	html, err := c.GetBody(ctx, "m1")
	if err != nil || html != "<p>Hello</p>" || len(recorded) != beforeBody+1 {
		t.Fatalf("GetBody: %q len=%d err=%v", html, len(recorded)-beforeBody, err)
	}

	// 5. DownloadAttachment（防路径穿越）
	att, err := c.DownloadAttachment(ctx, "m1", "../../Mail/m1/Attachment/att1")
	if err != nil || string(att.Data) != "file-bytes" || att.Filename != "secret.txt" || att.ContentType != "text/plain" {
		t.Fatalf("DownloadAttachment: %+v %v", att, err)
	}

	// 6. Send（空切片必须序列化为 []，空附件保留 base64data:""）
	sub, err := c.Send(ctx, SendMailInput{
		To:       []string{"dest@example.com"},
		Subject:  "Subj",
		HTMLBody: "<p>Hi</p>",
		Attachments: []AttachmentInput{
			{ContentType: "text/plain", Filename: "empty.txt", Data: []byte{}},
			{ContentType: "text/plain", Filename: "a.txt", Data: []byte("abc")},
		},
	})
	if err != nil || sub.MessageID != "<ok@mail.com>" {
		t.Fatalf("Send: %+v %v", sub, err)
	}

	// 7. Actions
	for name, fn := range map[string]func() (BatchUpdateResult, error){
		"MarkRead":     func() (BatchUpdateResult, error) { return c.MarkRead(ctx, "m1") },
		"MarkUnread":   func() (BatchUpdateResult, error) { return c.MarkUnread(ctx, "m1") },
		"MarkSpam":     func() (BatchUpdateResult, error) { return c.MarkSpam(ctx, "m1") },
		"MarkNotSpam":  func() (BatchUpdateResult, error) { return c.MarkNotSpam(ctx, "m1") },
		"MoveToTrash":  func() (BatchUpdateResult, error) { return c.MoveToTrash(ctx, "m1") },
		"MoveToFolder": func() (BatchUpdateResult, error) { return c.MoveToFolder(ctx, "m1", "/Folder/ARCH") },
	} {
		res, err := fn()
		if err != nil || AssertBatchSuccess(res, "m1") != nil {
			t.Fatalf("%s failed: %+v %v", name, res, err)
		}
	}

	// 8. DeletePermanent
	if err := c.DeletePermanent(ctx, "m1"); err != nil {
		t.Fatalf("DeletePermanent: %v", err)
	}

	// 关键请求断言
	sendRec := recorded[5]
	if !strings.Contains(sendRec.url, "%40SUBMISSION-TRANSIENT-UUID=") ||
		!strings.Contains(sendRec.url, "MailSizeLimitExceededExceptionMapper.explicitCode=true") ||
		sendRec.header.Get("Accept") != MIMEEventStream ||
		sendRec.header.Get("Content-Type") != MIMEMinimalMailMessage {
		t.Fatalf("unexpected send request: %s %+v", sendRec.url, sendRec.header)
	}
	var sentJSON map[string]any
	if err := json.Unmarshal([]byte(sendRec.body), &sentJSON); err != nil {
		t.Fatal(err)
	}
	hdr := sentJSON["mailHeader"].(map[string]any)
	if hdr["from"] != "user@mail.com" {
		t.Fatalf("expected default from=user@mail.com, got %v", hdr["from"])
	}
	if _, ok := hdr["cc"].([]any); !ok {
		t.Fatalf("cc must be JSON array, got %T", hdr["cc"])
	}
	atts := sentJSON["attachments"].([]any)
	firstAtt := atts[0].(map[string]any)
	if val, exists := firstAtt["base64data"]; !exists || val != "" {
		t.Fatalf("empty attachment must encode base64data as empty string, got %+v", firstAtt)
	}
	secondAtt := atts[1].(map[string]any)
	if secondAtt["base64data"] != base64.StdEncoding.EncodeToString([]byte("abc")) {
		t.Fatalf("unexpected second attachment base64data: %+v", secondAtt)
	}

	delRec := recorded[len(recorded)-1]
	form, _ := url.ParseQuery(delRec.body)
	if delRec.header.Get("Content-Type") != MIMEFormURLEncoded ||
		delRec.header.Get("Accept") != "*/*" ||
		form.Get("mailURI") != "../../Mail/m1" ||
		form.Get("moveToTrash") != "false" {
		t.Fatalf("unexpected DeletePermanent request: header=%+v body=%s", delRec.header, delRec.body)
	}

	// 附件 Download 不应带自定义 Accept
	if recorded[4].header.Get("Accept") != "" {
		t.Fatalf("DownloadAttachment should not set Accept, got %s", recorded[4].header.Get("Accept"))
	}
}

func TestValidationBatchErrorsAndRedaction(t *testing.T) {
	ctx := context.Background()
	store := NewMemorySessionStore()
	c := newTestClient(t, store, func(r *http.Request) (*http.Response, error) {
		return makeResp(500, "text/plain", strings.Repeat("x", 400)), nil
	})
	c.setSession(&TokenSession{AccessToken: "at", RefreshToken: "rt", AccountEmail: "user@mail.com"})

	// 附件校验在发请求前拦截
	if _, err := c.Send(ctx, SendMailInput{
		To:          []string{"a@b.com"},
		HTMLBody:    "<p>x</p>",
		Attachments: []AttachmentInput{{Filename: "nil.bin", ContentType: "application/octet-stream"}},
	}); err == nil {
		t.Fatal("expected ValidationError for nil attachment data")
	}
	if _, err := c.Send(ctx, SendMailInput{
		To:          []string{"a@b.com"},
		HTMLBody:    "<p>x</p>",
		Attachments: []AttachmentInput{{Filename: "big.bin", ContentType: "application/octet-stream", Data: bytes.Repeat([]byte{1}, MaxTotalAttachmentBytes+1)}},
	}); err == nil {
		t.Fatal("expected ValidationError for >25MB attachment")
	}

	// APIError 截断与 Query 脱敏
	_, err := c.GetBody(ctx, "m1")
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *APIError, got %v", err)
	}
	if !strings.Contains(apiErr.Error(), "?[redacted]") || !strings.HasSuffix(apiErr.Error(), "...") {
		t.Fatalf("expected redacted query and truncated body, got %q", apiErr.Error())
	}

	// BatchUpdate 404 / 键不匹配校验
	if !BatchItemNotFound(BatchUpdateResult{"m1": {Status: 404}}, "m1") {
		t.Fatal("expected BatchItemNotFound true")
	}
	if err := AssertBatchSuccess(BatchUpdateResult{"other": {Status: 200}}, "m1"); err == nil {
		t.Fatal("expected mismatch error")
	}
	if err := AssertBatchSuccess(BatchUpdateResult{"m1": {Status: 500}}, "m1"); err == nil {
		t.Fatal("expected status error")
	}

	// UTF-8 filename* 优先级与路径穿越
	if got := filenameFromContentDisposition(`attachment; filename="fallback.txt"; filename*=UTF-8''hello%20world.txt`); got != "hello world.txt" {
		t.Fatalf("filename*=UTF-8 failed: %q", got)
	}
	if got := filenameFromContentDisposition(`attachment; filename=".."`); got != "" {
		t.Fatalf("expected empty for dot-dot filename, got %q", got)
	}
}
