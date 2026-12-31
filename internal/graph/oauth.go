package graph

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	OAuthBase   = "https://login.microsoftonline.com/consumers/oauth2/v2.0"
	GraphBase   = "https://graph.microsoft.com/v1.0"
	GraphScopes = "offline_access Mail.ReadWrite User.Read"

	defaultRequestTimeout = 30 * time.Second
	defaultExpiresInSec   = 3600
	defaultPollInterval   = 5 * time.Second
	minPollInterval       = 2 * time.Second
	slowDownIncrement     = 5 * time.Second
)

// Session 字段与原 outlook-session.json 字节级兼容。
type Session struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	ExpiresAt    int64  `json:"expiresAt"`
	Scope        string `json:"scope"`
	UpdatedAt    int64  `json:"updatedAt"`
}

func cloneSession(s *Session) *Session {
	if s == nil {
		return nil
	}
	cp := *s
	return &cp
}

type OAuthError struct {
	Status  int
	Code    string
	Message string
}

func (e *OAuthError) Error() string {
	return e.Message
}

type DeviceCodeResponse struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
	Message         string `json:"message"`
	Error           string `json:"error,omitempty"`
	ErrorDesc       string `json:"error_description,omitempty"`
}

type oauthTokenResponse struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	ExpiresIn        int64  `json:"expires_in"`
	Scope            string `json:"scope"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

type PollDeviceTokenOptions struct {
	ClientID    string
	DeviceCode  string
	IntervalSec int
	ExpiresIn   int
	HTTPClient  *http.Client
}

func RequestDeviceCode(ctx context.Context, clientID string, httpClient *http.Client) (*DeviceCodeResponse, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return nil, &OAuthError{Message: "OUTLOOK_CLIENT_ID is required"}
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultRequestTimeout}
	}

	form := url.Values{}
	form.Set("client_id", clientID)
	form.Set("scope", GraphScopes)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, OAuthBase+"/devicecode", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, drainLimitBytes))
	if err != nil {
		return nil, err
	}
	var body DeviceCodeResponse
	_ = json.Unmarshal(raw, &body)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 || body.DeviceCode == "" {
		detail := body.ErrorDesc
		if detail == "" {
			detail = body.Error
		}
		if detail == "" {
			detail = "unknown"
		}
		return nil, &OAuthError{
			Status:  resp.StatusCode,
			Code:    body.Error,
			Message: fmt.Sprintf("Outlook device code request failed (HTTP %d): %s", resp.StatusCode, detail),
		}
	}
	return &body, nil
}

func PollDeviceToken(ctx context.Context, opts PollDeviceTokenOptions) (*Session, error) {
	return pollDeviceToken(ctx, opts, sleepWithContext, time.Now)
}

func pollDeviceToken(
	ctx context.Context,
	opts PollDeviceTokenOptions,
	sleepFn func(context.Context, time.Duration) error,
	nowFn func() time.Time,
) (*Session, error) {
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultRequestTimeout}
	}
	expiresIn := opts.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = 900
	}
	wait := time.Duration(opts.IntervalSec) * time.Second
	if wait <= 0 {
		wait = defaultPollInterval
	}
	if wait < minPollInterval {
		wait = minPollInterval
	}

	deadline := nowFn().Add(time.Duration(expiresIn) * time.Second)
	for nowFn().Before(deadline) {
		if err := sleepFn(ctx, wait); err != nil {
			return nil, err
		}

		form := url.Values{}
		form.Set("grant_type", "urn:ietf:params:oauth:grant-type:device_code")
		form.Set("client_id", opts.ClientID)
		form.Set("device_code", opts.DeviceCode)

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, OAuthBase+"/token", strings.NewReader(form.Encode()))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		resp, err := httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, drainLimitBytes))
		_ = resp.Body.Close()
		if err != nil {
			return nil, err
		}

		var body oauthTokenResponse
		_ = json.Unmarshal(raw, &body)

		if resp.StatusCode >= 200 && resp.StatusCode < 300 && body.AccessToken != "" && body.RefreshToken != "" {
			nowMs := nowFn().UnixMilli()
			expSec := body.ExpiresIn
			if expSec <= 0 {
				expSec = defaultExpiresInSec
			}
			scope := body.Scope
			if scope == "" {
				scope = GraphScopes
			}
			return &Session{
				AccessToken:  body.AccessToken,
				RefreshToken: body.RefreshToken,
				ExpiresAt:    nowMs + expSec*1000,
				Scope:        scope,
				UpdatedAt:    nowMs,
			}, nil
		}

		switch body.Error {
		case "authorization_pending":
			continue
		case "slow_down":
			wait += slowDownIncrement
			continue
		}

		detail := body.ErrorDescription
		if detail == "" {
			detail = body.Error
		}
		if detail == "" {
			detail = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return nil, &OAuthError{
			Status:  resp.StatusCode,
			Code:    body.Error,
			Message: fmt.Sprintf("Outlook authorization failed: %s", detail),
		}
	}

	return nil, &OAuthError{Message: "Outlook device code authorization timed out"}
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
