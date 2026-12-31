package cli

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mailcom-outlook-sync/internal/config"
	"mailcom-outlook-sync/internal/graph"
	"mailcom-outlook-sync/internal/mailcom"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func makeResp(status int, ct, body string) *http.Response {
	h := make(http.Header)
	if ct != "" {
		h.Set("Content-Type", ct)
	}
	return &http.Response{
		StatusCode: status,
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func unsetEnvForTest(t *testing.T, key string) {
	t.Helper()
	prev, had := os.LookupEnv(key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("Unsetenv(%s): %v", key, err)
	}
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(key, prev)
		} else {
			_ = os.Unsetenv(key)
		}
	})
}

func withStdio(t *testing.T, stdinContent string, fn func() error) (string, error) {
	t.Helper()

	origIn, origOut := os.Stdin, os.Stdout
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		_ = inR.Close()
		_ = inW.Close()
		t.Fatalf("stdout pipe: %v", err)
	}

	if _, err := io.WriteString(inW, stdinContent); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	_ = inW.Close()

	os.Stdin = inR
	os.Stdout = outW
	defer func() {
		os.Stdin = origIn
		os.Stdout = origOut
		_ = inR.Close()
		_ = outR.Close()
	}()

	runErr := fn()
	_ = outW.Close()
	outBytes, _ := io.ReadAll(outR)
	return string(outBytes), runErr
}

func TestSetupMailcomBrowserFlow(t *testing.T) {
	dataDir := t.TempDir()
	var out bytes.Buffer
	apiClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == "oauth2.mail.com" && r.URL.Path == "/token":
			return makeResp(200, "application/json", `{"access_token":"b-at","refresh_token":"b-rt","expires_in":3600}`), nil
		case strings.HasSuffix(r.URL.Path, "/folders"):
			return makeResp(200, "application/json", `{"folders":[]}`), nil
		default:
			t.Fatalf("unexpected request: %s", r.URL.String())
			return nil, nil
		}
	})}

	// 通过 raw code 形式直接完成流程（并验证输出了 PKCE authorize URL）
	in := strings.NewReader("code=raw-browser-code\n")
	if err := setupMailcomBrowser(context.Background(), dataDir, "user@mail.com", in, &out, apiClient); err != nil {
		t.Fatalf("setupMailcomBrowser: %v", err)
	}
	if !strings.Contains(out.String(), "https://oauth2.mail.com/authorize?") ||
		!strings.Contains(out.String(), "OK: mail.com OAuth session saved") {
		t.Fatalf("unexpected output: %s", out.String())
	}

	store := mailcom.NewFileSessionStore(filepath.Join(dataDir, "mailcom-session"))
	saved, err := store.Load("user@mail.com")
	if err != nil || saved == nil || saved.AccessToken != "b-at" || saved.RefreshToken != "b-rt" {
		t.Fatalf("unexpected saved session: %+v %v", saved, err)
	}
}

func TestSetupMailcomCLIFlowNeverStoresPassword(t *testing.T) {
	dataDir := t.TempDir()
	var out bytes.Buffer
	var savedState string

	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Host == "oauth2.mail.com" && r.URL.Path == "/authorize":
			savedState = r.URL.Query().Get("state")
			resp := makeResp(303, "", "")
			resp.Header.Set("Location", "https://auth.mail.com/loginapp/oauth2?authcode-context=c1")
			return resp, nil
		case r.URL.Host == "auth.mail.com" && r.URL.Path == "/loginapp/oauth2":
			return makeResp(200, "text/html", "<html></html>"), nil
		case r.URL.Host == "login.mail.com" && r.URL.Path == "/login":
			resp := makeResp(303, "", "")
			resp.Header.Set("Location", "https://oauth2.mail.com/authcode?authcode-context=c1")
			return resp, nil
		case r.URL.Host == "oauth2.mail.com" && r.URL.Path == "/authcode":
			resp := makeResp(303, "", "")
			resp.Header.Set("Location", mailcom.AndroidRedirectURI+"?code=cli-code&state="+url.QueryEscape(savedState))
			return resp, nil
		case r.URL.Host == "oauth2.mail.com" && r.URL.Path == "/token":
			return makeResp(200, "application/json", `{"access_token":"cli-at","refresh_token":"cli-rt","expires_in":3600}`), nil
		case strings.HasSuffix(r.URL.Path, "/folders"):
			return makeResp(200, "application/json", `{"folders":[]}`), nil
		default:
			t.Fatalf("unexpected request: %s", r.URL.String())
			return nil, nil
		}
	})}

	const superSecret = "MY_ULTRA_SECRET_PASSWORD"
	in := strings.NewReader("user@mail.com\n")
	readSecret := func(label string) (string, error) {
		if strings.Contains(label, "password") {
			return superSecret, nil
		}
		return "123456", nil
	}

	if err := setupMailcomCLI(context.Background(), dataDir, "", in, &out, readSecret, hc, hc); err != nil {
		t.Fatalf("setupMailcomCLI: %v", err)
	}

	sessionDir := filepath.Join(dataDir, "mailcom-session")
	entries, err := os.ReadDir(sessionDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 session file, got %d (%v)", len(entries), err)
	}
	raw, _ := os.ReadFile(filepath.Join(sessionDir, entries[0].Name()))
	if strings.Contains(string(raw), superSecret) {
		t.Fatal("password must never be stored in session file")
	}
}

