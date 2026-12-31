package graph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mailcom-outlook-sync/internal/config"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func makeResp(status int, body string) *http.Response {
	h := make(http.Header)
	if body != "" {
		h.Set("Content-Type", "application/json")
	}
	return &http.Response{
		StatusCode: status,
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func readBody(t *testing.T, r *http.Request) string {
	t.Helper()
	if r.Body == nil {
		return ""
	}
	b, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(b)
}

func seedSessionFile(t *testing.T, sess Session) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "outlook-session.json")
	if err := config.WriteJSONAtomic(path, sess); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	return path
}

func newTestClient(t *testing.T, sessionPath string, now time.Time, fn roundTripFunc) *Client {
	t.Helper()
	c, err := NewClient(ClientOptions{
		ClientID:    "11111111-2222-3333-4444-555555555555",
		SessionPath: sessionPath,
		HTTPClient:  &http.Client{Transport: fn},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	c.now = func() time.Time { return now }
	return c
}

// --- address.go ---

func TestParseAddressList(t *testing.T) {
	got := ParseAddressList([]string{
		`Alice <alice@example.com>`,
		`"Doe, John" <john@example.com>`,
		`  <only@example.com> `,
		`bob@mail.com`,
		`Sender: carol@example.com`,
		``,
		`not-an-address`,
	})
	want := []Recipient{
		{EmailAddress: EmailAddress{Name: "Alice", Address: "alice@example.com"}},
		{EmailAddress: EmailAddress{Name: "Doe, John", Address: "john@example.com"}},
		{EmailAddress: EmailAddress{Address: "only@example.com"}},
		{EmailAddress: EmailAddress{Address: "bob@mail.com"}},
		{EmailAddress: EmailAddress{Address: "carol@example.com"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseAddressList:\ngot:  %+v\nwant: %+v", got, want)
	}

	empty := ParseAddressList(nil)
	raw, _ := json.Marshal(empty)
	if string(raw) != "[]" {
		t.Fatalf("empty address list must marshal as [], got %s", string(raw))
	}
}

// --- oauth.go ---

func TestRequestDeviceCodeAndPollFlow(t *testing.T) {
	ctx := context.Background()
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != OAuthBase+"/devicecode" {
			t.Fatalf("unexpected url: %s", r.URL.String())
		}
		form, _ := url.ParseQuery(readBody(t, r))
		if form.Get("client_id") != "cid-1" || form.Get("scope") != GraphScopes {
			t.Fatalf("unexpected form: %+v", form)
		}
		return makeResp(200, `{"device_code":"dc-1","user_code":"ABCD","message":"Go login","interval":1,"expires_in":600}`), nil
	})}
	dc, err := RequestDeviceCode(ctx, "cid-1", hc)
	if err != nil || dc.DeviceCode != "dc-1" {
		t.Fatalf("RequestDeviceCode: %+v %v", dc, err)
	}

	// 验证 authorization_pending -> slow_down (+5s) -> 成功
	var step int
	var waits []time.Duration
	now := time.UnixMilli(1_700_000_000_000)
	pollClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != OAuthBase+"/token" {
			t.Fatalf("unexpected poll url: %s", r.URL.String())
		}
		form, _ := url.ParseQuery(readBody(t, r))
		if form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" || form.Get("device_code") != "dc-1" {
			t.Fatalf("unexpected poll form: %+v", form)
		}
		step++
		switch step {
		case 1:
			return makeResp(400, `{"error":"authorization_pending"}`), nil
		case 2:
			return makeResp(400, `{"error":"slow_down"}`), nil
		default:
			return makeResp(200, `{"access_token":"at-new","refresh_token":"rt-new"}`), nil
		}
	})}
	sess, err := pollDeviceToken(
		ctx,
		PollDeviceTokenOptions{ClientID: "cid-1", DeviceCode: "dc-1", IntervalSec: 1, ExpiresIn: 600, HTTPClient: pollClient},
		func(_ context.Context, d time.Duration) error {
			waits = append(waits, d)
			return nil
		},
		func() time.Time { return now },
	)
	if err != nil {
		t.Fatalf("pollDeviceToken: %v", err)
	}
	wantWaits := []time.Duration{2 * time.Second, 2 * time.Second, 7 * time.Second}
	if !reflect.DeepEqual(waits, wantWaits) {
		t.Fatalf("waits got %v, want %v", waits, wantWaits)
	}
	if sess.AccessToken != "at-new" || sess.RefreshToken != "rt-new" || sess.Scope != GraphScopes || sess.ExpiresAt != now.UnixMilli()+3600_000 {
		t.Fatalf("unexpected polled session: %+v", sess)
	}

	// 超时验证
	tick := now
	_, err = pollDeviceToken(
		ctx,
		PollDeviceTokenOptions{ClientID: "cid-1", DeviceCode: "dc-1", IntervalSec: 2, ExpiresIn: 3, HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return makeResp(400, `{"error":"authorization_pending"}`), nil
		})}},
		func(_ context.Context, _ time.Duration) error {
			tick = tick.Add(2 * time.Second)
			return nil
		},
		func() time.Time { return tick },
	)
	var oauthErr *OAuthError
	if !errors.As(err, &oauthErr) || !strings.Contains(oauthErr.Error(), "timed out") {
		t.Fatalf("expected timeout OAuthError, got %v", err)
	}
}

