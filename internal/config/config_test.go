package config

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNormalizeEmailAndAccountHash(t *testing.T) {
	got, err := NormalizeEmail("  Leon@Mail.COM ")
	if err != nil || got != "leon@mail.com" {
		t.Fatalf("NormalizeEmail: %q %v", got, err)
	}

	h1, err := AccountHash("Leon@Mail.com")
	h2, _ := AccountHash("leon@mail.com")
	if err != nil || len(h1) != 16 || h1 != h2 {
		t.Fatalf("AccountHash: %q %q %v", h1, h2, err)
	}

	tooLong := strings.Repeat("a", 250) + "@mail.com"
	for _, bad := range []string{"", "no-at", "@mail.com", "a@b", "a b@c.com", tooLong} {
		if _, err := NormalizeEmail(bad); err == nil {
			t.Fatalf("expected error for %q", bad)
		}
	}
}

func TestLoadOptionalEnvFileSemantics(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")

	content := "\uFEFF# comment\r\n" +
		"\r\n" +
		"MOS_EXISTING=from_file\r\n" +
		"MOS_EMPTY_EXISTING=from_file\r\n" +
		"export MOS_EXPORT=exported # inline comment\r\n" +
		"export=literal_export_key\r\n" +
		"MOS_URL=https://example.com/#anchor # trailing\r\n" +
		"MOS_DUP=first\r\n" +
		"MOS_DUP=second\r\n" +
		"MOS_DOUBLE=\"line1\\nline2\\t\\\"q\\\"\\\\\"\r\n" +
		"MOS_SINGLE='raw\\nvalue'\r\n" +
		"MOS_BACKTICK=`multi\r\nline`\r\n" +
		"MOS_BLANK=\r\n" +
		"BAD-KEY=ignored\r\n" +
		"NO_EQUALS_LINE\r\n"

	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{
		"MOS_EXISTING":       "from_env",
		"MOS_EMPTY_EXISTING": "", // 已显式置空时不得被 .env 覆盖
	}
	loaded, err := LoadEnvFileWith(
		envPath,
		func(k string) (string, bool) { v, ok := env[k]; return v, ok },
		func(k, v string) error { env[k] = v; return nil },
	)
	if err != nil || !loaded {
		t.Fatalf("LoadEnvFileWith: loaded=%v err=%v", loaded, err)
	}

	expectations := map[string]string{
		"MOS_EXISTING":       "from_env",
		"MOS_EMPTY_EXISTING": "",
		"MOS_EXPORT":         "exported",
		"export":             "literal_export_key",
		"MOS_URL":            "https://example.com/#anchor",
		"MOS_DUP":            "second",
		"MOS_DOUBLE":         "line1\nline2\t\"q\"\\",
		"MOS_SINGLE":         `raw\nvalue`,
		"MOS_BACKTICK":       "multi\nline",
		"MOS_BLANK":          "",
	}
	for k, want := range expectations {
		if got, ok := env[k]; !ok || got != want {
			t.Errorf("env[%q]: got %q (ok=%v), want %q", k, got, ok, want)
		}
	}
	if _, ok := env["BAD-KEY"]; ok {
		t.Errorf("expected BAD-KEY to be ignored")
	}

	missing, err := LoadOptionalEnvFile(filepath.Join(dir, "missing"))
	if err != nil || missing {
		t.Fatalf("missing .env should return (false, nil), got (%v, %v)", missing, err)
	}
}

