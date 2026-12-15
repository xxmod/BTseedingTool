package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"btseeder/internal/auth"
	"btseeder/internal/engine"
	"btseeder/internal/rss"
	"btseeder/internal/store"
	"btseeder/internal/tracker"
	"btseeder/internal/web"
)

func main() {
	defaultData := envOr("BT_DATA_DIR", "./data")
	defaultListen := os.Getenv("BT_LISTEN")
	defaultPassword := os.Getenv("BT_PASSWORD")
	defaultBTPort := 0
	if p, err := strconv.Atoi(os.Getenv("BT_PORT")); err == nil && p > 0 {
		defaultBTPort = p
	}

	dataDir := flag.String("data", defaultData, "数据持久化目录（配置、状态与下载文件）")
	listenAddr := flag.String("listen", defaultListen, "Web 管理端监听地址（例如 :8080，留空使用配置文件）")
	btPort := flag.Int("bt-port", defaultBTPort, "BitTorrent 监听端口（例如 51413，0 表示使用配置文件）")
	password := flag.String("password", defaultPassword, "设置/重置 Web 管理端登录密码（也可通过环境变量 BT_PASSWORD 指定）")
	flag.Parse()

	st, err := store.Open(*dataDir)
	if err != nil {
		slog.Error("打开数据目录失败", "dir", *dataDir, "err", err)
		os.Exit(1)
	}

	// Apply CLI/env overrides to listen address / BT port if provided.
	cfg := st.Config()
	changed := false
	if *listenAddr != "" && *listenAddr != cfg.ListenAddr {
		cfg.ListenAddr = *listenAddr
		changed = true
	}
	if *btPort > 0 && *btPort != cfg.BTListenPort {
		cfg.BTListenPort = *btPort
		changed = true
	}
	if changed {
		if err := st.SaveConfig(cfg); err != nil {
			slog.Error("保存启动参数配置失败", "err", err)
			os.Exit(1)
		}
		cfg = st.Config()
	}

	authMgr := auth.NewManager(st)
	generated, err := authMgr.EnsurePassword(*password)
	if err != nil {
		slog.Error("初始化管理密码失败", "err", err)
		os.Exit(1)
	}
	if generated != "" {
		fmt.Println("============================================================")
		fmt.Println("首次启动已自动生成 Web 管理密码（仅显示一次，请妥善保存）：")
		fmt.Printf("  密码: %s\n", generated)
		fmt.Println("登录后可在「设置 -> 修改登录密码」中随时更改。")
		fmt.Println("============================================================")
	}

	eng, err := engine.New(st)
	if err != nil {
		slog.Error("初始化 BitTorrent 引擎失败", "err", err)
		os.Exit(1)
	}

	trkMgr := tracker.NewManager(st, eng)
	trkMgr.Start()

	rssFetcher := rss.NewFetcher(st, eng)
	rssFetcher.Start()

	srv := web.NewServer(st, authMgr, eng, trkMgr, rssFetcher)

	errCh := make(chan error, 1)
	go func() {
		slog.Info("BTSeeder 启动完成",
			"web", cfg.ListenAddr,
			"bt_port", cfg.BTListenPort,
			"data_dir", st.DataDir(),
			"download_dir", cfg.DownloadDir,
		)
		if err := srv.Start(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		slog.Info("收到退出信号，正在保存状态并关闭...", "signal", sig.String())
	case err := <-errCh:
		slog.Error("Web 服务异常退出", "err", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_ = srv.Shutdown(ctx)
	rssFetcher.Stop()
	trkMgr.Stop()
	if err := eng.Close(); err != nil {
		slog.Warn("关闭 BT 引擎时存在警告", "err", err)
	}
	slog.Info("BTSeeder 已安全退出")
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