// --- MAPI extended properties ---

func TestCreateReceivedMessageMAPIProperties(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_000)
	sessionPath := seedSessionFile(t, Session{AccessToken: "at", RefreshToken: "rt", ExpiresAt: now.UnixMilli() + 3600_000})

	var captured []map[string]any
	c := newTestClient(t, sessionPath, now, func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.EscapedPath(), "/me/mailFolders/f%2Binbox%3D/messages") {
			t.Fatalf("unexpected escaped folder path: %s", r.URL.EscapedPath())
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(readBody(t, r)), &doc); err != nil {
			t.Fatal(err)
		}
		captured = append(captured, doc)
		return makeResp(201, `{"id":"out-1"}`), nil
	})

	// 1. 未读 + 带 From/Alias To
	ref, err := c.CreateReceivedMessage(context.Background(), CreateReceivedMessageInput{
		FolderID:     "f+inbox=",
		MailcomID:    "mc-123",
		From:         []string{`Sender <s@example.com>`},
		To:           []string{"alias@email.com"},
		Subject:      "Hello",
		HTMLBody:     "<p>Hi</p>",
		ReceivedAtMs: 1_700_000_000_123,
		IsRead:       false,
	})
	if err != nil || ref.ID != "out-1" {
		t.Fatalf("CreateReceivedMessage unread: %+v %v", ref, err)
	}
	doc1 := captured[0]
	if doc1["isRead"] != false || doc1["from"] == nil || doc1["sender"] == nil {
		t.Fatalf("unexpected unread payload: %+v", doc1)
	}
	if _, ok := doc1["ccRecipients"].([]any); !ok {
		t.Fatalf("ccRecipients must be [], got %T", doc1["ccRecipients"])
	}
	props1 := doc1["singleValueExtendedProperties"].([]any)
	wantProps1 := []map[string]any{
		{"id": PropMessageFlags, "value": "0"},
		{"id": PropDeliveryTime, "value": "2023-11-14T22:13:20.123Z"},
		{"id": PropMailcomID, "value": "mc-123"},
	}
	if !reflect.DeepEqual(props1, []any{wantProps1[0], wantProps1[1], wantProps1[2]}) {
		t.Fatalf("MAPI props mismatch:\ngot:  %+v\nwant: %+v", props1, wantProps1)
	}

	// 2. 已读 + 空 From（应省略 from/sender）+ 缺失 ReceivedAtMs（回退 now）
	if _, err := c.CreateReceivedMessage(context.Background(), CreateReceivedMessageInput{
		FolderID:  "f+inbox=",
		MailcomID: "mc-456",
		IsRead:    true,
	}); err != nil {
		t.Fatal(err)
	}
	doc2 := captured[1]
	if _, hasFrom := doc2["from"]; hasFrom {
		t.Fatalf("from must be omitted when empty: %+v", doc2)
	}
	if _, hasSender := doc2["sender"]; hasSender {
		t.Fatalf("sender must be omitted when empty: %+v", doc2)
	}
	if _, hasSubject := doc2["subject"]; !hasSubject {
		t.Fatalf("empty subject must still be serialized")
	}
	props2 := doc2["singleValueExtendedProperties"].([]any)
	if props2[0].(map[string]any)["value"] != "1" {
		t.Fatalf("expected 0x0E07='1' for read message, got %+v", props2[0])
	}
}

