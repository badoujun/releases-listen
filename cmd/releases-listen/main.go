// Command releases-listen watches GitHub releases and downloads selected
// amd64 assets.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"releases-listen/internal/auth"
	"releases-listen/internal/download"
	"releases-listen/internal/scheduler"
	"releases-listen/internal/service"
	"releases-listen/internal/store"
	"releases-listen/internal/web"
)

const version = "0.1.0"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return serveCmd(nil)
	}
	switch args[0] {
	case "serve":
		return serveCmd(args[1:])
	case "check":
		return checkCmd(args[1:])
	case "version", "-v", "--version":
		fmt.Println(version)
		return nil
	case "help", "-h", "--help":
		usage()
		return nil
	default:
		return fmt.Errorf("未知命令 %q，可用：serve、check、version", args[0])
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, `releases-listen %s

用法:
  releases-listen serve [--listen 127.0.0.1:8787] [--data-dir DIR]
  releases-listen check [--data-dir DIR] [--repo owner/repo]
  releases-listen version

serve 启动 Web UI 和内置调度器；check 执行一次检查并等待下载完成，
适合交给 cron / systemd timer。
`, version)
}

func defaultDataDir() string {
	if v := os.Getenv("XDG_DATA_HOME"); v != "" {
		return filepath.Join(v, "releases-listen")
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".local", "share", "releases-listen")
	}
	return "releases-listen-data"
}

func newLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

func serveCmd(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	listen := fs.String("listen", "127.0.0.1:8787", "Web UI 监听地址")
	dataDir := fs.String("data-dir", defaultDataDir(), "数据目录（SQLite）")
	if err := fs.Parse(args); err != nil {
		return err
	}

	logger := newLogger()
	slog.SetDefault(logger)

	st, err := store.Open(*dataDir)
	if err != nil {
		return err
	}
	defer st.Close()

	authMgr := auth.New(st, *dataDir)
	password, generated, err := authMgr.EnsurePassword()
	if err != nil {
		return fmt.Errorf("初始化登录密码: %w", err)
	}
	if generated {
		fmt.Fprintf(os.Stderr, "\n========================================\n首次运行，已生成访问密码：\n    %s\n已保存到 %s（权限 600）\n========================================\n\n",
			password, authMgr.PasswordPath())
	} else {
		if _, statErr := os.Stat(authMgr.PasswordPath()); statErr != nil {
			logger.Warn("访问密码文件不存在；如忘记密码，可删除数据库后重新生成", "file", authMgr.PasswordPath())
		} else {
			logger.Info("访问密码已加载", "file", authMgr.PasswordPath())
		}
	}

	settings, err := st.LoadSettings()
	if err != nil {
		return fmt.Errorf("读取设置: %w", err)
	}
	mgr := download.New(st, download.WithLogger(logger))
	if err := mgr.Start(settings.Concurrency); err != nil {
		return err
	}
	defer mgr.Stop()

	svc := service.New(st, mgr)
	webServer, err := web.New(st, svc, mgr, authMgr, logger)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go scheduler.New(st, svc, logger).Run(ctx)

	if host, _, splitErr := net.SplitHostPort(*listen); splitErr == nil {
		if host != "127.0.0.1" && host != "localhost" && host != "::1" && host != "" {
			logger.Warn("Web UI 监听在非本机地址，登录密码是唯一认证", "listen", *listen)
		}
	}

	httpServer := &http.Server{
		Addr:              *listen,
		Handler:           webServer.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- httpServer.ListenAndServe()
	}()
	logger.Info("releases-listen 已启动", "listen", *listen, "data_dir", *dataDir, "download_dir", settings.DownloadDir)

	select {
	case <-ctx.Done():
		logger.Info("正在退出")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			return err
		}
		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func checkCmd(args []string) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	dataDir := fs.String("data-dir", defaultDataDir(), "数据目录（SQLite）")
	repoRef := fs.String("repo", "", "只检查指定仓库（owner/repo）")
	if err := fs.Parse(args); err != nil {
		return err
	}

	logger := newLogger()
	slog.SetDefault(logger)

	st, err := store.Open(*dataDir)
	if err != nil {
		return err
	}
	defer st.Close()

	settings, err := st.LoadSettings()
	if err != nil {
		return err
	}
	mgr := download.New(st, download.WithLogger(logger))
	if err := mgr.Start(settings.Concurrency); err != nil {
		return err
	}
	defer mgr.Stop()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	svc := service.New(st, mgr)

	var results []service.Result
	if *repoRef != "" {
		owner, name, err := store.ParseRepoRef(*repoRef)
		if err != nil {
			return err
		}
		repos, err := st.Repos()
		if err != nil {
			return err
		}
		found := false
		for _, repo := range repos {
			if repo.Owner == owner && repo.Name == name {
				results = []service.Result{svc.CheckRepo(ctx, repo.ID)}
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("仓库 %s/%s 不在监控列表中", owner, name)
		}
	} else {
		results = svc.CheckAll(ctx)
	}

	mgr.WaitIdleContext(ctx)

	for _, res := range results {
		label := res.Label()
		if label == "/" {
			label = "-"
		}
		msg := res.Message
		if res.Queued > 0 {
			msg = fmt.Sprintf("新排队 %d 个下载", res.Queued)
			if res.Message != "" {
				msg += "；" + res.Message
			}
		}
		fmt.Printf("%-44s %-8s %s\n", label, res.Status, msg)
	}
	if sum, err := st.Summary(); err == nil {
		fmt.Printf("队列 %d · 下载中 %d · 待下载 %d · 失败 %d · 已完成 %d\n",
			sum.Queued, sum.Downloading, sum.Available, sum.Failed, sum.Done)
	}
	return nil
}
