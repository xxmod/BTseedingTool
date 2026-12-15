package manager

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"strings"
	"sync"
	"time"

	"btseeder/internal/engine"
	"btseeder/internal/manager/ui"
)

const localCookieName = "btseeder_mgr_token"

// NodeClusterStatus holds the live status and overview of one remote node.
type NodeClusterStatus struct {
	Node      NodeView                 `json:"node"`
	Online    bool                     `json:"online"`
	LatencyMs int64                    `json:"latency_ms"`
	Error     string                   `json:"error,omitempty"`
	Overview  *engine.OverviewSnapshot `json:"overview,omitempty"`
}

// ClusterOverview aggregates real-time telemetry across all configured remote servers.
type ClusterOverview struct {
	TotalNodes       int                 `json:"total_nodes"`
	OnlineNodes      int                 `json:"online_nodes"`
	TrippedNodes     int                 `json:"tripped_nodes"`
	UploadSpeed      int64               `json:"upload_speed"`
	DownloadSpeed    int64               `json:"download_speed"`
	TotalUploaded    int64               `json:"total_uploaded"`
	TotalDownloaded  int64               `json:"total_downloaded"`
	DiskUsedBytes    int64               `json:"disk_used_bytes"`
	DiskLimitBytes   int64               `json:"disk_limit_bytes"`
	TotalPeers       int                 `json:"total_peers"`
	TotalTorrents    int                 `json:"total_torrents"`
	SeedingTorrents  int                 `json:"seeding_torrents"`
	Nodes            []NodeClusterStatus `json:"nodes"`
}

// Server provides the local loopback API + embedded desktop UI for multi-server management.
type Server struct {
	store      *NodeStore
	localToken string
	handler    http.Handler
}

// NewServer builds the manager HTTP handler. If localToken is non-empty, all /api/ requests require it.
func NewServer(ns *NodeStore, localToken string) *Server {
	s := &Server{
		store:      ns,
		localToken: strings.TrimSpace(localToken),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/nodes", s.guard(s.handleListNodes))
	mux.HandleFunc("POST /api/nodes", s.guard(s.handleAddNode))
	mux.HandleFunc("PUT /api/nodes/{id}", s.guard(s.handleUpdateNode))
	mux.HandleFunc("DELETE /api/nodes/{id}", s.guard(s.handleDeleteNode))
	mux.HandleFunc("POST /api/nodes/test", s.guard(s.handleTestNode))
	mux.HandleFunc("GET /api/cluster/overview", s.guard(s.handleClusterOverview))
	mux.HandleFunc("/api/proxy/{id}/{rest...}", s.guard(s.handleProxy))

	fileServer := http.FileServer(http.FS(ui.FS))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeError(w, http.StatusMethodNotAllowed, "Method Not Allowed")
			return
		}
		// Bootstrap loopback cookie from initial desktop navigation URL (?token=...).
		if s.localToken != "" {
			if qTok := r.URL.Query().Get("token"); subtle.ConstantTimeCompare([]byte(qTok), []byte(s.localToken)) == 1 {
				http.SetCookie(w, &http.Cookie{
					Name:     localCookieName,
					Value:    s.localToken,
					Path:     "/",
					HttpOnly: true,
					SameSite: http.SameSiteStrictMode,
				})
			}
		}
		if r.URL.Path == "/" || r.URL.Path == "/index.html" {
			data, err := fs.ReadFile(ui.FS, "index.html")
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

	s.handler = mux
	return s
}

func (s *Server) Handler() http.Handler {
	return s.handler
}

func (s *Server) guard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.localToken != "" {
			tok := r.Header.Get("X-Manager-Token")
			if tok == "" {
				if c, err := r.Cookie(localCookieName); err == nil {
					tok = c.Value
				}
			}
			if subtle.ConstantTimeCompare([]byte(tok), []byte(s.localToken)) != 1 {
				writeError(w, http.StatusUnauthorized, "本地会话校验失败")
				return
			}
		}
		next(w, r)
	}
}

func (s *Server) handleListNodes(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.store.ListViews())
}

