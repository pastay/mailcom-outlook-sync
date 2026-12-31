package mailcom

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"
)

const (
	maxLoginHops      = 15
	maxTotpPageBytes  = 1_000_000
	maxTotpAttempts   = 3
	maxPageTitleRunes = 80
)

var (
	reSixDigits           = regexp.MustCompile(`^\d{6}$`)
	skippedTotpInputTypes = map[string]struct{}{
		"button": {},
		"submit": {},
		"reset":  {},
		"image":  {},
		"file":   {},
	}
)

type AuthorizeRequest struct {
	AuthorizeURL string
	Verifier     string
	State        string
}

type TotpForm struct {
	Action string
	Method string
	Fields map[string]string
	Submit map[string]string
}

type AndroidLoginOptions struct {
	Email      string
	Password   string
	ReadCode   func(ctx context.Context) (string, error)
	HTTPClient *http.Client
}

// --- 严格 HTTPS *.mail.com 白名单校验 ---

func mailHTTPS(rawURL string) (*url.URL, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, &AuthError{Message: "unexpected OAuth destination"}
	}
	if parsed.Scheme != "https" {
		return nil, &AuthError{Message: "unexpected OAuth destination"}
	}
	if port := parsed.Port(); port != "" && port != "443" {
		return nil, &AuthError{Message: "unexpected OAuth destination"}
	}
	host := strings.ToLower(parsed.Hostname())
	if host != "mail.com" && !strings.HasSuffix(host, ".mail.com") {
		return nil, &AuthError{Message: "unexpected OAuth destination"}
	}
	return parsed, nil
}

func isExactHTTPSOrigin(u *url.URL, expectedHost string) bool {
	if u == nil || u.Scheme != "https" {
		return false
	}
	if port := u.Port(); port != "" && port != "443" {
		return false
	}
	return strings.EqualFold(u.Hostname(), expectedHost)
}

// --- 自定义 CookieJar（对齐 src/mailcom-auth.mjs 行为与 RFC 6265 路径边界/过期匹配） ---

type storedCookie struct {
	name      string
	value     string
	domain    string
	path      string
	hostOnly  bool
	secure    bool
	expiresAt time.Time // 零值表示会话级 Cookie
}

type CookieJar struct {
	cookies map[string]storedCookie
	now     func() time.Time
}

func NewCookieJar() *CookieJar {
	return &CookieJar{
		cookies: make(map[string]storedCookie),
		now:     time.Now,
	}
}

func (j *CookieJar) nowTime() time.Time {
	if j.now != nil {
		return j.now()
	}
	return time.Now()
}

func cookiePathMatch(reqPath, cookiePath string) bool {
	if reqPath == cookiePath {
		return true
	}
	if !strings.HasPrefix(reqPath, cookiePath) {
		return false
	}
	return strings.HasSuffix(cookiePath, "/") || reqPath[len(cookiePath)] == '/'
}