// --- $batch chunking (20 limit) & ScanTaggedMessagesByFolders ---

func TestBatchGetMessageStatesChunkingAndOutOfOrderResponses(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_000)
	sessionPath := seedSessionFile(t, Session{AccessToken: "at", RefreshToken: "rt", ExpiresAt: now.UnixMilli() + 3600_000})

	var batchSizes []int
	c := newTestClient(t, sessionPath, now, func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != GraphBase+"/$batch" {
			t.Fatalf("unexpected url: %s", r.URL.String())
		}
		var req struct {
			Requests []batchRequestItem `json:"requests"`
		}
		if err := json.Unmarshal([]byte(readBody(t, r)), &req); err != nil {
			t.Fatal(err)
		}
		batchSizes = append(batchSizes, len(req.Requests))

		// 故意逆序返回并混入 404 错误体
		responses := make([]map[string]any, 0, len(req.Requests))
		for i := len(req.Requests) - 1; i >= 0; i-- {
			item := req.Requests[i]
			if i == 0 && len(batchSizes) == 1 {
				responses = append(responses, map[string]any{
					"id":     item.ID,
					"status": 404,
					"body":   map[string]any{"error": map[string]string{"code": "ErrorItemNotFound"}},
				})
				continue
			}
			idNum := (len(batchSizes)-1)*20 + i
			responses = append(responses, map[string]any{
				"id":     item.ID,
				"status": 200,
				"body": map[string]any{
					"id":             fmt.Sprintf("msg-%d", idNum),
					"parentFolderId": fmt.Sprintf("pf-%d", idNum),
					"isRead":         idNum%2 == 0,
				},
			})
		}
		out, _ := json.Marshal(map[string]any{"responses": responses})
		return makeResp(200, string(out)), nil
	})

	ids := make([]string, 25)
	for i := range ids {
		ids[i] = fmt.Sprintf("msg-%d", i)
	}
	states, err := c.BatchGetMessageStates(context.Background(), ids)
	if err != nil {
		t.Fatalf("BatchGetMessageStates: %v", err)
	}
	if !reflect.DeepEqual(batchSizes, []int{20, 5}) {
		t.Fatalf("expected chunk sizes [20 5], got %v", batchSizes)
	}
	if len(states) != 25 || states["msg-0"].Status != 404 {
		t.Fatalf("expected 25 states with msg-0=404, got len=%d msg-0=%+v", len(states), states["msg-0"])
	}
	if s := states["msg-24"]; s.Status != 200 || s.ParentFolderID != "pf-24" || !s.IsRead {
		t.Fatalf("unexpected msg-24 state: %+v", s)
	}
}

