package mailcom

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMailHTTPSAllowlist(t *testing.T) {
	okURLs := []string{
		"https://mail.com/path",
		"https://oauth2.mail.com/authorize",
		"https://auth.mail.com:443/loginapp/oauth2",
		"https://sub.login.mail.com/check",
	}
	for _, raw := range okURLs {
		if _, err := mailHTTPS(raw); err != nil {
			t.Errorf("expected allowed URL %q, got error: %v", raw, err)
		}
	}

	badURLs := []string{
		"http://oauth2.mail.com/authorize",
		"https://evilmail.com/login",
		"https://mail.com.evil.com/login",
		"https://oauth2.mail.com:8443/token",
		"https://localhost/token",
		"javascript:alert(1)",
	}
	for _, raw := range badURLs {
		if _, err := mailHTTPS(raw); err == nil {
			t.Errorf("expected blocked URL %q", raw)
		}
	}
}

func TestCookieJarDomainPathSecureAndExpiry(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	jar := NewCookieJar()
	jar.now = func() time.Time { return now }

	src, _ := url.Parse("https://auth.mail.com/loginapp/oauth2")
	resp := &http.Response{
		Header: http.Header{
			"Set-Cookie": []string{
				"hostonly=1",
				"shared=abc; Domain=.mail.com; Path=/; Secure",
				"scoped=xyz; Path=/loginapp/sub",
				"evil=no; Domain=evil.com; Path=/",
				"temp=gone; Path=/",
				"temp=; Path=/; Max-Age=0",
				"exp_del=live; Path=/",
				"exp_del=dead; Path=/; Expires=Thu, 01 Jan 1970 00:00:00 GMT",
				"exp_future=ok; Path=/; Expires=Thu, 31-Dec-2026 12:05:00 GMT",
				"maxage_wins=keep; Path=/; Expires=Thu, 01 Jan 1970 00:00:00 GMT; Max-Age=600",
				"maxage_zero_wins=drop; Path=/; Expires=Thu, 31 Dec 2026 13:00:00 GMT; Max-Age=0",
			},
		},
	}
	jar.Absorb(resp, src)

	// 同源 HTTPS：应携带 hostonly、shared、exp_future、maxage_wins，不含 scoped/evil/temp/exp_del/maxage_zero_wins
	h1 := jar.Header(src)
	if h1 != "exp_future=ok; hostonly=1; maxage_wins=keep; shared=abc" {
		t.Fatalf("unexpected header for auth.mail.com: %q", h1)
	}

	// 推进时钟超过 exp_future (5m) 但未超 maxage_wins (10m)
	now = now.Add(6 * time.Minute)
	if hExp := jar.Header(src); hExp != "hostonly=1; maxage_wins=keep; shared=abc" {
		t.Fatalf("expected exp_future expired after 6m, got %q", hExp)
	}

	// 推进时钟超过 maxage_wins (10m)
	now = now.Add(5 * time.Minute)
	if hExp2 := jar.Header(src); hExp2 != "hostonly=1; shared=abc" {
		t.Fatalf("expected maxage_wins expired after 11m, got %q", hExp2)
	}

	// 同父域其他子域：只带 shared，不带 hostonly
	other, _ := url.Parse("https://login.mail.com/login")
	if h2 := jar.Header(other); h2 != "shared=abc" {
		t.Fatalf("unexpected header for login.mail.com: %q", h2)
	}

	// HTTP 非安全请求不得带 Secure cookie
	insecure, _ := url.Parse("http://login.mail.com/login")
	if h3 := jar.Header(insecure); h3 != "" {
		t.Fatalf("Secure cookie leaked over http: %q", h3)
	}

	// RFC 6265 路径边界匹配：匹配精确路径与子路径，不得误匹配 /loginapp/subpage
	subExact, _ := url.Parse("https://auth.mail.com/loginapp/sub")
	if h := jar.Header(subExact); !strings.Contains(h, "scoped=xyz") {
		t.Fatalf("expected scoped cookie on exact sub path, got %q", h)
	}
	sub, _ := url.Parse("https://auth.mail.com/loginapp/sub/page")
	if h4 := jar.Header(sub); !strings.Contains(h4, "scoped=xyz") {
		t.Fatalf("expected scoped cookie on sub path, got %q", h4)
	}
	subPrefixCollision, _ := url.Parse("https://auth.mail.com/loginapp/subpage")
	if h5 := jar.Header(subPrefixCollision); strings.Contains(h5, "scoped=xyz") {
		t.Fatalf("cookie /loginapp/sub must not match /loginapp/subpage, got %q", h5)
	}
}