func TestLoadConfigDefaultsOverridesAndValidation(t *testing.T) {
	base := map[string]string{
		"MAILCOM_EMAIL":     "You@Mail.com",
		"OUTLOOK_CLIENT_ID": "12345678-1234-1234-1234-1234567890ab",
	}
	lookup := func(m map[string]string) func(string) (string, bool) {
		return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
	}

	cfg, err := Load(lookup(base))
	if err != nil {
		t.Fatalf("Load defaults: %v", err)
	}
	if cfg.DataDir != "/data" ||
		cfg.OutlookFolderName != "mailcom" ||
		cfg.MailcomArchiveFolderName != "Archive" ||
		cfg.SyncInterval != 15*time.Second ||
		cfg.Lookback != 120*time.Second ||
		cfg.InitialLookback != 24*time.Hour ||
		cfg.IncludeCustomFolders ||
		!cfg.TrashOnOutlookHardDelete ||
		len(cfg.FolderLookback) != 0 ||
		cfg.MailcomEmail != "you@mail.com" ||
		cfg.StatePath != filepath.Join("/data", "state.json") {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}

	custom := map[string]string{
		"DATA_DIR":                     "/custom/data",
		"MAILCOM_EMAIL":                "me@mail.com",
		"OUTLOOK_CLIENT_ID":            "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		"OUTLOOK_FOLDER_NAME":          "  MyMail ",
		"MAILCOM_ARCHIVE_FOLDER_NAME":  "Vault",
		"SYNC_INTERVAL_SEC":            "5",  // 钳制为 10s
		"LOOKBACK_SEC":                 "10", // 钳制为 30s
		"INITIAL_LOOKBACK_HOURS":       "0",  // 允许显式 0
		"SENT_LOOKBACK_DAYS":           "0",  // 必须存在于 map 且值为 0
		"ARCHIVE_LOOKBACK_DAYS":        "7",
		"SPAM_LOOKBACK_DAYS":           "1.5",
		"TRASH_LOOKBACK_DAYS":          "  ", // 留空则忽略
		"INCLUDE_CUSTOM_FOLDERS":       "1",
		"TRASH_ON_OUTLOOK_HARD_DELETE": "0",
		"ALERT_WEBHOOK_URL":            "https://hooks.example.com/alert",
	}
	cfg2, err := Load(lookup(custom))
	if err != nil {
		t.Fatalf("Load custom: %v", err)
	}
	if cfg2.SyncInterval != 10*time.Second ||
		cfg2.Lookback != 30*time.Second ||
		cfg2.InitialLookback != 0 ||
		!cfg2.IncludeCustomFolders ||
		cfg2.TrashOnOutlookHardDelete ||
		cfg2.OutlookFolderName != "MyMail" ||
		cfg2.MailcomArchiveFolderName != "Vault" {
		t.Fatalf("unexpected custom config: %+v", cfg2)
	}
	if v, ok := cfg2.FolderLookback["sent"]; !ok || v != 0 {
		t.Fatalf("expected sent lookback=0, got %v (ok=%v)", v, ok)
	}
	if v := cfg2.FolderLookback["archive"]; v != 7*24*time.Hour {
		t.Fatalf("unexpected archive lookback: %v", v)
	}
	if v := cfg2.FolderLookback["spam"]; v != 36*time.Hour {
		t.Fatalf("unexpected spam lookback: %v", v)
	}
	if _, ok := cfg2.FolderLookback["trash"]; ok {
		t.Fatalf("blank TRASH_LOOKBACK_DAYS should be absent")
	}

	// 校验拦截
	badCases := []map[string]string{
		{"OUTLOOK_CLIENT_ID": "12345678-1234-1234-1234-1234567890ab"},
		{"MAILCOM_EMAIL": "me@mail.com", "OUTLOOK_CLIENT_ID": "00000000-0000-0000-0000-000000000000"},
		{"MAILCOM_EMAIL": "me@mail.com", "OUTLOOK_CLIENT_ID": "12345678-1234-1234-1234-1234567890ab", "ALERT_WEBHOOK_URL": "ftp://bad"},
		{"MAILCOM_EMAIL": "me@mail.com", "OUTLOOK_CLIENT_ID": "12345678-1234-1234-1234-1234567890ab", "ALERT_WEBHOOK_URL": "https://"},
	}
	for i, tc := range badCases {
		if _, err := Load(lookup(tc)); err == nil {
			t.Errorf("case %d: expected validation error for %+v", i, tc)
		}
	}
}

func TestWriteJSONAtomicAndReadJSONFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "secure")
	path := filepath.Join(dir, "state.json")

	var dst map[string]any
	exists, err := ReadJSONFile(path, &dst)
	if err != nil || exists {
		t.Fatalf("missing file: exists=%v err=%v", exists, err)
	}

	if err := WriteJSONAtomic(path, map[string]any{"ok": true}); err != nil {
		t.Fatalf("WriteJSONAtomic: %v", err)
	}
	dInfo, _ := os.Stat(dir)
	fInfo, _ := os.Stat(path)
	if dInfo.Mode().Perm() != 0o700 || fInfo.Mode().Perm() != 0o600 {
		t.Fatalf("unexpected perms: dir=%o file=%o", dInfo.Mode().Perm(), fInfo.Mode().Perm())
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 || entries[0].Name() != "state.json" {
		t.Fatalf("unexpected files left behind: %+v", entries)
	}

	exists, err = ReadJSONFile(path, &dst)
	if err != nil || !exists || dst["ok"] != true {
		t.Fatalf("ReadJSONFile: exists=%v dst=%+v err=%v", exists, dst, err)
	}
}

func TestJSONLoggerRoutingAndFields(t *testing.T) {
	var stdout, stderr bytes.Buffer
	logger := NewJSONLoggerWithWriters("0.5.0", &stdout, &stderr)

	logger.Info("sync-initialized", slog.Group("meta", "time", "keep"))
	logger.Error("sync-cycle-failed", "status", 503)

	var infoObj, errObj map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &infoObj); err != nil {
		t.Fatalf("stdout invalid json %q: %v", stdout.String(), err)
	}
	if err := json.Unmarshal(stderr.Bytes(), &errObj); err != nil {
		t.Fatalf("stderr invalid json %q: %v", stderr.String(), err)
	}

	if infoObj["level"] != "info" || infoObj["event"] != "sync-initialized" || infoObj["version"] != "0.5.0" || infoObj["ts"] == "" {
		t.Fatalf("unexpected info log: %+v", infoObj)
	}
	meta := infoObj["meta"].(map[string]any)
	if meta["time"] != "keep" {
		t.Fatalf("nested attr named 'time' should not be renamed: %+v", meta)
	}
	if errObj["level"] != "error" || errObj["event"] != "sync-cycle-failed" || errObj["status"].(float64) != 503 {
		t.Fatalf("unexpected error log: %+v", errObj)
	}
}
