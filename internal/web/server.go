package web

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"btseeder/internal/auth"
	"btseeder/internal/config"
	"btseeder/internal/engine"
	"btseeder/internal/rss"
	"btseeder/internal/store"
	"btseeder/internal/tlsutil"
	"btseeder/internal/tracker"
	"btseeder/internal/web/static"
)

// ServerOptions controls optional server behaviors such as API-only mode.
type ServerOptions struct {
	APIMode bool
}

// Server serves the embedded Web UI (unless APIMode is enabled) and authenticated JSON API.
type Server struct {
	store     *store.Store
	auth      *auth.Manager
	engine    *engine.Engine
	tracker   *tracker.Manager
	rss       *rss.Fetcher
	apiMode   bool
	httpSrv   *http.Server
	tlsMu     sync.RWMutex
	tlsActive bool
	certInfo  *tlsutil.CertInfo
}

func NewServer(st *store.Store, authMgr *auth.Manager, eng *engine.Engine, trk *tracker.Manager, rssFetcher *rss.Fetcher) *Server {
	return NewServerWithOptions(st, authMgr, eng, trk, rssFetcher, ServerOptions{})
}

func NewServerWithOptions(st *store.Store, authMgr *auth.Manager, eng *engine.Engine, trk *tracker.Manager, rssFetcher *rss.Fetcher, opts ServerOptions) *Server {
	s := &Server{
		store:   st,
		auth:    authMgr,
		engine:  eng,
		tracker: trk,
		rss:     rssFetcher,
		apiMode: opts.APIMode,
	}

	mux := http.NewServeMux()
	// Health / node verification endpoint (authenticated)
	mux.HandleFunc("GET /api/ping", s.requireAuth(s.handlePing))

	// Auth endpoints (password login disabled in --api-mode)
	if !opts.APIMode {
		mux.HandleFunc("GET /api/auth/status", s.handleAuthStatus)
		mux.HandleFunc("POST /api/auth/login", s.handleLogin)
		mux.HandleFunc("POST /api/auth/logout", s.handleLogout)
		mux.HandleFunc("POST /api/auth/password", s.requireAuth(s.handleChangePassword))
	} else {
		disabled := func(w http.ResponseWriter, r *http.Request) {
			writeError(w, http.StatusForbidden, "当前节点运行在 --api-mode，仅支持 API 密钥访问")
		}
		mux.HandleFunc("/api/auth/", disabled)
	}

	// Telemetry endpoints
	mux.HandleFunc("GET /api/overview", s.requireAuth(s.handleOverview))
	mux.HandleFunc("GET /api/torrents", s.requireAuth(s.handleTorrents))
	mux.HandleFunc("GET /api/peers", s.requireAuth(s.handlePeers))

	// Torrent control
	mux.HandleFunc("POST /api/torrents/add", s.requireAuth(s.handleAddTorrent))
	mux.HandleFunc("POST /api/torrents/batch-delete", s.requireAuth(s.handleBatchDeleteTorrents))
	mux.HandleFunc("POST /api/torrents/{hash}/pause", s.requireAuth(s.handlePauseTorrent))
	mux.HandleFunc("POST /api/torrents/{hash}/resume", s.requireAuth(s.handleResumeTorrent))
	mux.HandleFunc("DELETE /api/torrents/{hash}", s.requireAuth(s.handleDeleteTorrent))

	// Configuration & manual triggers
	mux.HandleFunc("GET /api/config", s.requireAuth(s.handleGetConfig))
	mux.HandleFunc("PUT /api/config", s.requireAuth(s.handlePutConfig))
	mux.HandleFunc("GET /api/trackers", s.requireAuth(s.handleGetTrackers))
	mux.HandleFunc("POST /api/trackers/sync", s.requireAuth(s.handleSyncTrackers))
	mux.HandleFunc("POST /api/rss/sync", s.requireAuth(s.handleSyncRSS))
	mux.HandleFunc("POST /api/monthly/reset", s.requireAuth(s.handleResetMonthly))
	mux.HandleFunc("GET /api/tls/status", s.requireAuth(s.handleTLSStatus))
	mux.HandleFunc("POST /api/tls/regenerate", s.requireAuth(s.handleTLSRegenerate))

	// Embedded static UI (disabled in --api-mode)
	if opts.APIMode {
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				writeError(w, http.StatusNotFound, "API 路由不存在")
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"service": "btseeder",
				"mode":    "api",
				"message": "Web 控制台已关闭，请通过 BTSeeder 管理端使用 API 密钥连接管理。",
			})
		})
	} else {
		fileServer := http.FileServer(http.FS(static.FS))
		mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/" || r.URL.Path == "/index.html" {
				data, err := fs.ReadFile(static.FS, "index.html")
				if err != nil {
					http.Error(w, "ui not found", http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write(data)
				return
			}
			fileServer.ServeHTTP(w, r)
		})
	}

	cfg := st.Config()
	s.httpSrv = &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           securityHeaders(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}
	return s
}