func TestBuildAuthorizeRequestAndExtractAuthCode(t *testing.T) {
	req, err := BuildAndroidAuthorizeRequest("  User@Mail.com ")
	if err != nil {
		t.Fatalf("BuildAndroidAuthorizeRequest: %v", err)
	}
	u, err := url.Parse(req.AuthorizeURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Scheme != "https" || u.Host != "oauth2.mail.com" || u.Path != "/authorize" ||
		q.Get("client_id") != AndroidClientID ||
		q.Get("redirect_uri") != AndroidRedirectURI ||
		q.Get("code_challenge_method") != "S256" ||
		q.Get("login_hint") != "User@Mail.com" ||
		q.Get("state") != req.State {
		t.Fatalf("unexpected authorize url: %s", req.AuthorizeURL)
	}

	cb := AndroidRedirectURI + "?code=abc123&state=" + url.QueryEscape(req.State)
	code, err := ExtractAuthCode(cb, req.State)
	if err != nil || code != "abc123" {
		t.Fatalf("ExtractAuthCode full uri: %q %v", code, err)
	}
	if code, err := ExtractAuthCode("code=xyz789", req.State); err != nil || code != "xyz789" {
		t.Fatalf("ExtractAuthCode raw code=: %q %v", code, err)
	}
	if _, err := ExtractAuthCode(cb, "wrong-state"); err == nil {
		t.Fatal("expected state mismatch error")
	}
	if _, err := ExtractAuthCode("https://evil.example/?code=abc", ""); err == nil {
		t.Fatal("expected unexpected callback URI error")
	}
	if _, err := ExtractAuthCode("code=", req.State); err == nil {
		t.Fatal("expected error for empty code=")
	}
}

func TestParseTotpForm(t *testing.T) {
	base, _ := url.Parse("https://login.mail.com/challenge")
	page := `
	<html>
	  <form action="/other" method="POST"><input name="x" value="1"></form>
	  <form action="/login/totp" method="POST">
	    <input type="hidden" name="csrf" value="a&amp;b&#39;c" />
	    <input type="checkbox" name="remember" value="1" />
	    <input type="checkbox" name="keep" value="yes" checked />
	    <input type="button" name="ignored_btn" value="no" />
	    <input type="submit" name="first_sub" value="Verify" />
	    <button type="submit" name="second_sub" value="Skip">Skip</button>
	  </form>
	</html>`

	form, err := ParseTotpForm(page, base)
	if err != nil {
		t.Fatalf("ParseTotpForm: %v", err)
	}
	if form.Method != "post" || form.Action != "/login/totp" {
		t.Fatalf("unexpected action/method: %+v", form)
	}
	if form.Fields["csrf"] != "a&b'c" || form.Fields["keep"] != "yes" {
		t.Fatalf("unexpected fields: %+v", form.Fields)
	}
	if _, ok := form.Fields["remember"]; ok {
		t.Fatalf("unchecked checkbox should be skipped: %+v", form.Fields)
	}
	if _, ok := form.Fields["ignored_btn"]; ok {
		t.Fatalf("button input should be skipped: %+v", form.Fields)
	}
	if len(form.Submit) != 1 || form.Submit["first_sub"] != "Verify" {
		t.Fatalf("expected only first submit captured, got %+v", form.Submit)
	}

	// GET 方法或非 /login/totp 应被拒绝
	if _, err := ParseTotpForm(`<form action="/login/totp" method="GET"></form>`, base); err == nil {
		t.Fatal("expected GET totp form rejected")
	}
	if _, err := ParseTotpForm(`<form action="https://evil.com/login/totp" method="POST"></form>`, base); err == nil {
		t.Fatal("expected cross-origin totp form rejected")
	}
}

func TestObtainAndroidTokensWithTotpAndSecurityGuards(t *testing.T) {
	ctx := context.Background()

	// 1. 完整成功链路：authorize -> loginapp -> password -> totp -> authcode -> token
	t.Run("success-with-totp", func(t *testing.T) {
		var savedState, seenTotp, seenCSRF string
		hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Host == "oauth2.mail.com" && r.URL.Path == "/authorize":
				savedState = r.URL.Query().Get("state")
				resp := makeResp(303, "", "")
				resp.Header.Set("Location", "https://auth.mail.com/loginapp/oauth2?authcode-context=ctx-1")
				return resp, nil
			case r.URL.Host == "auth.mail.com" && r.URL.Path == "/loginapp/oauth2":
				resp := makeResp(200, "text/html", "<html>login</html>")
				resp.Header.Add("Set-Cookie", "sid=s1; Domain=.mail.com; Path=/; Secure")
				return resp, nil
			case r.URL.Host == "login.mail.com" && r.URL.Path == "/login":
				if !strings.Contains(r.Header.Get("Cookie"), "sid=s1") {
					t.Errorf("missing session cookie on password POST: %q", r.Header.Get("Cookie"))
				}
				resp := makeResp(303, "", "")
				resp.Header.Set("Location", "https://login.mail.com/totp-step")
				return resp, nil
			case r.URL.Host == "login.mail.com" && r.URL.Path == "/totp-step":
				html := `<html><title>2FA Check</title><form action="/login/totp" method="POST"><input type="hidden" name="csrf" value="t123"><input type="submit" name="go" value="OK"></form></html>`
				return makeResp(200, "text/html", html), nil
			case r.URL.Host == "login.mail.com" && r.URL.Path == "/login/totp":
				b, _ := io.ReadAll(r.Body)
				f, _ := url.ParseQuery(string(b))
				seenTotp = f.Get("totp")
				seenCSRF = f.Get("csrf")
				resp := makeResp(303, "", "")
				resp.Header.Set("Location", "https://oauth2.mail.com/authcode?authcode-context=ctx-1")
				return resp, nil
			case r.URL.Host == "oauth2.mail.com" && r.URL.Path == "/authcode":
				resp := makeResp(303, "", "")
				resp.Header.Set("Location", AndroidRedirectURI+"?code=final-code&state="+url.QueryEscape(savedState))
				return resp, nil
			case r.URL.Host == "oauth2.mail.com" && r.URL.Path == "/token":
				b, _ := io.ReadAll(r.Body)
				f, _ := url.ParseQuery(string(b))
				if f.Get("code") != "final-code" || f.Get("code_verifier") == "" {
					t.Errorf("bad token exchange form: %+v", f)
				}
				return makeResp(200, "application/json", `{"access_token":"at-ok","refresh_token":"rt-ok","expires_in":3600}`), nil
			default:
				t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
				return nil, nil
			}
		})}

		sess, err := ObtainAndroidTokens(ctx, AndroidLoginOptions{
			Email:      "user@mail.com",
			Password:   "secret",
			ReadCode:   func(context.Context) (string, error) { return " 123456 ", nil },
			HTTPClient: hc,
		})
		if err != nil {
			t.Fatalf("ObtainAndroidTokens: %v", err)
		}
		if sess.AccessToken != "at-ok" || sess.RefreshToken != "rt-ok" || seenTotp != "123456" || seenCSRF != "t123" {
			t.Fatalf("unexpected result: sess=%+v totp=%q csrf=%q", sess, seenTotp, seenCSRF)
		}
	})

	// 2. 跳转到非 mail.com 域名必须立刻阻断
	t.Run("block-evil-redirect", func(t *testing.T) {
		hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			resp := makeResp(303, "", "")
			resp.Header.Set("Location", "https://phishing.example/loginapp/oauth2?authcode-context=x")
			return resp, nil
		})}
		_, err := ObtainAndroidTokens(ctx, AndroidLoginOptions{
			Email:      "user@mail.com",
			Password:   "secret",
			HTTPClient: hc,
		})
		if err == nil || !strings.Contains(err.Error(), "unexpected login destination") {
			t.Fatalf("expected blocked redirect error, got %v", err)
		}
	})

	// 3. 登录触发 403 风控限流时给出明确提示
	t.Run("blocked-403", func(t *testing.T) {
		hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/authorize":
				resp := makeResp(303, "", "")
				resp.Header.Set("Location", "https://auth.mail.com/loginapp/oauth2?authcode-context=ctx")
				return resp, nil
			case "/loginapp/oauth2":
				return makeResp(200, "text/html", "<html></html>"), nil
			case "/login":
				return makeResp(403, "application/json", `{"error":"blocked"}`), nil
			default:
				return nil, errors.New("unexpected")
			}
		})}
		_, err := ObtainAndroidTokens(ctx, AndroidLoginOptions{
			Email:      "user@mail.com",
			Password:   "secret",
			HTTPClient: hc,
		})
		if err == nil || !strings.Contains(err.Error(), "blocked the login (HTTP 403") {
			t.Fatalf("expected 403 block message, got %v", err)
		}
	})

	// 4. 遇到未知风控页时报错信息不得泄露 query string
	t.Run("unknown-challenge-redacts-query", func(t *testing.T) {
		hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/authorize":
				resp := makeResp(303, "", "")
				resp.Header.Set("Location", "https://auth.mail.com/loginapp/oauth2?authcode-context=ctx")
				return resp, nil
			case "/loginapp/oauth2":
				return makeResp(200, "text/html", "<html></html>"), nil
			case "/login":
				resp := makeResp(303, "", "")
				resp.Header.Set("Location", "https://login.mail.com/captcha?secretToken=SHOULD_NOT_LEAK")
				return resp, nil
			case "/captcha":
				return makeResp(200, "text/html", "<html><title>Security Check</title></html>"), nil
			default:
				return nil, errors.New("unexpected")
			}
		})}
		_, err := ObtainAndroidTokens(ctx, AndroidLoginOptions{
			Email:      "user@mail.com",
			Password:   "secret",
			HTTPClient: hc,
		})
		if err == nil || !strings.Contains(err.Error(), "Security Check") || strings.Contains(err.Error(), "SHOULD_NOT_LEAK") {
			t.Fatalf("expected sanitized summary without query leak, got %v", err)
		}
	})
}

