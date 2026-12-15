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
	"strings"
	"syscall"
	"time"

	"btseeder/internal/auth"
	"btseeder/internal/config"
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
	defaultAPIKey := os.Getenv("BT_API_KEY")
	defaultAPIMode := envBool("BT_API_MODE")
	defaultTLS := envBool("BT_TLS")
	defaultTLSSelfSigned := envBool("BT_TLS_SELF_SIGNED")
	defaultTLSCert := os.Getenv("BT_TLS_CERT")
	defaultTLSKey := os.Getenv("BT_TLS_KEY")
	defaultTLSHosts := os.Getenv("BT_TLS_HOSTS")
	defaultTRMode := os.Getenv("BT_TR_MODE")
	defaultTRBin := os.Getenv("BT_TR_BIN")
	defaultTRRPC := os.Getenv("BT_TR_RPC")
	defaultTRUser := os.Getenv("BT_TR_USER")
	defaultTRPass := os.Getenv("BT_TR_PASS")
	defaultTRRPCPort := 0
	if p, err := strconv.Atoi(os.Getenv("BT_TR_RPC_PORT")); err == nil && p > 0 {
		defaultTRRPCPort = p
	}
	defaultBTPort := 0
	if p, err := strconv.Atoi(os.Getenv("BT_PORT")); err == nil && p > 0 {
		defaultBTPort = p
	}

	dataDir := flag.String("data", defaultData, "数据持久化目录（配置、状态与下载文件）")
	listenAddr := flag.String("listen", defaultListen, "监听地址（例如 :8080，留空使用配置文件）")
	btPort := flag.Int("bt-port", defaultBTPort, "BitTorrent 监听端口（例如 51413，0 表示使用配置文件）")
	trMode := flag.String("tr-mode", defaultTRMode, "Transmission 运行模式：managed(自动托管本机) 或 external(外接已有 RPC)")
	trBin := flag.String("tr-bin", defaultTRBin, "托管模式下 transmission-daemon 可执行文件路径")
	trRPC := flag.String("tr-rpc", defaultTRRPC, "外接模式下 Transmission RPC 地址（例如 http://127.0.0.1:9091/transmission/rpc）")
	trUser := flag.String("tr-user", defaultTRUser, "外接模式下 Transmission RPC 用户名")
	trPass := flag.String("tr-pass", defaultTRPass, "外接模式下 Transmission RPC 密码（环境变量 BT_TR_PASS）")
	trRPCPort := flag.Int("tr-rpc-port", defaultTRRPCPort, "托管模式下本地 RPC 监听端口（0 为自动分配空闲端口）")
	password := flag.String("password", defaultPassword, "设置/重置 Web 管理端登录密码（环境变量 BT_PASSWORD）")
	apiMode := flag.Bool("api-mode", defaultAPIMode, "仅以 API 模式运行：关闭本地 Web 控制台并自动生成 API 密钥（环境变量 BT_API_MODE）")
	apiKey := flag.String("api-key", defaultAPIKey, "设置/重置 API 密钥（环境变量 BT_API_KEY）")
	tlsEnable := flag.Bool("tls", defaultTLS, "启用 HTTPS（未指定自定义证书时自动生成 100 年自签名证书，环境变量 BT_TLS）")
	tlsSelfSigned := flag.Bool("tls-self-signed", defaultTLSSelfSigned, "启用 HTTPS 并自动配置 100 年自签名证书（环境变量 BT_TLS_SELF_SIGNED）")
	tlsCert := flag.String("tls-cert", defaultTLSCert, "自定义 HTTPS 证书 PEM 路径（环境变量 BT_TLS_CERT）")
	tlsKey := flag.String("tls-key", defaultTLSKey, "自定义 HTTPS 私钥 PEM 路径（环境变量 BT_TLS_KEY）")
	tlsHosts := flag.String("tls-hosts", defaultTLSHosts, "100 年自签名证书额外 SAN 域名/IP，逗号分隔（环境变量 BT_TLS_HOSTS）")
	flag.Parse()

	st, err := store.Open(*dataDir)
	if err != nil {
		slog.Error("打开数据目录失败", "dir", *dataDir, "err", err)
		os.Exit(1)
	}

	// Apply CLI/env overrides to listen address / BT port / TLS settings if provided.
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
	if strings.TrimSpace(*trBin) != "" && strings.TrimSpace(*trBin) != cfg.TransmissionBinary {
		cfg.TransmissionBinary = strings.TrimSpace(*trBin)
		changed = true
	}
	if *trRPCPort > 0 && *trRPCPort != cfg.TransmissionRPCPort {
		cfg.TransmissionRPCPort = *trRPCPort
		changed = true
	}
	if strings.TrimSpace(*trRPC) != "" {
		cfg.TransmissionRPCURL = strings.TrimSpace(*trRPC)
		if strings.TrimSpace(*trMode) == "" {
			cfg.TransmissionMode = config.TransmissionModeExternal
		}
		changed = true
	}
	if strings.TrimSpace(*trMode) != "" {
		cfg.TransmissionMode = strings.ToLower(strings.TrimSpace(*trMode))
		changed = true
	}
	if strings.TrimSpace(*trUser) != "" {
		cfg.TransmissionUsername = strings.TrimSpace(*trUser)
		changed = true
	}
	if *trPass != "" {
		cfg.TransmissionPassword = *trPass
		changed = true
	}
	if strings.TrimSpace(*tlsHosts) != "" {
		var hosts []string
		for _, h := range strings.Split(*tlsHosts, ",") {
			if h = strings.TrimSpace(h); h != "" {
				hosts = append(hosts, h)
			}
		}
		cfg.TLSHosts = hosts
		changed = true
	}
	if strings.TrimSpace(*tlsCert) != "" || strings.TrimSpace(*tlsKey) != "" {
		cfg.TLSEnabled = true
		cfg.TLSAutoSelfSigned = false
		cfg.TLSCertFile = strings.TrimSpace(*tlsCert)
		cfg.TLSKeyFile = strings.TrimSpace(*tlsKey)
		changed = true
	} else if *tlsSelfSigned {
		cfg.TLSEnabled = true
		cfg.TLSAutoSelfSigned = true
		changed = true
	} else if *tlsEnable {
		cfg.TLSEnabled = true
		if cfg.TLSCertFile == "" && cfg.TLSKeyFile == "" {
			cfg.TLSAutoSelfSigned = true
		}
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
	if *apiMode {
		generatedKey, err := authMgr.EnsureAPIKey(*apiKey)
		if err != nil {
			slog.Error("初始化 API 密钥失败", "err", err)
			os.Exit(1)
		}
		if generatedKey != "" {
			fmt.Println("============================================================")
			fmt.Println("已启用 --api-mode，首次启动自动生成 API 密钥（仅显示一次）：")
			fmt.Printf("  API 密钥: %s\n", generatedKey)
			fmt.Printf("  监听地址: %s\n", cfg.ListenAddr)
			fmt.Println("请将该密钥和服务器地址端口填入 BTSeeder Windows 管理端。")
			fmt.Println("============================================================")
		}
	} else {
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
		// Optional: also allow setting an API key in standard mode if explicitly provided.
		if strings.TrimSpace(*apiKey) != "" {
			if _, err := authMgr.EnsureAPIKey(*apiKey); err != nil {
				slog.Error("初始化 API 密钥失败", "err", err)
				os.Exit(1)
			}
		}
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

	srv := web.NewServerWithOptions(st, authMgr, eng, trkMgr, rssFetcher, web.ServerOptions{
		APIMode: *apiMode,
	})

	certInfo, err := srv.PrepareTLS()
	if err != nil {
		slog.Error("初始化 HTTPS 证书失败", "err", err)
		os.Exit(1)
	}
	if certInfo != nil {
		certKind := "自定义证书"
		if certInfo.SelfSigned {
			certKind = "100年自签名证书"
		}
		slog.Info("HTTPS 已启用",
			"type", certKind,
			"generated", certInfo.Generated,
			"cert", certInfo.CertPath,
			"expires", certInfo.NotAfter.Format("2006-01-02"),
			"sha256", certInfo.Fingerprint,
		)
	}

	errCh := make(chan error, 1)
	go func() {
		mode := "web"
		if *apiMode {
			mode = "api"
		}
		scheme := "http"
		if certInfo != nil {
			scheme = "https"
		}
		slog.Info("BTSeeder 启动完成",
			"mode", mode,
			"scheme", scheme,
			"listen", cfg.ListenAddr,
			"bt_port", cfg.BTListenPort,
			"transmission_mode", cfg.TransmissionMode,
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

func envBool(key string) bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(key)))
	return v == "1" || v == "true" || v == "yes" || v == "on"
}