// PrepareTLS resolves or generates the configured HTTPS certificate before listening.
func (s *Server) PrepareTLS() (*tlsutil.CertInfo, error) {
	cfg := s.store.Config()
	if !cfg.TLSEnabled {
		return nil, nil
	}
	info, err := tlsutil.ResolveCert(s.store.DataDir(), cfg.TLSAutoSelfSigned, cfg.TLSCertFile, cfg.TLSKeyFile, cfg.TLSHosts)
	if err != nil {
		return nil, err
	}
	s.tlsMu.Lock()
	s.tlsActive = true
	cp := info
	s.certInfo = &cp
	s.tlsMu.Unlock()
	s.httpSrv.TLSConfig = &tls.Config{
		MinVersion: tls.VersionTLS12,
	}
	return &cp, nil
}

func (s *Server) Start() error {
	s.tlsMu.RLock()
	active := s.tlsActive
	info := s.certInfo
	s.tlsMu.RUnlock()

	if !active && s.store.Config().TLSEnabled {
		var err error
		info, err = s.PrepareTLS()
		if err != nil {
			return err
		}
		active = info != nil
	}
	if active && info != nil {
		return s.httpSrv.ListenAndServeTLS(info.CertPath, info.KeyPath)
	}
	return s.httpSrv.ListenAndServe()
}

func (s *Server) Shutdown(ctx context.Context) error {
	return s.httpSrv.Shutdown(ctx)
}

func (s *Server) Handler() http.Handler {
	return s.httpSrv.Handler
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		apiKey := auth.ExtractAPIKey(r)
		if s.apiMode {
			if err := s.auth.VerifyAPIKey(auth.ClientIP(r), apiKey); err != nil {
				code := http.StatusUnauthorized
				if errors.Is(err, auth.ErrTooManyAttempts) {
					code = http.StatusTooManyRequests
				}
				writeError(w, code, err.Error())
				return
			}
			next(w, r)
			return
		}

		// Standard web mode: allow valid session cookie, or API key if configured.
		if s.auth.IsAuthenticated(r) {
			next(w, r)
			return
		}
		if apiKey != "" {
			if err := s.auth.VerifyAPIKey(auth.ClientIP(r), apiKey); err == nil {
				next(w, r)
				return
			}
		}
		writeError(w, http.StatusUnauthorized, "未登录或会话已过期")
	}
}

func (s *Server) handlePing(w http.ResponseWriter, r *http.Request) {
	mode := "web"
	if s.apiMode {
		mode = "api"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"mode": mode,
	})
}

func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{
		"authenticated": s.auth.IsAuthenticated(r),
	})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "无效的请求体")
		return
	}
	token, err := s.auth.Login(auth.ClientIP(r), body.Password)
	if err != nil {
		code := http.StatusUnauthorized
		if errors.Is(err, auth.ErrTooManyAttempts) {
			code = http.StatusTooManyRequests
		}
		writeError(w, code, err.Error())
		return
	}
	s.auth.SetSessionCookie(w, r, token)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	s.auth.ClearSessionCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	var body struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "无效的请求体")
		return
	}
	token, err := s.auth.ChangePassword(body.CurrentPassword, body.NewPassword)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.auth.SetSessionCookie(w, r, token)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.engine.Overview())
}

func (s *Server) handleTorrents(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.engine.Torrents())
}

func (s *Server) handlePeers(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.engine.Peers())
}

func (s *Server) handleAddTorrent(w http.ResponseWriter, r *http.Request) {
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "multipart/form-data") {
		if err := r.ParseMultipartForm(12 << 20); err != nil {
			writeError(w, http.StatusBadRequest, "解析上传文件失败")
			return
		}
		file, _, err := r.FormFile("file")
		if err != nil {
			writeError(w, http.StatusBadRequest, "请选择 .torrent 文件")
			return
		}
		defer file.Close()
		raw, err := io.ReadAll(io.LimitReader(file, 10<<20))
		if err != nil {
			writeError(w, http.StatusBadRequest, "读取上传文件失败")
			return
		}
		rec, err := s.engine.AddTorrentBytes(raw, "manual", "")
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, rec)
		return
	}

	var body struct {
		Target    string `json:"target"`
		Magnet    string `json:"magnet"`
		URL       string `json:"url"`
		Cookie    string `json:"cookie"`
		UserAgent string `json:"user_agent"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "无效的请求体")
		return
	}
	target := strings.TrimSpace(body.Target)
	if target == "" {
		target = strings.TrimSpace(body.Magnet)
	}
	if target == "" {
		target = strings.TrimSpace(body.URL)
	}
	if target == "" {
		writeError(w, http.StatusBadRequest, "请提供磁力链接、InfoHash 或 .torrent 下载地址")
		return
	}

	norm, isMag := engine.NormalizeTarget(target)
	var rec *store.TorrentRecord
	var err error
	if isMag {
		rec, err = s.engine.AddMagnet(norm, "manual", "")
	} else {
		rec, err = s.engine.AddTorrentURLWithOptions(r.Context(), norm, "manual", "", engine.RequestOptions{
			Cookie:    body.Cookie,
			UserAgent: body.UserAgent,
		})
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (s *Server) handlePauseTorrent(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	if err := s.engine.PauseTorrent(hash); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleResumeTorrent(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	if err := s.engine.ResumeTorrent(hash); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleDeleteTorrent(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	delFiles := r.URL.Query().Get("delete_files") != "false"
	if err := s.engine.RemoveTorrent(hash, delFiles); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleBatchDeleteTorrents(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Hashes      []string `json:"hashes"`
		DeleteFiles *bool    `json:"delete_files"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "无效的请求体")
		return
	}
	if len(body.Hashes) == 0 {
		writeError(w, http.StatusBadRequest, "请先选择要删除的种子")
		return
	}
	delFiles := true
	if body.DeleteFiles != nil {
		delFiles = *body.DeleteFiles
	}
	removed, err := s.engine.RemoveTorrents(body.Hashes, delFiles)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"deleted": removed,
	})
}