func TestScanTaggedMessagesByFolders(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_000)
	sessionPath := seedSessionFile(t, Session{AccessToken: "at", RefreshToken: "rt", ExpiresAt: now.UnixMilli() + 3600_000})

	var batchSizes []int
	var firstReqURL string
	c := newTestClient(t, sessionPath, now, func(r *http.Request) (*http.Response, error) {
		var req struct {
			Requests []batchRequestItem `json:"requests"`
		}
		if err := json.Unmarshal([]byte(readBody(t, r)), &req); err != nil {
			t.Fatal(err)
		}
		batchSizes = append(batchSizes, len(req.Requests))
		if firstReqURL == "" && len(req.Requests) > 0 {
			firstReqURL = req.Requests[0].URL
		}

		resps := make([]map[string]any, 0, len(req.Requests))
		for i, item := range req.Requests {
			if len(batchSizes) == 1 && i == 0 {
				resps = append(resps, map[string]any{
					"id":     item.ID,
					"status": 200,
					"body": map[string]any{
						"value": []map[string]any{
							{
								"id":             "rotated-id-1",
								"parentFolderId": "f-archive",
								"isRead":         true,
								"singleValueExtendedProperties": []map[string]string{
									{"id": PropMailcomID, "value": "mc-1"},
								},
							},
							{
								"id":             "untagged-msg",
								"parentFolderId": "f-archive",
								"isRead":         false,
							},
						},
					},
				})
			} else if len(batchSizes) == 2 && i == 1 {
				resps = append(resps, map[string]any{
					"id":     item.ID,
					"status": 200,
					"body": map[string]any{
						"value": []map[string]any{
							{
								"id":             "rotated-id-2",
								"parentFolderId": "f-deleted",
								"isRead":         false,
								"singleValueExtendedProperties": []map[string]string{
									{"id": PropMailcomID, "value": "mc-2"},
								},
							},
						},
					},
				})
			} else {
				resps = append(resps, map[string]any{"id": item.ID, "status": 404, "body": map[string]any{}})
			}
		}
		out, _ := json.Marshal(map[string]any{"responses": resps})
		return makeResp(200, string(out)), nil
	})

	folderIDs := []string{"", "f-0"} // 混入空串与重复项
	for i := 0; i < 22; i++ {
		folderIDs = append(folderIDs, fmt.Sprintf("f-%d", i))
	}
	found, err := c.ScanTaggedMessagesByFolders(context.Background(), folderIDs, 0)
	if err != nil {
		t.Fatalf("ScanTaggedMessagesByFolders: %v", err)
	}
	if !reflect.DeepEqual(batchSizes, []int{20, 2}) {
		t.Fatalf("expected deduplicated chunks [20 2], got %v", batchSizes)
	}
	wantFilter := encodeURIComponent(fmt.Sprintf("id eq '%s'", PropMailcomID))
	if !strings.Contains(firstReqURL, "$top=100") ||
		!strings.Contains(firstReqURL, "$select=id,parentFolderId,isRead") ||
		!strings.Contains(firstReqURL, "$expand=singleValueExtendedProperties($filter="+wantFilter+")") {
		t.Fatalf("unexpected scan URL: %s", firstReqURL)
	}
	if len(found) != 2 || found["mc-1"].OutlookID != "rotated-id-1" || !found["mc-1"].IsRead || found["mc-2"].ParentFolderID != "f-deleted" {
		t.Fatalf("unexpected scan results: %+v", found)
	}
}

// --- 并发 refresh_token 防抖 ---