func (s *Server) handleAddNode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name               string `json:"name"`
		Address            string `json:"address"`
		APIKey             string `json:"api_key"`
		InsecureSkipVerify bool   `json:"insecure_skip_verify"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "无效的请求格式")
		return
	}
	view, err := s.store.Add(body.Name, body.Address, body.APIKey, body.InsecureSkipVerify)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleUpdateNode(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Name               string `json:"name"`
		Address            string `json:"address"`
		APIKey             string `json:"api_key"`
		InsecureSkipVerify bool   `json:"insecure_skip_verify"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "无效的请求格式")
		return
	}
	view, err := s.store.Update(id, body.Name, body.Address, body.APIKey, body.InsecureSkipVerify)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleDeleteNode(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.store.Delete(id); err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleTestNode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID                 string `json:"id"`
		Address            string `json:"address"`
		APIKey             string `json:"api_key"`
		InsecureSkipVerify bool   `json:"insecure_skip_verify"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "无效的请求格式")
		return
	}

	addr := body.Address
	key := strings.TrimSpace(body.APIKey)
	insecure := body.InsecureSkipVerify
	if body.ID != "" {
		if existing, ok := s.store.Get(body.ID); ok {
			if strings.TrimSpace(addr) == "" {
				addr = existing.Address
			}
			if key == "" {
				key = existing.APIKey
			}
		}
	}

	normAddr, err := NormalizeAddress(addr)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if key == "" {
		writeError(w, http.StatusBadRequest, "请填写 API 密钥")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	start := time.Now()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, normAddr+"/api/ping", nil)
	if err != nil {
		writeError(w, http.StatusBadRequest, "构建请求失败")
		return
	}
	req.Header.Set("Authorization", "Bearer "+key)

	client := newNodeClient(insecure, 8*time.Second)
	resp, err := client.Do(req)
	if err != nil {
		writeError(w, http.StatusBadGateway, "连接服务器失败: "+err.Error())
		return
	}
	defer resp.Body.Close()

	latency := time.Since(start).Milliseconds()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		writeError(w, http.StatusUnauthorized, "API 密钥认证失败，请核对远端密钥")
		return
	}
	if resp.StatusCode != http.StatusOK {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("服务器返回异常状态 HTTP %d", resp.StatusCode))
		return
	}

	var pingResp map[string]any
	_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&pingResp)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"latency_ms": latency,
		"mode":       pingResp["mode"],
	})
}

func (s *Server) handleClusterOverview(w http.ResponseWriter, r *http.Request) {
	nodes := s.store.ListAll()
	results := make([]NodeClusterStatus, len(nodes))

	var wg sync.WaitGroup
	for i, node := range nodes {
		wg.Add(1)
		go func(idx int, n Node) {
			defer wg.Done()
			results[idx] = fetchNodeOverview(r.Context(), n)
		}(i, node)
	}
	wg.Wait()

	cluster := ClusterOverview{
		TotalNodes: len(nodes),
		Nodes:      results,
	}
	for _, st := range results {
		if !st.Online || st.Overview == nil {
			continue
		}
		cluster.OnlineNodes++
		ov := st.Overview
		if ov.Monthly.Tripped {
			cluster.TrippedNodes++
		}
		cluster.UploadSpeed += ov.UploadSpeed
		cluster.DownloadSpeed += ov.DownloadSpeed
		cluster.TotalUploaded += ov.TotalUploaded
		cluster.TotalDownloaded += ov.TotalDownloaded
		cluster.DiskUsedBytes += ov.DiskUsedBytes
		if ov.DiskLimitBytes > 0 {
			cluster.DiskLimitBytes += ov.DiskLimitBytes
		}
		cluster.TotalPeers += ov.PeerCount
		cluster.TotalTorrents += ov.TorrentCount
		cluster.SeedingTorrents += ov.SeedingCount
	}

	writeJSON(w, http.StatusOK, cluster)
}

func (s *Server) handleProxy(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	rest := r.PathValue("rest")
	node, ok := s.store.Get(id)
	if !ok {
		writeError(w, http.StatusNotFound, "未找到该服务器节点")
		return
	}

	// Only allow proxying to /api/* endpoints on the remote node.
	cleanRest := strings.TrimLeft(rest, "/")
	if !strings.HasPrefix(cleanRest, "api/") {
		writeError(w, http.StatusForbidden, "不允许转发非 API 路径")
		return
	}

	targetURL := node.Address + "/" + cleanRest
	if r.URL.RawQuery != "" {
		targetURL += "?" + r.URL.RawQuery
	}

	ctx, cancel := context.WithTimeout(r.Context(), 35*time.Second)
	defer cancel()

	var body io.Reader
	if r.Body != nil {
		body = io.LimitReader(r.Body, 16<<20)
	}
	upReq, err := http.NewRequestWithContext(ctx, r.Method, targetURL, body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "构建转发请求失败")
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		upReq.Header.Set("Content-Type", ct)
	}
	upReq.Header.Set("Authorization", "Bearer "+node.APIKey)

	client := newNodeClient(node.InsecureSkipVerify, 35*time.Second)
	resp, err := client.Do(upReq)
	if err != nil {
		writeError(w, http.StatusBadGateway, "无法连接到远端节点: "+err.Error())
		return
	}
	defer resp.Body.Close()

	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, 16<<20))
}

func fetchNodeOverview(parent context.Context, n Node) NodeClusterStatus {
	res := NodeClusterStatus{
		Node: toNodeView(n),
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()

	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, n.Address+"/api/overview", nil)
	if err != nil {
		res.Error = "地址无效"
		return res
	}
	req.Header.Set("Authorization", "Bearer "+n.APIKey)

	client := newNodeClient(n.InsecureSkipVerify, 5*time.Second)
	resp, err := client.Do(req)
	if err != nil {
		res.Error = "连接超时或不可达"
		return res
	}
	defer resp.Body.Close()
	res.LatencyMs = time.Since(start).Milliseconds()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		res.Error = "API 密钥无效"
		return res
	}
	if resp.StatusCode != http.StatusOK {
		res.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
		return res
	}

	var ov engine.OverviewSnapshot
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&ov); err != nil {
		res.Error = "解析状态数据失败"
		return res
	}
	res.Online = true
	res.Overview = &ov
	return res
}

func newNodeClient(insecure bool, timeout time.Duration) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if insecure {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // user opt-in for self-signed VPS certs
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
	}
}

func decodeJSON(r *http.Request, dst any) error {
	defer r.Body.Close()
	return json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(dst)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
