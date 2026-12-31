package syncer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"time"

	"mailcom-outlook-sync/internal/config"
	"mailcom-outlook-sync/internal/graph"
	"mailcom-outlook-sync/internal/mailcom"
	"mailcom-outlook-sync/internal/state"
)

const (
	minSleepInterval      = 10 * time.Second
	maxBackoffInterval    = 300 * time.Second
	folderRefreshInterval = 300 * time.Second
	alertRequestTimeout   = 10 * time.Second
)

type cycleRunner interface {
	Init(ctx context.Context) error
	RefreshMailcomFolders(ctx context.Context) error
	RunCycle(ctx context.Context) error
	SaveState() error
}

// Run 创建真实客户端并启动常驻同步循环，直至 ctx 被取消。
func Run(ctx context.Context, cfg *config.Config, logger *slog.Logger, httpClient *http.Client) error {
	if logger == nil {
		logger = config.NewJSONLogger(cfg.Version)
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}

	mcStore := mailcom.NewFileSessionStore(cfg.MailcomSessionDir)
	mc, err := mailcom.NewClient(mailcom.ClientOptions{
		Email:      cfg.MailcomEmail,
		Store:      mcStore,
		HTTPClient: httpClient,
	})
	if err != nil {
		return err
	}

	gc, err := graph.NewClient(graph.ClientOptions{
		ClientID:    cfg.OutlookClientID,
		SessionPath: cfg.OutlookSessionPath,
		HTTPClient:  httpClient,
	})
	if err != nil {
		return err
	}

	store := state.NewStore(cfg.StatePath)
	engine := NewEngine(cfg, mc, gc, store, logger)

	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	jitterFn := func() time.Duration {
		return time.Duration(rng.Intn(4000)-2000) * time.Millisecond
	}

	return runLoop(ctx, cfg, logger, engine, httpClient, time.Now, sleepWithContext, jitterFn)
}

func runLoop(
	ctx context.Context,
	cfg *config.Config,
	logger *slog.Logger,
	engine cycleRunner,
	httpClient *http.Client,
	nowFn func() time.Time,
	sleepFn func(context.Context, time.Duration) error,
	jitterFn func() time.Duration,
) error {
	if err := engine.Init(ctx); err != nil {
		return err
	}

	consecutiveFailures := 0
	alerted := false
	lastFolderRefresh := nowFn()

	for ctx.Err() == nil {
		var cycleErr error
		if cfg.IncludeCustomFolders && nowFn().Sub(lastFolderRefresh) > folderRefreshInterval {
			if err := engine.RefreshMailcomFolders(ctx); err != nil {
				cycleErr = err
			} else {
				lastFolderRefresh = nowFn()
			}
		}
		if cycleErr == nil {
			cycleErr = engine.RunCycle(ctx)
		}

		if cycleErr == nil {
			if alerted {
				SendAlert(ctx, httpClient, logger, cfg.AlertWebhookURL, "mailcom-outlook-sync 恢复", "双向同步已恢复正常。")
				alerted = false
			}
			consecutiveFailures = 0
		} else if ctx.Err() != nil {
			// 优雅退出过程中取消的在途请求不计入连续失败，也不触发误告警
			break
		} else {
			consecutiveFailures++
			status := errorStatus(cycleErr)
			attrs := []any{
				"consecutiveFailures", consecutiveFailures,
				"errorType", errorType(cycleErr),
				"status", status,
			}
			if code := errorCode(cycleErr); code != "" {
				attrs = append(attrs, "code", code)
			}
			var mcErr *mailcom.MailComError
			if errors.As(cycleErr, &mcErr) && mcErr.Reason != "" {
				attrs = append(attrs, "reason", mcErr.Reason)
			}
			logger.Error("sync-cycle-failed", attrs...)
			if (consecutiveFailures >= 3 || status == http.StatusUnauthorized || status == http.StatusForbidden) && !alerted {
				statusText := "none"
				if status > 0 {
					statusText = fmt.Sprintf("%d", status)
				}
				SendAlert(
					ctx,
					httpClient,
					logger,
					cfg.AlertWebhookURL,
					"mailcom-outlook-sync 异常",
					fmt.Sprintf("同步连续失败 %d 次（status=%s），请检查容器日志或重新授权 OAuth。", consecutiveFailures, statusText),
				)
				alerted = true
			}
		}

		wait := calcBackoff(cfg.SyncInterval, consecutiveFailures, jitterFn())
		if err := sleepFn(ctx, wait); err != nil {
			break
		}
	}

	if err := engine.SaveState(); err != nil {
		logger.Error("shutdown-state-save-failed", "errorType", errorType(err))
	}
	logger.Info("shutdown-complete")
	return nil
}

// calcBackoff 对齐 src/index.mjs：base * 2^min(failures, 4)，上限 300s，加抖动后下限 10s。
func calcBackoff(base time.Duration, consecutiveFailures int, jitter time.Duration) time.Duration {
	if base <= 0 {
		base = 15 * time.Second
	}
	backoff := base
	if consecutiveFailures > 0 {
		shift := consecutiveFailures
		if shift > 4 {
			shift = 4
		}
		backoff = base * time.Duration(1<<shift)
		if backoff <= 0 || backoff > maxBackoffInterval {
			backoff = maxBackoffInterval
		}
	}
	wait := backoff + jitter
	if wait < minSleepInterval {
		return minSleepInterval
	}
	return wait
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type alertPayload struct {
	Title   string `json:"title"`
	Message string `json:"message"`
	Source  string `json:"source"`
	TS      string `json:"ts"`
}

// SendAlert 通过传入的 IPv4-only http.Client 向 ALERT_WEBHOOK_URL POST JSON。
func SendAlert(
	ctx context.Context,
	httpClient *http.Client,
	logger *slog.Logger,
	webhookURL string,
	title string,
	message string,
) {
	if webhookURL == "" {
		return
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: alertRequestTimeout}
	}

	body, err := json.Marshal(alertPayload{
		Title:   title,
		Message: message,
		Source:  "mailcom-outlook-sync",
		TS:      time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
	})
	if err != nil {
		logger.Error("alert-webhook-failed", "errorType", errorType(err))
		return
	}

	reqCtx, cancel := context.WithTimeout(ctx, alertRequestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, webhookURL, bytes.NewReader(body))
	if err != nil {
		logger.Error("alert-webhook-failed", "errorType", errorType(err))
		return
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		logger.Error("alert-webhook-failed", "errorType", errorType(err))
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		logger.Warn("alert-webhook-failed", "status", resp.StatusCode)
	}
}