func TestConcurrentRefreshDebounce(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_000)

	// 1. 8 个并发请求同时触发 HTTP 401 -> 仅刷新 1 次且 POST body 完整重放
	t.Run("401-storm-and-post-retry", func(t *testing.T) {
		sessionPath := seedSessionFile(t, Session{
			AccessToken:  "stale-at",
			RefreshToken: "rt-1",
			ExpiresAt:    now.UnixMilli() + 3600_000,
		})
		var tokenCalls atomic.Int32
		c := newTestClient(t, sessionPath, now, func(r *http.Request) (*http.Response, error) {
			if r.URL.String() == OAuthBase+"/token" {
				tokenCalls.Add(1)
				time.Sleep(25 * time.Millisecond)
				// 不返回新 refresh_token，验证保留原 rt-1
				return makeResp(200, `{"access_token":"fresh-at","expires_in":3600}`), nil
			}
			body := readBody(t, r)
			if r.Header.Get("Authorization") != "Bearer fresh-at" {
				return makeResp(401, `{"error":{"code":"InvalidAuthenticationToken"}}`), nil
			}
			if !strings.Contains(body, `"destinationId":"dest-folder"`) {
				t.Errorf("retried POST body corrupted: %q", body)
			}
			return makeResp(200, `{"id":"moved-id"}`), nil
		})

		const workers = 8
		var wg sync.WaitGroup
		errs := make(chan error, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				ref, err := c.MoveMessage(context.Background(), fmt.Sprintf("m-%d", idx), "dest-folder")
				if err != nil {
					errs <- err
					return
				}
				if ref == nil || ref.ID != "moved-id" {
					errs <- fmt.Errorf("unexpected ref: %+v", ref)
				}
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("concurrent MoveMessage failed: %v", err)
		}
		if got := tokenCalls.Load(); got != 1 {
			t.Fatalf("expected exactly 1 refresh call, got %d", got)
		}
		var saved Session
		if _, err := config.ReadJSONFile(sessionPath, &saved); err != nil {
			t.Fatal(err)
		}
		if saved.AccessToken != "fresh-at" || saved.RefreshToken != "rt-1" {
			t.Fatalf("unexpected persisted session: %+v", saved)
		}
		info, _ := os.Stat(sessionPath)
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("expected 0600 session file, got %o", info.Mode().Perm())
		}
	})

	// 2. 冷启动并发 EnsureAccessToken（过期会话 -> 仅刷新 1 次）
	t.Run("cold-start-expired", func(t *testing.T) {
		sessionPath := seedSessionFile(t, Session{
			AccessToken:  "old-at",
			RefreshToken: "rt-old",
			ExpiresAt:    now.UnixMilli() + 60_000, // 距过期不足 120s
		})
		var tokenCalls atomic.Int32
		c := newTestClient(t, sessionPath, now, func(r *http.Request) (*http.Response, error) {
			tokenCalls.Add(1)
			time.Sleep(20 * time.Millisecond)
			return makeResp(200, `{"access_token":"rotated-at","refresh_token":"rt-new","expires_in":3600}`), nil
		})

		const workers = 8
		var wg sync.WaitGroup
		tokens := make(chan string, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				tok, err := c.EnsureAccessToken(context.Background())
				if err != nil {
					t.Errorf("EnsureAccessToken: %v", err)
					return
				}
				tokens <- tok
			}()
		}
		wg.Wait()
		close(tokens)
		if tokenCalls.Load() != 1 {
			t.Fatalf("expected 1 refresh on cold start, got %d", tokenCalls.Load())
		}
		for tok := range tokens {
			if tok != "rotated-at" {
				t.Fatalf("unexpected token: %s", tok)
			}
		}
	})

	// 3. 冷启动并发 EnsureAccessToken（有效会话 -> 0 次刷新）
	t.Run("cold-start-valid-no-refresh", func(t *testing.T) {
		sessionPath := seedSessionFile(t, Session{
			AccessToken:  "still-good",
			RefreshToken: "rt-1",
			ExpiresAt:    now.UnixMilli() + 600_000,
		})
		var tokenCalls atomic.Int32
		c := newTestClient(t, sessionPath, now, func(r *http.Request) (*http.Response, error) {
			tokenCalls.Add(1)
			return nil, errors.New("should not refresh")
		})
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				tok, err := c.EnsureAccessToken(context.Background())
				if err != nil || tok != "still-good" {
					t.Errorf("expected still-good, got %q (%v)", tok, err)
				}
			}()
		}
		wg.Wait()
		if tokenCalls.Load() != 0 {
			t.Fatalf("expected 0 refreshes, got %d", tokenCalls.Load())
		}
	})

	// 4. 并发直接调用 RefreshToken -> 仅刷新 1 次
	t.Run("concurrent-direct-refresh", func(t *testing.T) {
		sessionPath := seedSessionFile(t, Session{
			AccessToken:  "at",
			RefreshToken: "rt-1",
			ExpiresAt:    now.UnixMilli() + 600_000,
		})
		var tokenCalls atomic.Int32
		c := newTestClient(t, sessionPath, now, func(r *http.Request) (*http.Response, error) {
			tokenCalls.Add(1)
			time.Sleep(20 * time.Millisecond)
			return makeResp(200, `{"access_token":"forced-at","expires_in":3600}`), nil
		})
		var wg sync.WaitGroup
		for i := 0; i < 6; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s, err := c.RefreshToken(context.Background())
				if err != nil || s.AccessToken != "forced-at" {
					t.Errorf("RefreshToken: %+v %v", s, err)
				}
			}()
		}
		wg.Wait()
		if tokenCalls.Load() != 1 {
			t.Fatalf("expected 1 direct refresh, got %d", tokenCalls.Load())
		}
	})
}

// --- 其余端点与异常 ---