func (s *Server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	cfg := s.store.Config()
	// Never expose stored Transmission RPC password back to clients in plain text.
	cfg.TransmissionPassword = ""
	writeJSON(w, http.StatusOK, cfg)
}

func (s *Server) handlePutConfig(w http.ResponseWriter, r *http.Request) {
	current := s.store.Config()
	var incoming config.Config
	if err := decodeJSON(r, &incoming); err != nil {
		writeError(w, http.StatusBadRequest, "配置 JSON 格式错误")
		return
	}
	// Preserve bind address / BT port / download dir / RPC password if omitted from UI payload.
	if incoming.ListenAddr == "" {
		incoming.ListenAddr = current.ListenAddr
	}
	if incoming.BTListenPort == 0 {
		incoming.BTListenPort = current.BTListenPort
	}
	if incoming.DownloadDir == "" {
		incoming.DownloadDir = current.DownloadDir
	}
	if incoming.TransmissionMode == "" {
		incoming.TransmissionMode = current.TransmissionMode
	}
	if incoming.TransmissionBinary == "" {
		incoming.TransmissionBinary = current.TransmissionBinary
	}
	if incoming.TransmissionRPCURL == "" {
		incoming.TransmissionRPCURL = current.TransmissionRPCURL
	}
	if incoming.TransmissionPassword == "" &&
		current.TransmissionPassword != "" &&
		incoming.TransmissionMode == current.TransmissionMode &&
		incoming.TransmissionRPCURL == current.TransmissionRPCURL {
		incoming.TransmissionPassword = current.TransmissionPassword
	}

	if err := s.store.SaveConfig(incoming); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	saved := s.store.Config()
	s.engine.ApplyConfig(saved)
	saved.TransmissionPassword = ""
	writeJSON(w, http.StatusOK, saved)
}

func (s *Server) handleGetTrackers(w http.ResponseWriter, r *http.Request) {
	var resp struct {
		Trackers  []string  `json:"trackers"`
		LastSync  time.Time `json:"last_sync"`
		LastError string    `json:"last_error,omitempty"`
	}
	s.store.ReadState(func(st *store.State) {
		resp.Trackers = append([]string(nil), st.CachedTrackers...)
		resp.LastSync = st.TrackerLastSync
		resp.LastError = st.TrackerLastError
	})
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleSyncTrackers(w http.ResponseWriter, r *http.Request) {
	res, err := s.tracker.SyncNow(r.Context())
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSyncRSS(w http.ResponseWriter, r *http.Request) {
	res, err := s.rss.SyncNow(r.Context())
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleResetMonthly(w http.ResponseWriter, r *http.Request) {
	if err := s.engine.ResetMonthlyUsage(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleTLSStatus(w http.ResponseWriter, r *http.Request) {
	cfg := s.store.Config()
	s.tlsMu.RLock()
	active := s.tlsActive
	info := s.certInfo
	s.tlsMu.RUnlock()

	// If not currently running TLS, still check if a self-signed cert already exists on disk.
	if info == nil {
		certPath := filepath.Join(s.store.DataDir(), "certs", "selfsigned.crt")
		keyPath := filepath.Join(s.store.DataDir(), "certs", "selfsigned.key")
		if inspected, err := tlsutil.InspectCertPair(certPath, keyPath, true); err == nil {
			info = &inspected
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"active":           active,
		"configured":       cfg.TLSEnabled,
		"restart_required": active != cfg.TLSEnabled,
		"cert":             info,
	})
}

func (s *Server) handleTLSRegenerate(w http.ResponseWriter, r *http.Request) {
	cfg := s.store.Config()
	certPath := filepath.Join(s.store.DataDir(), "certs", "selfsigned.crt")
	keyPath := filepath.Join(s.store.DataDir(), "certs", "selfsigned.key")
	info, err := tlsutil.EnsureSelfSigned(certPath, keyPath, cfg.TLSHosts, true)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func decodeJSON(r *http.Request, dst any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(io.LimitReader(r.Body, 2<<20))
	return dec.Decode(dst)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