func parseCookieExpires(raw string) (time.Time, bool) {
	if raw == "" {
		return time.Time{}, false
	}
	if t, err := http.ParseTime(raw); err == nil {
		return t, true
	}
	for _, layout := range []string{
		"Mon, 02-Jan-2006 15:04:05 MST",
		"Mon, 02-Jan-06 15:04:05 MST",
		"Mon, 2-Jan-2006 15:04:05 MST",
		"Mon, 2-Jan-06 15:04:05 MST",
		time.RFC1123Z,
	} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func (j *CookieJar) Header(target *url.URL) string {
	if target == nil || len(j.cookies) == 0 {
		return ""
	}
	host := strings.ToLower(target.Hostname())
	path := target.Path
	if path == "" {
		path = "/"
	}
	isHTTPS := target.Scheme == "https"
	now := j.nowTime()

	keys := make([]string, 0, len(j.cookies))
	for k := range j.cookies {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	pairs := make([]string, 0, len(keys))
	for _, k := range keys {
		c := j.cookies[k]
		if !c.expiresAt.IsZero() && !now.Before(c.expiresAt) {
			continue
		}
		hostOK := c.hostOnly && host == c.domain ||
			(!c.hostOnly && (host == c.domain || strings.HasSuffix(host, "."+c.domain)))
		if !hostOK {
			continue
		}
		if !cookiePathMatch(path, c.path) {
			continue
		}
		if c.secure && !isHTTPS {
			continue
		}
		pairs = append(pairs, c.name+"="+c.value)
	}
	return strings.Join(pairs, "; ")
}

func (j *CookieJar) Absorb(resp *http.Response, requestURL *url.URL) {
	if resp == nil {
		return
	}
	source := requestURL
	if resp.Request != nil && resp.Request.URL != nil {
		source = resp.Request.URL
	}
	if source == nil {
		return
	}
	sourceHost := strings.ToLower(source.Hostname())
	now := j.nowTime()

	for _, raw := range resp.Header.Values("Set-Cookie") {
		segments := strings.Split(raw, ";")
		if len(segments) == 0 {
			continue
		}
		first := strings.TrimSpace(segments[0])
		eq := strings.IndexByte(first, '=')
		if eq <= 0 {
			continue
		}
		name := first[:eq]
		value := first[eq+1:]

		var (
			hasDomain  bool
			domain     string
			path       string
			secure     bool
			hasMaxAge  bool
			maxAge     int
			hasExpires bool
			expiresAt  time.Time
		)
		for _, part := range segments[1:] {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			attrEq := strings.IndexByte(part, '=')
			attrKey := strings.ToLower(part)
			attrVal := ""
			if attrEq >= 0 {
				attrKey = strings.ToLower(strings.TrimSpace(part[:attrEq]))
				attrVal = strings.TrimSpace(part[attrEq+1:])
			}
			switch attrKey {
			case "domain":
				if attrVal != "" {
					hasDomain = true
					domain = strings.ToLower(strings.TrimPrefix(attrVal, "."))
				}
			case "path":
				if attrVal != "" {
					path = attrVal
				}
			case "secure":
				secure = true
			case "max-age":
				if age, err := strconv.Atoi(attrVal); err == nil {
					hasMaxAge = true
					maxAge = age
				}
			case "expires":
				if parsed, ok := parseCookieExpires(attrVal); ok {
					hasExpires = true
					expiresAt = parsed
				}
			}
		}

		hostOnly := !hasDomain
		if hostOnly {
			domain = sourceHost
		}
		if domain == "" {
			continue
		}
		// 拒绝跨站 Set-Cookie
		if sourceHost != domain && !strings.HasSuffix(sourceHost, "."+domain) {
			continue
		}
		if path == "" {
			path = defaultCookiePath(source.Path)
		}

		// 按 RFC 6265：Max-Age 优先级高于 Expires
		var (
			expired     bool
			finalExpiry time.Time
		)
		if hasMaxAge {
			if maxAge <= 0 {
				expired = true
			} else {
				finalExpiry = now.Add(time.Duration(maxAge) * time.Second)
			}
		} else if hasExpires {
			if !expiresAt.After(now) {
				expired = true
			} else {
				finalExpiry = expiresAt
			}
		}

		key := name + "\x00" + domain + "\x00" + path
		if expired || value == "" {
			delete(j.cookies, key)
			continue
		}
		j.cookies[key] = storedCookie{
			name:      name,
			value:     value,
			domain:    domain,
			path:      path,
			hostOnly:  hostOnly,
			secure:    secure,
			expiresAt: finalExpiry,
		}
	}
}

func defaultCookiePath(pathname string) string {
	idx := strings.LastIndexByte(pathname, '/')
	if idx < 0 {
		return "/"
	}
	return pathname[:idx+1]
}

// --- PKCE 构建与回调解析 ---

func BuildAndroidAuthorizeRequest(email string) (AuthorizeRequest, error) {
	verifierBytes := make([]byte, 48)
	if _, err := rand.Read(verifierBytes); err != nil {
		return AuthorizeRequest{}, err
	}
	stateBytes := make([]byte, 32)
	if _, err := rand.Read(stateBytes); err != nil {
		return AuthorizeRequest{}, err
	}

	verifier := base64.RawURLEncoding.EncodeToString(verifierBytes)
	state := base64.RawURLEncoding.EncodeToString(stateBytes)
	challengeSum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(challengeSum[:])

	q := url.Values{}
	q.Set("client_id", AndroidClientID)
	q.Set("redirect_uri", AndroidRedirectURI)
	q.Set("response_type", "code")
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("login_hint", strings.TrimSpace(email))
	q.Set("code_challenge_method", "S256")

	return AuthorizeRequest{
		AuthorizeURL: OAuthBaseURL + "/authorize?" + q.Encode(),
		Verifier:     verifier,
		State:        state,
	}, nil
}

func ExtractAuthCode(callbackInput, expectedState string) (string, error) {
	raw := strings.TrimSpace(callbackInput)
	if raw == "" {
		return "", &ValidationError{Message: "callback URL or authorization code is required"}
	}
	if !strings.Contains(raw, "://") {
		code := strings.TrimSpace(strings.TrimPrefix(raw, "code="))
		if code == "" {
			return "", &ValidationError{Message: "authorization code was empty"}
		}
		return code, nil
	}

	callback, err := url.Parse(raw)
	if err != nil {
		return "", &ValidationError{Message: "invalid OAuth callback URL"}
	}
	expected, err := url.Parse(AndroidRedirectURI)
	if err != nil {
		return "", err
	}
	if callback.Scheme != expected.Scheme ||
		!strings.EqualFold(callback.Host, expected.Host) ||
		callback.Path != expected.Path {
		return "", &AuthError{
			Message: fmt.Sprintf("unexpected OAuth callback URI: %s://%s%s", callback.Scheme, callback.Host, callback.Path),
		}
	}
	if expectedState != "" && callback.Query().Get("state") != expectedState {
		return "", &AuthError{Message: "OAuth state mismatch"}
	}
	code := callback.Query().Get("code")
	if code == "" {
		return "", &AuthError{Message: "OAuth code was missing from callback URL"}
	}
	return code, nil
}

// --- TOTP 表单与页面脱敏摘要 ---

func ParseTotpForm(htmlText string, baseURL *url.URL) (*TotpForm, error) {
	if baseURL == nil {
		return nil, errors.New("base URL is required")
	}
	tokenizer := html.NewTokenizer(strings.NewReader(htmlText))
	var (
		current *TotpForm
		matches []*TotpForm
	)

	for {
		tt := tokenizer.Next()
		if tt == html.ErrorToken {
			if errors.Is(tokenizer.Err(), io.EOF) {
				break
			}
			return nil, tokenizer.Err()
		}

		tok := tokenizer.Token()
		switch tt {
		case html.StartTagToken, html.SelfClosingTagToken:
			switch tok.Data {
			case "form":
				method := strings.ToLower(strings.TrimSpace(attrValue(tok, "method")))
				if method == "" {
					method = "get"
				}
				current = &TotpForm{
					Action: attrValue(tok, "action"),
					Method: method,
					Fields: make(map[string]string),
					Submit: make(map[string]string),
				}
			case "input":
				if current == nil {
					continue
				}
				name := attrValue(tok, "name")
				if name == "" {
					continue
				}
				inputType := strings.ToLower(strings.TrimSpace(attrValue(tok, "type")))
				if inputType == "" {
					inputType = "text"
				}
				if (inputType == "checkbox" || inputType == "radio") && !hasAttr(tok, "checked") {
					continue
				}
				val := attrValue(tok, "value")
				if inputType == "submit" && len(current.Submit) == 0 {
					current.Submit[name] = val
				}
				if _, skip := skippedTotpInputTypes[inputType]; !skip {
					current.Fields[name] = val
				}
			case "button":
				if current == nil {
					continue
				}
				name := attrValue(tok, "name")
				if name == "" {
					continue
				}
				btnType := strings.ToLower(strings.TrimSpace(attrValue(tok, "type")))
				if btnType == "" {
					btnType = "submit"
				}
				if btnType == "submit" && len(current.Submit) == 0 {
					current.Submit[name] = attrValue(tok, "value")
				}
			}

		case html.EndTagToken:
			if tok.Data != "form" || current == nil {
				continue
			}
			actionURL, err := baseURL.Parse(current.Action)
			if err == nil && isExactHTTPSOrigin(actionURL, "login.mail.com") && actionURL.Path == "/login/totp" {
				matches = append(matches, current)
			}
			current = nil
		}
	}

	if len(matches) != 1 || matches[0].Method != "post" {
		return nil, &AuthError{Message: "unsupported two-factor challenge"}
	}
	return matches[0], nil
}

func safePageSummary(htmlText string, pageURL *url.URL) string {
	where := ""
	if pageURL != nil {
		where = pageURL.Scheme + "://" + pageURL.Host + pageURL.Path
	}

	tokenizer := html.NewTokenizer(strings.NewReader(htmlText))
	inTitle := false
	var titleBuf strings.Builder
	for {
		tt := tokenizer.Next()
		if tt == html.ErrorToken {
			break
		}
		tok := tokenizer.Token()
		switch tt {
		case html.StartTagToken:
			if tok.Data == "title" {
				inTitle = true
			}
		case html.EndTagToken:
			if tok.Data == "title" && inTitle {
				inTitle = false
				goto done
			}
		case html.TextToken:
			if inTitle {
				titleBuf.WriteString(tok.Data)
			}
		}
	}
done:
	title := strings.Join(strings.Fields(titleBuf.String()), " ")
	runes := []rune(title)
	if len(runes) > maxPageTitleRunes {
		title = string(runes[:maxPageTitleRunes])
	}
	if title != "" {
		return fmt.Sprintf("%s (%q)", where, title)
	}
	return where
}

func attrValue(tok html.Token, key string) string {
	for _, a := range tok.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func hasAttr(tok html.Token, key string) bool {
	for _, a := range tok.Attr {
		if a.Key == key {
			return true
		}
	}
	return false
}

// --- Android OAuth 完整登录、换码与会话落盘校验 ---

func cloneHTTPNoRedirect(base *http.Client) *http.Client {
	if base == nil {
		return &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	cp := *base
	cp.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &cp
}

func requiredLocation(resp *http.Response, source *url.URL, label string) (*url.URL, error) {
	loc := resp.Header.Get("Location")
	if loc == "" {
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
			return nil, &AuthError{
				Status: resp.StatusCode,
				Message: fmt.Sprintf(
					"mail.com blocked the login (HTTP %d at %s), usually after repeated failed logins; wait before retrying",
					resp.StatusCode, label,
				),
			}
		}
		return nil, &AuthError{
			Status:  resp.StatusCode,
			Message: fmt.Sprintf("%s did not redirect (HTTP %d)", label, resp.StatusCode),
		}
	}
	resolved, err := source.Parse(loc)
	if err != nil {
		return nil, &AuthError{Message: fmt.Sprintf("%s returned invalid Location URL", label)}
	}
	return resolved, nil
}

func ObtainAndroidTokens(ctx context.Context, opts AndroidLoginOptions) (*TokenSession, error) {
	email := accountKey(opts.Email)
	if email == "" || opts.Password == "" {
		return nil, &ValidationError{Message: "email and mail.com password are required"}
	}

	httpClient := cloneHTTPNoRedirect(opts.HTTPClient)
	authReq, err := BuildAndroidAuthorizeRequest(email)
	if err != nil {
		return nil, err
	}
	jar := NewCookieJar()

	doRequest := func(rawURL, method string, headers map[string]string, body io.Reader) (*http.Response, *url.URL, error) {
		target, err := mailHTTPS(rawURL)
		if err != nil {
			return nil, nil, err
		}
		req, err := http.NewRequestWithContext(ctx, method, target.String(), body)
		if err != nil {
			return nil, nil, err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		req.Header.Set("User-Agent", WebViewUA)
		req.Header.Set("Accept-Language", WebViewAcceptLanguage)
		if cookieHeader := jar.Header(target); cookieHeader != "" {
			req.Header.Set("Cookie", cookieHeader)
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			return nil, nil, err
		}
		jar.Absorb(resp, target)
		return resp, target, nil
	}

	drainClose := func(resp *http.Response) {
		if resp != nil && resp.Body != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, drainLimitBytes))
			_ = resp.Body.Close()
		}
	}

	// 1. 请求 /authorize 获取 auth.mail.com 登录地址
	authResp, authURL, err := doRequest(authReq.AuthorizeURL, http.MethodGet, nil, nil)
	if err != nil {
		return nil, err
	}
	loginAppURL, err := requiredLocation(authResp, authURL, "OAuth authorization")
	drainClose(authResp)
	if err != nil {
		return nil, err
	}
	if !isExactHTTPSOrigin(loginAppURL, "auth.mail.com") {
		return nil, &AuthError{Message: "unexpected login destination"}
	}
	authCtx := loginAppURL.Query().Get("authcode-context")
	if authCtx == "" {
		return nil, &AuthError{Message: "missing OAuth login context"}
	}

	// 2. 打开登录页获取前置 Cookie
	pageResp, _, err := doRequest(loginAppURL.String(), http.MethodGet, nil, nil)
	if err != nil {
		return nil, err
	}
	pageStatus := pageResp.StatusCode
	drainClose(pageResp)
	if pageStatus < 200 || pageStatus >= 300 {
		return nil, &AuthError{Status: pageStatus, Message: fmt.Sprintf("login page failed (HTTP %d)", pageStatus)}
	}

	// 3. 提交账号密码表单
	failQ := url.Values{}
	failQ.Set("status", "login_failed")
	failQ.Set("login_hint", email)
	failQ.Set("authcode-context", authCtx)

	successQ := url.Values{}
	successQ.Set("authcode-context", authCtx)

	loginForm := url.Values{}
	loginForm.Set("password", opts.Password)
	loginForm.Set("service", "oauth2")
	loginForm.Set("successURL", OAuthBaseURL+"/authcode?"+successQ.Encode())
	loginForm.Set("loginFailedURL", "https://auth.mail.com/loginapp/oauth2?"+failQ.Encode())
	loginForm.Set("loginErrorURL", "https://auth.mail.com/login/error")
	loginForm.Set("statistics", "")
	loginForm.Set("username", email)

	loginResp, loginTarget, err := doRequest(
		"https://login.mail.com/login",
		http.MethodPost,
		map[string]string{
			"Accept":       "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
			"Content-Type": MIMEFormURLEncoded,
			"Origin":       "https://auth.mail.com",
			"Referer":      loginAppURL.String(),
		},
		strings.NewReader(loginForm.Encode()),
	)
	if err != nil {
		return nil, err
	}
	next, err := requiredLocation(loginResp, loginTarget, "password login")
	drainClose(loginResp)
	if err != nil {
		return nil, err
	}

	// 4. 逐跳跟踪并处理 2FA TOTP 挑战
	codeAttempts := 0
	for hop := 0; hop < maxLoginHops && !(isExactHTTPSOrigin(next, "oauth2.mail.com") && next.Path == "/authcode"); hop++ {
		if _, err := mailHTTPS(next.String()); err != nil {
			return nil, err
		}
		if next.Query().Get("status") == "login_failed" {
			return nil, &AuthError{Message: "mail.com rejected the password or two-factor code"}
		}

		hopResp, hopURL, err := doRequest(next.String(), http.MethodGet, nil, nil)
		if err != nil {
			return nil, err
		}
		if hopResp.Header.Get("Location") != "" {
			resolved, locErr := requiredLocation(hopResp, hopURL, "redirect")
			drainClose(hopResp)
			if locErr != nil {
				return nil, locErr
			}
			next = resolved
			continue
		}

		rawHTML, readErr := io.ReadAll(io.LimitReader(hopResp.Body, maxTotpPageBytes+1))
		_ = hopResp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if len(rawHTML) > maxTotpPageBytes {
			return nil, &AuthError{Message: "two-factor page was too large"}
		}

		totpForm, parseErr := ParseTotpForm(string(rawHTML), hopURL)
		if parseErr != nil {
			summary := safePageSummary(string(rawHTML), hopURL)
			if codeAttempts > 0 {
				return nil, &AuthError{Message: "unsupported page after two-factor submission: " + summary}
			}
			return nil, &AuthError{Message: "unsupported two-factor challenge: " + summary}
		}
		if codeAttempts >= maxTotpAttempts {
			return nil, &AuthError{Message: "two-factor challenge did not complete after three codes"}
		}
		if opts.ReadCode == nil {
			return nil, &ValidationError{Message: "two-factor code callback is required"}
		}
		rawCode, err := opts.ReadCode(ctx)
		if err != nil {
			return nil, err
		}
		code := strings.TrimSpace(rawCode)
		if !reSixDigits.MatchString(code) {
			return nil, &ValidationError{Message: "two-factor code must contain six digits"}
		}

		actionURL, err := hopURL.Parse(totpForm.Action)
		if err != nil {
			return nil, &AuthError{Message: "invalid two-factor form action"}
		}
		submitForm := url.Values{}
		for k, v := range totpForm.Fields {
			submitForm.Set(k, v)
		}
		submitForm.Set("totp", code)
		for k, v := range totpForm.Submit {
			submitForm.Set(k, v)
		}

		totpResp, totpTarget, err := doRequest(
			actionURL.String(),
			http.MethodPost,
			map[string]string{
				"Content-Type": MIMEFormURLEncoded,
				"Origin":       hopURL.Scheme + "://" + hopURL.Host,
				"Referer":      hopURL.String(),
			},
			strings.NewReader(submitForm.Encode()),
		)
		if err != nil {
			return nil, err
		}
		codeAttempts++
		resolved, locErr := requiredLocation(totpResp, totpTarget, "two-factor login")
		drainClose(totpResp)
		if locErr != nil {
			return nil, locErr
		}
		next = resolved
	}

	if !(isExactHTTPSOrigin(next, "oauth2.mail.com") && next.Path == "/authcode") {
		return nil, &AuthError{Message: "OAuth login did not return an authorization code"}
	}

	// 5. 获取自定义 scheme 回调 URL 并提取授权码
	codeResp, codeTarget, err := doRequest(next.String(), http.MethodGet, nil, nil)
	if err != nil {
		return nil, err
	}
	callbackURL, err := requiredLocation(codeResp, codeTarget, "OAuth code")
	drainClose(codeResp)
	if err != nil {
		return nil, err
	}

	code, err := ExtractAuthCode(callbackURL.String(), authReq.State)
	if err != nil {
		return nil, err
	}
	return ExchangeAndroidAuthCode(ctx, code, authReq.Verifier, httpClient)
}

func ExchangeAndroidAuthCode(ctx context.Context, code, codeVerifier string, httpClient *http.Client) (*TokenSession, error) {
	return exchangeAndroidAuthCode(ctx, code, codeVerifier, httpClient, time.Now)
}

func exchangeAndroidAuthCode(
	ctx context.Context,
	code string,
	codeVerifier string,
	httpClient *http.Client,
	nowFn func() time.Time,
) (*TokenSession, error) {
	code = strings.TrimSpace(code)
	codeVerifier = strings.TrimSpace(codeVerifier)
	if code == "" || codeVerifier == "" {
		return nil, &ValidationError{Message: "authorization code and code_verifier are required"}
	}
	if nowFn == nil {
		nowFn = time.Now
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", AndroidRedirectURI)
	form.Set("client_id", AndroidClientID)
	form.Set("code_verifier", codeVerifier)

	tok, err := postAndroidOAuthToken(ctx, httpClient, form)
	if err != nil {
		return nil, err
	}
	if tok.AccessToken == "" || tok.RefreshToken == "" {
		return nil, &AuthError{Message: "OAuth token exchange missing access_token or refresh_token"}
	}

	nowMs := nowFn().UnixMilli()
	sess := &TokenSession{
		AccessToken:  tok.AccessToken,
		RefreshToken: tok.RefreshToken,
		CreatedAt:    nowMs,
		UpdatedAt:    nowMs,
	}
	if tok.ExpiresIn > 0 {
		sess.ExpiresAt = nowMs + tok.ExpiresIn*1000
	}
	return sess, nil
}

func postAndroidOAuthToken(ctx context.Context, httpClient *http.Client, form url.Values) (*oauthTokenResponse, error) {
	client := cloneHTTPNoRedirect(httpClient)
	endpoint := OAuthBaseURL + "/token"

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	ApplyAppHeaders(req.Header.Set)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Authorization", AndroidOAuthBasicAuth)
	req.Header.Set("Content-Type", MIMETokenForm)

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, drainLimitBytes))
	if err != nil {
		return nil, err
	}

	var parsed oauthTokenResponse
	_ = json.Unmarshal(body, &parsed)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.StatusCode == http.StatusBadRequest ||
			resp.StatusCode == http.StatusUnauthorized ||
			resp.StatusCode == http.StatusForbidden {
			msg := parsed.ErrorDescription
			if msg == "" {
				msg = parsed.Error
			}
			if msg == "" {
				msg = fmt.Sprintf("OAuth token request failed with %d", resp.StatusCode)
			}
			return nil, &AuthError{Status: resp.StatusCode, Message: msg}
		}
		return nil, &APIError{
			Status: resp.StatusCode,
			Method: http.MethodPost,
			URL:    redactURLQuery(endpoint),
			Body:   string(body),
		}
	}
	return &parsed, nil
}