func TestStandardFoldersOutboxAttachmentsAnd404(t *testing.T) {
	ctx := context.Background()
	now := time.UnixMilli(1_700_000_000_000)
	sessionPath := seedSessionFile(t, Session{AccessToken: "at", RefreshToken: "rt", ExpiresAt: now.UnixMilli() + 3600_000})

	c := newTestClient(t, sessionPath, now, func(r *http.Request) (*http.Response, error) {
		p := r.URL.Path
		switch {
		case r.Method == http.MethodGet && p == "/v1.0/me/mailFolders/deleteditems":
			return makeResp(200, `{"id":"f-del","displayName":"Deleted Items"}`), nil
		case r.Method == http.MethodGet && p == "/v1.0/me/mailFolders/archive":
			return makeResp(200, `{"id":"f-arch","displayName":"Archive"}`), nil
		case r.Method == http.MethodGet && p == "/v1.0/me/mailFolders":
			if strings.Contains(r.URL.RawQuery, " ") {
				t.Fatalf("RawQuery must not contain raw spaces, got: %s", r.URL.RawQuery)
			}
			if !strings.Contains(r.URL.RawQuery, "displayName%20eq%20'O''Brien%20%26%20Co'") {
				t.Fatalf("expected encoded OData filter and quote escaping, got query: %s", r.URL.RawQuery)
			}
			return makeResp(200, `{"value":[]}`), nil
		case r.Method == http.MethodPost && p == "/v1.0/me/mailFolders":
			return makeResp(201, `{"id":"f-root","displayName":"O'Brien & Co"}`), nil
		case r.Method == http.MethodGet && p == "/v1.0/me/mailFolders/f-root/childFolders":
			if strings.Contains(r.URL.RawQuery, " ") {
				t.Fatalf("RawQuery must not contain raw spaces, got: %s", r.URL.RawQuery)
			}
			if !strings.Contains(r.URL.RawQuery, "$top=100") && !strings.Contains(r.URL.RawQuery, "displayName%20eq%20'") {
				t.Fatalf("expected single-list $top=100 or encoded OData filter, got query: %s", r.URL.RawQuery)
			}
			return makeResp(200, `{"value":[]}`), nil
		case r.Method == http.MethodPost && p == "/v1.0/me/mailFolders/f-root/childFolders":
			var body map[string]string
			_ = json.Unmarshal([]byte(readBody(t, r)), &body)
			return makeResp(201, fmt.Sprintf(`{"id":"f-%s","displayName":"%s"}`, strings.ToLower(body["displayName"]), body["displayName"])), nil
		case r.Method == http.MethodGet && p == "/v1.0/me/mailFolders/f-outbox/messages":
			return makeResp(200, `{"value":[{"id":"ob-1","subject":"Sub","body":{"contentType":"html","content":"<p>ok</p>"},"toRecipients":[],"ccRecipients":[],"bccRecipients":[],"hasAttachments":true,"isDraft":true}]}`), nil
		case r.Method == http.MethodGet && p == "/v1.0/me/messages/ob-1/attachments":
			return makeResp(200, `{"value":[{"@odata.type":"#microsoft.graph.fileAttachment","name":"a.txt","contentType":"text/plain","contentBytes":"YWJj","size":3}]}`), nil
		case r.Method == http.MethodPost && p == "/v1.0/me/messages/m1/attachments":
			var body map[string]any
			_ = json.Unmarshal([]byte(readBody(t, r)), &body)
			if body["@odata.type"] != "#microsoft.graph.fileAttachment" || body["name"] != "attachment" || body["contentType"] != "application/octet-stream" {
				t.Fatalf("unexpected attachment payload: %+v", body)
			}
			return makeResp(201, `{"id":"att-1"}`), nil
		case r.Method == http.MethodDelete && p == "/v1.0/me/messages/gone":
			return makeResp(404, `{"error":{"code":"ErrorItemNotFound"}}`), nil
		case r.Method == http.MethodPatch && p == "/v1.0/me/messages/gone":
			return makeResp(404, `{"error":{"code":"ErrorItemNotFound"}}`), nil
		case r.Method == http.MethodPost && p == "/v1.0/me/messages/gone/move":
			return makeResp(404, `{"error":{"code":"ErrorItemNotFound"}}`), nil
		case r.Method == http.MethodPatch && p == "/v1.0/me/messages/err500":
			return makeResp(500, `{"error":{"code":"ErrorInternalServerError"}}`), nil
		default:
			t.Fatalf("unexpected request: %s %s?%s", r.Method, p, r.URL.RawQuery)
			return nil, nil
		}
	})

	folders, err := c.EnsureStandardFolders(ctx, "O'Brien & Co")
	if err != nil {
		t.Fatalf("EnsureStandardFolders: %v", err)
	}
	if folders.TargetID != "f-root" || folders.OutboxChildID != "f-outbox" || folders.TrashChildID != "f-trash" || len(folders.ToMap()) != 10 {
		t.Fatalf("unexpected standard folders: %+v", folders)
	}

	if _, err := c.EnsureChildFolder(ctx, "f-root", "Custom Name"); err != nil {
		t.Fatalf("EnsureChildFolder: %v", err)
	}

	outbox, err := c.ListOutboxMessages(ctx, folders.OutboxChildID)
	if err != nil || len(outbox) != 1 || outbox[0].ID != "ob-1" || !outbox[0].HasAttachments {
		t.Fatalf("ListOutboxMessages: %+v %v", outbox, err)
	}

	atts, err := c.ListMessageAttachments(ctx, "ob-1")
	if err != nil || len(atts) != 1 || atts[0].ODataType != "#microsoft.graph.fileAttachment" {
		t.Fatalf("ListMessageAttachments: %+v %v", atts, err)
	}

	if err := c.AddFileAttachment(ctx, "m1", FileAttachmentInput{ContentBytes: ""}); err != nil {
		t.Fatalf("AddFileAttachment: %v", err)
	}

	// allow404 验证
	if moved, err := c.MoveMessage(ctx, "gone", "f-trash"); err != nil || moved != nil {
		t.Fatalf("MoveMessage 404 expected (nil, nil), got (%+v, %v)", moved, err)
	}
	if err := c.DeleteMessage(ctx, "gone"); err != nil {
		t.Fatalf("DeleteMessage 404 expected nil, got %v", err)
	}
	if err := c.SetRead(ctx, "gone", true); err != nil {
		t.Fatalf("SetRead 404 expected nil, got %v", err)
	}

	// 错误码与路径脱敏
	err = c.SetRead(ctx, "err500", true)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || !IsHTTPStatus(err, 500) || apiErr.Code != "ErrorInternalServerError" {
		t.Fatalf("expected 500 APIError with code, got %v", err)
	}
}

