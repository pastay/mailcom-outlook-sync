package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const DefaultDataDir = "/data"

// Version 使用 var 以便构建时通过 -ldflags "-X mailcom-outlook-sync/internal/config.Version=..." 注入。
var Version = "0.6.1"

var emailRegex = regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]+$`)

type Config struct {
	Version                  string
	DataDir                  string
	MailcomSessionDir        string
	OutlookSessionPath       string
	StatePath                string
	MailcomEmail             string
	OutlookClientID          string
	OutlookFolderName        string
	MailcomArchiveFolderName string
	SyncInterval             time.Duration
	Lookback                 time.Duration
	InitialLookback          time.Duration
	// FolderLookback 键为 "sent"|"archive"|"spam"|"trash"。
	// 仅在对应环境变量显式设为有效非负数时存在；值为 0 表示不按时间过滤。
	FolderLookback           map[string]time.Duration
	IncludeCustomFolders     bool
	TrashOnOutlookHardDelete bool
	AlertWebhookURL          string
}

func EnvOrDefault(key, fallback string) string {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return fallback
	}
	return strings.TrimSpace(v)
}

func NormalizeEmail(value string) (string, error) {
	email := strings.ToLower(strings.TrimSpace(value))
	if email == "" || len(email) > 254 || !emailRegex.MatchString(email) {
		return "", errors.New("enter a valid full email address")
	}
	return email, nil
}

func AccountHash(email string) (string, error) {
	norm, err := NormalizeEmail(email)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:])[:16], nil
}

func LoadFromEnv() (*Config, error) {
	return Load(os.LookupEnv)
}

func Load(lookup func(string) (string, bool)) (*Config, error) {
	val := func(key string) string {
		v, _ := lookup(key)
		return v
	}

	dataDir := strings.TrimSpace(val("DATA_DIR"))
	if dataDir == "" {
		dataDir = DefaultDataDir
	}

	mailcomEmail, err := NormalizeEmail(val("MAILCOM_EMAIL"))
	if err != nil {
		return nil, fmt.Errorf("MAILCOM_EMAIL: %w", err)
	}

	outlookClientID := strings.TrimSpace(val("OUTLOOK_CLIENT_ID"))
	if outlookClientID == "" || IsAllZeroClientID(outlookClientID) {
		return nil, errors.New("OUTLOOK_CLIENT_ID is required")
	}

	outlookFolderName := strings.TrimSpace(val("OUTLOOK_FOLDER_NAME"))
	if outlookFolderName == "" {
		outlookFolderName = "mailcom"
	}
	mailcomArchiveFolderName := strings.TrimSpace(val("MAILCOM_ARCHIVE_FOLDER_NAME"))
	if mailcomArchiveFolderName == "" {
		mailcomArchiveFolderName = "Archive"
	}

	syncInterval := parseDurationSecMinDefault(val("SYNC_INTERVAL_SEC"), 15, 10)
	lookback := parseDurationSecMinDefault(val("LOOKBACK_SEC"), 120, 30)
	initialLookback := parseInitialLookback(val("INITIAL_LOOKBACK_HOURS"), 24)

	folderLookback := make(map[string]time.Duration)
	for kind, envKey := range map[string]string{
		"sent":    "SENT_LOOKBACK_DAYS",
		"archive": "ARCHIVE_LOOKBACK_DAYS",
		"spam":    "SPAM_LOOKBACK_DAYS",
		"trash":   "TRASH_LOOKBACK_DAYS",
	} {
		if d, ok := parseOptionalDays(val(envKey)); ok {
			folderLookback[kind] = d
		}
	}

	alertWebhookURL := strings.TrimSpace(val("ALERT_WEBHOOK_URL"))
	if alertWebhookURL != "" {
		if !strings.HasPrefix(alertWebhookURL, "https://") && !strings.HasPrefix(alertWebhookURL, "http://") {
			return nil, errors.New("ALERT_WEBHOOK_URL must start with http:// or https://")
		}
		parsed, err := url.Parse(alertWebhookURL)
		if err != nil || parsed.Host == "" {
			return nil, errors.New("ALERT_WEBHOOK_URL is not a valid URL")
		}
	}

	return &Config{
		Version:                  Version,
		DataDir:                  dataDir,
		MailcomSessionDir:        filepath.Join(dataDir, "mailcom-session"),
		OutlookSessionPath:       filepath.Join(dataDir, "outlook-session.json"),
		StatePath:                filepath.Join(dataDir, "state.json"),
		MailcomEmail:             mailcomEmail,
		OutlookClientID:          outlookClientID,
		OutlookFolderName:        outlookFolderName,
		MailcomArchiveFolderName: mailcomArchiveFolderName,
		SyncInterval:             syncInterval,
		Lookback:                 lookback,
		InitialLookback:          initialLookback,
		FolderLookback:           folderLookback,
		IncludeCustomFolders:     val("INCLUDE_CUSTOM_FOLDERS") == "1",
		TrashOnOutlookHardDelete: val("TRASH_ON_OUTLOOK_HARD_DELETE") != "0",
		AlertWebhookURL:          alertWebhookURL,
	}, nil
}

// IsAllZeroClientID 检查 Client ID 去除连字符后是否为空或全为 '0'（占位模板值）。
func IsAllZeroClientID(id string) bool {
	stripped := strings.ReplaceAll(id, "-", "")
	if stripped == "" {
		return true
	}
	for i := 0; i < len(stripped); i++ {
		if stripped[i] != '0' {
			return false
		}
	}
	return true
}

func parseDurationSecMinDefault(raw string, defaultSec, minSec float64) time.Duration {
	trimmed := strings.TrimSpace(raw)
	sec := defaultSec
	if trimmed != "" {
		if n, err := strconv.ParseFloat(trimmed, 64); err == nil && !math.IsNaN(n) && !math.IsInf(n, 0) && n != 0 {
			sec = n
		}
	}
	if sec < minSec {
		sec = minSec
	}
	return time.Duration(sec * float64(time.Second))
}

func parseInitialLookback(raw string, defaultHours float64) time.Duration {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Duration(defaultHours * float64(time.Hour))
	}
	n, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return time.Duration(defaultHours * float64(time.Hour))
	}
	if n <= 0 {
		return 0
	}
	return time.Duration(n * float64(time.Hour))
}

func parseOptionalDays(raw string) (time.Duration, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, false
	}
	days, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || math.IsNaN(days) || math.IsInf(days, 0) || days < 0 {
		return 0, false
	}
	return time.Duration(days * float64(24*time.Hour)), true
}