func TestSaveMailcomTokenSessionValidationAndCleanup(t *testing.T) {
	ctx := context.Background()

	// 成功：保存后 0700/0600 且通过 GET folders 校验
	dir := filepath.Join(t.TempDir(), "mailcom-session")
	okClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return makeResp(200, "application/json", `{"folders":[]}`), nil
	})}
	err := SaveMailcomTokenSession(ctx, "User@Mail.com", &TokenSession{
		AccessToken:  "at-1",
		RefreshToken: "rt-1",
	}, dir, okClient)
	if err != nil {
		t.Fatalf("SaveMailcomTokenSession ok: %v", err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("expected 1 session file, got %d", len(entries))
	}
	dInfo, _ := os.Stat(dir)
	fInfo, _ := os.Stat(filepath.Join(dir, entries[0].Name()))
	if dInfo.Mode().Perm() != 0o700 || fInfo.Mode().Perm() != 0o600 {
		t.Fatalf("unexpected perms: dir=%o file=%o", dInfo.Mode().Perm(), fInfo.Mode().Perm())
	}

	// 失败：验证不通过时应自动清理已落盘会话文件
	badDir := filepath.Join(t.TempDir(), "bad-session")
	badClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/token" {
			return makeResp(400, "application/json", `{"error":"invalid_grant"}`), nil
		}
		return makeResp(401, "application/json", `{}`), nil
	})}
	err = SaveMailcomTokenSession(ctx, "user@mail.com", &TokenSession{
		AccessToken:  "bad-at",
		RefreshToken: "bad-rt",
	}, badDir, badClient)
	if err == nil {
		t.Fatal("expected error on invalid mailbox access")
	}
	badEntries, _ := os.ReadDir(badDir)
	if len(badEntries) != 0 {
		t.Fatalf("expected invalid session cleaned up, found %+v", badEntries)
	}
}