func TestEnsureStandardFoldersSingleListAnd429Retry(t *testing.T) {
	ctx := context.Background()
	now := time.UnixMilli(1_700_000_000_000)
	sessionPath := seedSessionFile(t, Session{AccessToken: "at", RefreshToken: "rt", ExpiresAt: now.UnixMilli() + 3600_000})

	var childListCalls, childPostCalls, throttledCalls int
	var recordedSleeps []time.Duration

	c := newTestClient(t, sessionPath, now, func(r *http.Request) (*http.Response, error) {
		p := r.URL.Path
		switch {
		case r.Method == http.MethodGet && p == "/v1.0/me/mailFolders":
			return makeResp(200, `{"value":[{"id":"f-root","displayName":"Mailcom"}]}`), nil
		case r.Method == http.MethodGet && p == "/v1.0/me/mailFolders/deleteditems":
			return makeResp(200, `{"id":"f-del","displayName":"Deleted Items"}`), nil
		case r.Method == http.MethodGet && p == "/v1.0/me/mailFolders/archive":
			return makeResp(200, `{"id":"f-arch","displayName":"Archive"}`), nil
		case r.Method == http.MethodGet && p == "/v1.0/me/mailFolders/f-root/childFolders":
			childListCalls++
			if childListCalls == 1 {
				throttledCalls++
				resp := makeResp(429, `{"error":{"code":"ApplicationThrottled"}}`)
				resp.Header.Set("Retry-After", "3")
				return resp, nil
			}
			return makeResp(200, `{"value":[
				{"id":"f-in","displayName":"inbox"},
				{"id":"f-se","displayName":"Sent"},
				{"id":"f-dr","displayName":"Drafts"},
				{"id":"f-ou","displayName":"Outbox"},
				{"id":"f-sp","displayName":"Spam"},
				{"id":"f-ar","displayName":"Archive"},
				{"id":"f-tr","displayName":"Trash"}
			]}`), nil
		case r.Method == http.MethodPost:
			childPostCalls++
			t.Fatalf("unexpected POST when all 7 child folders exist: %s", p)
			return nil, nil
		default:
			t.Fatalf("unexpected request: %s %s?%s", r.Method, p, r.URL.RawQuery)
			return nil, nil
		}
	})
	c.sleep = func(_ context.Context, d time.Duration) error {
		recordedSleeps = append(recordedSleeps, d)
		return nil
	}

	folders, err := c.EnsureStandardFolders(ctx, "Mailcom")
	if err != nil {
		t.Fatalf("EnsureStandardFolders: %v", err)
	}
	if folders.InboxChildID != "f-in" || folders.TrashChildID != "f-tr" || childPostCalls != 0 {
		t.Fatalf("unexpected result: folders=%+v posts=%d", folders, childPostCalls)
	}
	if throttledCalls != 1 || childListCalls != 2 {
		t.Fatalf("expected 1 retry after 429, got throttled=%d listCalls=%d", throttledCalls, childListCalls)
	}
	if len(recordedSleeps) != 1 || recordedSleeps[0] != 3*time.Second {
		t.Fatalf("expected Retry-After sleep 3s, got %v", recordedSleeps)
	}
}