func TestSetupOutlookFlowAndValidation(t *testing.T) {
	dataDir := t.TempDir()
	var out bytes.Buffer

	if err := setupOutlook(context.Background(), dataDir, "00000000-0000-0000-0000-000000000000", &out, nil); err == nil {
		t.Fatal("expected error for all-zero OUTLOOK_CLIENT_ID")
	}

	apiClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/consumers/oauth2/v2.0/devicecode":
			return makeResp(200, "application/json", `{"device_code":"dc-1","message":"Open https://login.microsoft.com/device","interval":1,"expires_in":60}`), nil
		case "/consumers/oauth2/v2.0/token":
			return makeResp(200, "application/json", `{"access_token":"ms-at","refresh_token":"ms-rt","expires_in":3600}`), nil
		default:
			t.Fatalf("unexpected request: %s", r.URL.String())
			return nil, nil
		}
	})}

	// 验证真实 Device Code 请求与原子写盘（interval 最小 2s）
	if err := setupOutlook(context.Background(), dataDir, "11111111-2222-3333-4444-555555555555", &out, apiClient); err != nil {
		t.Fatalf("setupOutlook: %v", err)
	}
	if !strings.Contains(out.String(), "https://login.microsoft.com/device") {
		t.Fatalf("expected device code message in stdout, got %s", out.String())
	}

	sessionPath := filepath.Join(dataDir, "outlook-session.json")
	info, err := os.Stat(sessionPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 outlook-session.json, info=%v err=%v", info, err)
	}
	var saved graph.Session
	if exists, err := config.ReadJSONFile(sessionPath, &saved); err != nil || !exists || saved.RefreshToken != "ms-rt" {
		t.Fatalf("unexpected saved Outlook session: exists=%v sess=%+v err=%v", exists, saved, err)
	}
}

