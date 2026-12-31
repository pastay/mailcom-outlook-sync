package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"mailcom-outlook-sync/internal/cli"
	"mailcom-outlook-sync/internal/config"
	"mailcom-outlook-sync/internal/netx"
	"mailcom-outlook-sync/internal/syncer"
)

func main() {
	// 确保所有新创建的会话/状态文件默认仅属主可读写（等价 process.umask(0o077)）
	syscall.Umask(0o077)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := dispatch(ctx, stop, os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		os.Exit(1)
	}
}

func dispatch(ctx context.Context, stop context.CancelFunc, args []string) error {
	// 默认无参数直接进入 run，便于 Docker CMD ["run"] 与裸启动
	if len(args) == 0 {
		args = []string{"run"}
	}

	// 全局统一初始化纯 IPv4 缓存 HTTP 客户端（auth 客户端单独关闭自动重定向）
	dnsCache := netx.NewIPv4Cache(netx.DefaultTTL)
	apiClient := netx.NewHTTPClient(dnsCache, netx.HTTPClientOptions{
		FollowRedirects: true,
	})
	authClient := netx.NewHTTPClient(dnsCache, netx.HTTPClientOptions{
		FollowRedirects: false, // 供 mailcom auth 手动逐跳校验 *.mail.com HTTPS
	})

	switch args[0] {
	case "run":
		dataDir := config.EnvOrDefault("DATA_DIR", config.DefaultDataDir)
		loaded, err := config.LoadOptionalEnvFile(dataDir)
		if err != nil {
			return err
		}
		cfg, err := config.LoadFromEnv()
		if err != nil {
			return err
		}
		logger := config.NewJSONLogger(cfg.Version)
		if loaded {
			logger.Info("env-file-loaded", "path", dataDir+"/.env")
		}
		return syncer.Run(ctx, cfg, logger, apiClient)

	case "setup":
		if len(args) < 2 {
			return fmt.Errorf("usage: mailcom-sync setup <mailcom [browser|cli]|outlook>")
		}
		switch args[1] {
		case "mailcom":
			// 交互式 stdin / TTY 密码输入前恢复默认 SIGINT，避免 Ctrl+C 被阻塞吞掉
			stop()
			mode := "browser"
			if len(args) >= 3 {
				mode = args[2]
			}
			switch mode {
			case "browser":
				return cli.SetupMailcomBrowser(ctx, authClient, apiClient)
			case "cli":
				return cli.SetupMailcomCLI(ctx, authClient, apiClient)
			default:
				return fmt.Errorf("unknown mailcom setup mode %q (expected browser or cli)", mode)
			}
		case "outlook":
			return cli.SetupOutlook(ctx, apiClient)
		default:
			return fmt.Errorf("unknown setup target %q (expected mailcom or outlook)", args[1])
		}

	case "version", "-v", "--version":
		fmt.Printf("mailcom-outlook-sync %s\n", config.Version)
		return nil

	default:
		return fmt.Errorf("unknown command %q (expected run, setup, or version)", args[0])
	}
}