func TestScanTaggedMessagesByFoldersPaginationAndSubErrors(t *testing.T) {
	ctx := context.Background()
	now := time.UnixMilli(1_700_000_000_000)
	sessionPath := seedSessionFile(t, Session{AccessToken: "at", RefreshToken: "rt", ExpiresAt: now.UnixMilli() + 3600_000})

	// 1. @odata.nextLink pagination across pages
	var nextCalls int
	c := newTestClient(t, sessionPath, now, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/v1.0/$batch" {
			return makeResp(200, `{"responses":[{"id":"0","status":200,"body":{"value":[{"id":"o-1","parentFolderId":"f-del","isRead":false,"singleValueExtendedProperties":[{"id":"`+PropMailcomID+`","value":"mc-1"}]}],"@odata.nextLink":"https://graph.microsoft.com/v1.0/me/mailFolders/f-del/messages?$skiptoken=p2"}}]}`), nil
		}
		if r.URL.Path == "/v1.0/me/mailFolders/f-del/messages" && strings.Contains(r.URL.RawQuery, "$skiptoken=p2") {
			nextCalls++
			return makeResp(200, `{"value":[{"id":"o-2","parentFolderId":"f-del","isRead":true,"singleValueExtendedProperties":[{"id":"`+PropMailcomID+`","value":"mc-2"}]}]}`), nil
		}
		t.Fatalf("unexpected request: %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
		return nil, nil
	})
	found, err := c.ScanTaggedMessagesByFolders(ctx, []string{"f-del"}, 100)
	if err != nil {
		t.Fatalf("ScanTaggedMessagesByFolders pagination: %v", err)
	}
	if nextCalls != 1 || found["mc-1"].OutlookID != "o-1" || found["mc-2"].OutlookID != "o-2" {
		t.Fatalf("expected both pages collected, nextCalls=%d found=%+v", nextCalls, found)
	}

	// 2. $batch sub-response 429 must fail loudly (never silently skip folder)
	c429 := newTestClient(t, sessionPath, now, func(*http.Request) (*http.Response, error) {
		return makeResp(200, `{"responses":[{"id":"0","status":429,"body":{"error":{"code":"ApplicationThrottled"}}}]}`), nil
	})
	if _, err := c429.ScanTaggedMessagesByFolders(ctx, []string{"f-del"}, 100); !IsHTTPStatus(err, 429) {
		t.Fatalf("expected 429 APIError from batch sub-response, got %v", err)
	}

	// 3. Incomplete $batch response must fail loudly
	cShort := newTestClient(t, sessionPath, now, func(*http.Request) (*http.Response, error) {
		return makeResp(200, `{"responses":[{"id":"0","status":200,"body":{"value":[]}}]}`), nil
	})
	if _, err := cShort.ScanTaggedMessagesByFolders(ctx, []string{"f-1", "f-2"}, 100); err == nil {
		t.Fatal("expected error for incomplete batch response")
	}

	// 4. Untrusted @odata.nextLink origin must be rejected
	cEvil := newTestClient(t, sessionPath, now, func(*http.Request) (*http.Response, error) {
		return makeResp(200, `{"responses":[{"id":"0","status":200,"body":{"value":[],"@odata.nextLink":"https://evil.example/steal"}}]}`), nil
	})
	if _, err := cEvil.ScanTaggedMessagesByFolders(ctx, []string{"f-del"}, 100); err == nil {
		t.Fatal("expected error for untrusted nextLink origin")
	}
}