// SaveMailcomTokenSession 原子写入会话并以只读 GET folders 验证可用性；验证失败自动删除会话文件。
func SaveMailcomTokenSession(
	ctx context.Context,
	email string,
	token *TokenSession,
	sessionDir string,
	httpClient *http.Client,
) error {
	if token == nil || token.AccessToken == "" || token.RefreshToken == "" {
		return &ValidationError{Message: "access token and refresh token are required"}
	}
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(sessionDir, 0o700)

	store := NewFileSessionStore(sessionDir)
	nowMs := time.Now().UnixMilli()
	toSave := *token
	toSave.AccountEmail = accountKey(email)
	if toSave.CreatedAt == 0 {
		toSave.CreatedAt = nowMs
	}
	if toSave.UpdatedAt == 0 {
		toSave.UpdatedAt = nowMs
	}

	if err := store.Save(email, toSave); err != nil {
		return err
	}

	client, err := NewClient(ClientOptions{
		Email:      email,
		Store:      store,
		HTTPClient: httpClient,
	})
	if err != nil {
		_ = store.Delete(email)
		return err
	}
	if _, err := client.Login(ctx); err != nil {
		_ = store.Delete(email)
		return fmt.Errorf("the new OAuth session could not access the mail.com mailbox: %w", err)
	}
	if _, err := client.ListFolders(ctx); err != nil {
		_ = store.Delete(email)
		return fmt.Errorf("the new OAuth session could not access the mail.com mailbox: %w", err)
	}
	return nil
}
