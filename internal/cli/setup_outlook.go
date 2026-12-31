package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"mailcom-outlook-sync/internal/config"
	"mailcom-outlook-sync/internal/graph"
)

func SetupOutlook(ctx context.Context, apiClient *http.Client) error {
	dataDir := config.EnvOrDefault("DATA_DIR", config.DefaultDataDir)
	if _, err := config.LoadOptionalEnvFile(dataDir); err != nil {
		return fmt.Errorf("load %s/.env: %w", dataDir, err)
	}
	return setupOutlook(ctx, dataDir, os.Getenv("OUTLOOK_CLIENT_ID"), os.Stdout, apiClient)
}

func setupOutlook(
	ctx context.Context,
	dataDir string,
	clientID string,
	out io.Writer,
	apiClient *http.Client,
) error {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" || config.IsAllZeroClientID(clientID) {
		return errors.New("set OUTLOOK_CLIENT_ID in environment before running setup outlook")
	}

	sessionPath := filepath.Join(dataDir, "outlook-session.json")
	dc, err := graph.RequestDeviceCode(ctx, clientID, apiClient)
	if err != nil {
		return err
	}

	fmt.Fprintln(out)
	fmt.Fprintln(out, "============================================================")
	fmt.Fprintln(out, dc.Message)
	fmt.Fprintln(out, "============================================================")
	fmt.Fprintln(out)

	session, err := graph.PollDeviceToken(ctx, graph.PollDeviceTokenOptions{
		ClientID:    clientID,
		DeviceCode:  dc.DeviceCode,
		IntervalSec: dc.Interval,
		ExpiresIn:   dc.ExpiresIn,
		HTTPClient:  apiClient,
	})
	if err != nil {
		return err
	}

	if err := config.WriteJSONAtomic(sessionPath, session); err != nil {
		return err
	}
	fmt.Fprintf(out, "OK: Outlook OAuth session saved to %s (0600).\n", sessionPath)
	return nil
}