func TestExportedSetupEntrypoints(t *testing.T) {
	t.Run("SetupMailcomBrowser-loads-env-and-saves", func(t *testing.T) {
		dataDir := t.TempDir()
		t.Setenv("DATA_DIR", dataDir)
		unsetEnvForTest(t, "MAILCOM_EMAIL")
		if err := os.WriteFile(filepath.Join(dataDir, ".env"), []byte("MAILCOM_EMAIL=EnvUser@mail.com\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		apiClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Host == "oauth2.mail.com" && r.URL.Path == "/token":
				return makeResp(200, "application/json", `{"access_token":"eb-at","refresh_token":"eb-rt","expires_in":3600}`), nil
			case strings.HasSuffix(r.URL.Path, "/folders"):
				return makeResp(200, "application/json", `{"folders":[]}`), nil
			default:
				t.Fatalf("unexpected request: %s", r.URL.String())
				return nil, nil
			}
		})}

		out, err := withStdio(t, "code=exported-browser-code\n", func() error {
			return SetupMailcomBrowser(context.Background(), nil, apiClient)
		})
		if err != nil {
			t.Fatalf("SetupMailcomBrowser: %v", err)
		}
		if !strings.Contains(out, "OK: mail.com OAuth session saved") {
			t.Fatalf("unexpected stdout: %s", out)
		}
		store := mailcom.NewFileSessionStore(filepath.Join(dataDir, "mailcom-session"))
		saved, err := store.Load("envuser@mail.com")
		if err != nil || saved == nil || saved.RefreshToken != "eb-rt" {
			t.Fatalf("unexpected saved session: %+v %v", saved, err)
		}
	})

	t.Run("SetupMailcomCLI-requires-tty-and-runs-with-reader", func(t *testing.T) {
		dataDir := t.TempDir()
		t.Setenv("DATA_DIR", dataDir)
		unsetEnvForTest(t, "MAILCOM_EMAIL")
		if err := os.WriteFile(filepath.Join(dataDir, ".env"), []byte("MAILCOM_EMAIL=cliuser@mail.com\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// 非 TTY 标准输入应被 readTerminalSecret 拦截
		if _, err := withStdio(t, "", func() error {
			return SetupMailcomCLI(context.Background(), nil, nil)
		}); err == nil || !strings.Contains(err.Error(), "interactive terminal is required") {
			t.Fatalf("expected non-TTY error, got %v", err)
		}

		// 注入 secretReader 验证完整导出入口链路
		origReader := defaultSecretReader
		defaultSecretReader = func(io.Writer) secretReader {
			return func(string) (string, error) { return "secret-pass", nil }
		}
		t.Cleanup(func() { defaultSecretReader = origReader })

		var savedState string
		hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch {
			case r.URL.Host == "oauth2.mail.com" && r.URL.Path == "/authorize":
				savedState = r.URL.Query().Get("state")
				resp := makeResp(303, "", "")
				resp.Header.Set("Location", "https://auth.mail.com/loginapp/oauth2?authcode-context=c2")
				return resp, nil
			case r.URL.Host == "auth.mail.com" && r.URL.Path == "/loginapp/oauth2":
				return makeResp(200, "text/html", "<html></html>"), nil
			case r.URL.Host == "login.mail.com" && r.URL.Path == "/login":
				resp := makeResp(303, "", "")
				resp.Header.Set("Location", "https://oauth2.mail.com/authcode?authcode-context=c2")
				return resp, nil
			case r.URL.Host == "oauth2.mail.com" && r.URL.Path == "/authcode":
				resp := makeResp(303, "", "")
				resp.Header.Set("Location", mailcom.AndroidRedirectURI+"?code=ecli-code&state="+url.QueryEscape(savedState))
				return resp, nil
			case r.URL.Host == "oauth2.mail.com" && r.URL.Path == "/token":
				return makeResp(200, "application/json", `{"access_token":"ec-at","refresh_token":"ec-rt","expires_in":3600}`), nil
			case strings.HasSuffix(r.URL.Path, "/folders"):
				return makeResp(200, "application/json", `{"folders":[]}`), nil
			default:
				t.Fatalf("unexpected request: %s", r.URL.String())
				return nil, nil
			}
		})}

		out, err := withStdio(t, "", func() error {
			return SetupMailcomCLI(context.Background(), hc, hc)
		})
		if err != nil {
			t.Fatalf("SetupMailcomCLI: %v", err)
		}
		if !strings.Contains(out, "OK: mail.com OAuth session saved") {
			t.Fatalf("unexpected stdout: %s", out)
		}
		store := mailcom.NewFileSessionStore(filepath.Join(dataDir, "mailcom-session"))
		saved, err := store.Load("cliuser@mail.com")
		if err != nil || saved == nil || saved.RefreshToken != "ec-rt" {
			t.Fatalf("unexpected saved session: %+v %v", saved, err)
		}
	})

	t.Run("SetupOutlook-loads-env-and-saves", func(t *testing.T) {
		dataDir := t.TempDir()
		t.Setenv("DATA_DIR", dataDir)
		unsetEnvForTest(t, "OUTLOOK_CLIENT_ID")
		if err := os.WriteFile(filepath.Join(dataDir, ".env"), []byte("OUTLOOK_CLIENT_ID=11111111-2222-3333-4444-555555555555\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		apiClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/consumers/oauth2/v2.0/devicecode":
				return makeResp(200, "application/json", `{"device_code":"dc-2","message":"Open https://login.microsoft.com/device","interval":1,"expires_in":60}`), nil
			case "/consumers/oauth2/v2.0/token":
				return makeResp(200, "application/json", `{"access_token":"ms-exp-at","refresh_token":"ms-exp-rt","expires_in":3600}`), nil
			default:
				t.Fatalf("unexpected request: %s", r.URL.String())
				return nil, nil
			}
		})}

		out, err := withStdio(t, "", func() error {
			return SetupOutlook(context.Background(), apiClient)
		})
		if err != nil {
			t.Fatalf("SetupOutlook: %v", err)
		}
		if !strings.Contains(out, "OK: Outlook OAuth session saved") {
			t.Fatalf("unexpected stdout: %s", out)
		}
		var saved graph.Session
		if exists, err := config.ReadJSONFile(filepath.Join(dataDir, "outlook-session.json"), &saved); err != nil || !exists || saved.RefreshToken != "ms-exp-rt" {
			t.Fatalf("unexpected saved Outlook session: exists=%v sess=%+v err=%v", exists, saved, err)
		}
	})

	t.Run("env-file-io-error-propagates", func(t *testing.T) {
		dataDir := t.TempDir()
		t.Setenv("DATA_DIR", dataDir)
		// 将 .env 建成目录触发 os.ReadFile 错误
		if err := os.Mkdir(filepath.Join(dataDir, ".env"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := SetupMailcomBrowser(context.Background(), nil, nil); err == nil || !strings.Contains(err.Error(), ".env") {
			t.Fatalf("expected .env load error from SetupMailcomBrowser, got %v", err)
		}
		if err := SetupMailcomCLI(context.Background(), nil, nil); err == nil || !strings.Contains(err.Error(), ".env") {
			t.Fatalf("expected .env load error from SetupMailcomCLI, got %v", err)
		}
		if err := SetupOutlook(context.Background(), nil); err == nil || !strings.Contains(err.Error(), ".env") {
			t.Fatalf("expected .env load error from SetupOutlook, got %v", err)
		}
	})
}
