package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/term"

	"mailcom-outlook-sync/internal/config"
	"mailcom-outlook-sync/internal/mailcom"
)

type secretReader func(label string) (string, error)

var defaultSecretReader = readTerminalSecret

func SetupMailcomBrowser(ctx context.Context, authClient, apiClient *http.Client) error {
	_ = authClient
	dataDir := config.EnvOrDefault("DATA_DIR", config.DefaultDataDir)
	if _, err := config.LoadOptionalEnvFile(dataDir); err != nil {
		return fmt.Errorf("load %s/.env: %w", dataDir, err)
	}
	return setupMailcomBrowser(ctx, dataDir, os.Getenv("MAILCOM_EMAIL"), os.Stdin, os.Stdout, apiClient)
}

func setupMailcomBrowser(
	ctx context.Context,
	dataDir string,
	envEmail string,
	in io.Reader,
	out io.Writer,
	apiClient *http.Client,
) error {
	reader := bufio.NewReader(in)
	emailInput := strings.TrimSpace(envEmail)
	if emailInput == "" {
		var err error
		emailInput, err = promptLine(reader, out, "mail.com email: ")
		if err != nil {
			return err
		}
	}
	email, err := config.NormalizeEmail(emailInput)
	if err != nil {
		return err
	}

	req, err := mailcom.BuildAndroidAuthorizeRequest(email)
	if err != nil {
		return err
	}

	fmt.Fprintln(out)
	fmt.Fprintln(out, "============================================================")
	fmt.Fprintln(out, "1) In your browser (Incognito recommended), open DevTools (F12)")
	fmt.Fprintln(out, `   -> Network tab -> check "Preserve log".`)
	fmt.Fprintln(out, "2) Open this URL and sign in with your password manager / 2FA:")
	fmt.Fprintf(out, "\n%s\n\n", req.AuthorizeURL)
	fmt.Fprintln(out, "3) After login finishes, copy the redirect URL starting with:")
	fmt.Fprintln(out, "   com.mail.androidmail.redirect://authorization_code_grant?code=...")
	fmt.Fprintln(out, "   (from the failed redirect entry or the authcode Location header)")
	fmt.Fprintln(out, "============================================================")
	fmt.Fprintln(out)

	pasted, err := promptLine(reader, out, "Paste callback URL (or raw code value): ")
	if err != nil {
		return err
	}
	code, err := mailcom.ExtractAuthCode(pasted, req.State)
	if err != nil {
		return err
	}

	fmt.Fprintln(out, "Exchanging authorization code for OAuth tokens...")
	token, err := mailcom.ExchangeAndroidAuthCode(ctx, code, req.Verifier, apiClient)
	if err != nil {
		return err
	}

	sessionDir := filepath.Join(dataDir, "mailcom-session")
	if err := mailcom.SaveMailcomTokenSession(ctx, email, token, sessionDir, apiClient); err != nil {
		return err
	}
	fmt.Fprintf(out, "OK: mail.com OAuth session saved under %s (0700/0600).\n", sessionDir)
	return nil
}

func SetupMailcomCLI(ctx context.Context, authClient, apiClient *http.Client) error {
	dataDir := config.EnvOrDefault("DATA_DIR", config.DefaultDataDir)
	if _, err := config.LoadOptionalEnvFile(dataDir); err != nil {
		return fmt.Errorf("load %s/.env: %w", dataDir, err)
	}
	return setupMailcomCLI(
		ctx,
		dataDir,
		os.Getenv("MAILCOM_EMAIL"),
		os.Stdin,
		os.Stdout,
		defaultSecretReader(os.Stdout),
		authClient,
		apiClient,
	)
}

func setupMailcomCLI(
	ctx context.Context,
	dataDir string,
	envEmail string,
	in io.Reader,
	out io.Writer,
	readSecret secretReader,
	authClient *http.Client,
	apiClient *http.Client,
) error {
	reader := bufio.NewReader(in)
	emailInput := strings.TrimSpace(envEmail)
	if emailInput == "" {
		var err error
		emailInput, err = promptLine(reader, out, "mail.com email: ")
		if err != nil {
			return err
		}
	}
	email, err := config.NormalizeEmail(emailInput)
	if err != nil {
		return err
	}

	password, err := readSecret("mail.com login password (never stored): ")
	if err != nil {
		return err
	}

	fmt.Fprintln(out, "Requesting mail.com OAuth session (2FA code may be requested)...")
	token, err := mailcom.ObtainAndroidTokens(ctx, mailcom.AndroidLoginOptions{
		Email:    email,
		Password: password,
		ReadCode: func(context.Context) (string, error) {
			return readSecret("Six-digit two-factor code: ")
		},
		HTTPClient: authClient,
	})
	if err != nil {
		return err
	}

	sessionDir := filepath.Join(dataDir, "mailcom-session")
	if err := mailcom.SaveMailcomTokenSession(ctx, email, token, sessionDir, apiClient); err != nil {
		return err
	}
	fmt.Fprintf(out, "OK: mail.com OAuth session saved under %s (0700/0600).\n", sessionDir)
	return nil
}

func promptLine(reader *bufio.Reader, out io.Writer, label string) (string, error) {
	if _, err := fmt.Fprint(out, label); err != nil {
		return "", err
	}
	line, err := reader.ReadString('\n')
	if err != nil && !(errors.Is(err, io.EOF) && strings.TrimSpace(line) != "") {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

// readTerminalSecret 使用 golang.org/x/term 原生关闭回显，避免 scratch 镜像依赖 stty。
func readTerminalSecret(out io.Writer) secretReader {
	return func(label string) (string, error) {
		fd := int(os.Stdin.Fd())
		if !term.IsTerminal(fd) {
			return "", errors.New("interactive terminal is required for credentials")
		}
		if _, err := fmt.Fprint(out, label); err != nil {
			return "", err
		}
		raw, err := term.ReadPassword(fd)
		_, _ = fmt.Fprintln(out)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(raw)), nil
	}
}
