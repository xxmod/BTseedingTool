package engine

import (
	"bytes"
	"context"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"btseeder/internal/config"
	"btseeder/internal/store"
	"btseeder/internal/transmission"
)

const (
	maxSpeedHistory   = 180
	maxInjectTrackers = 120
)

var (
	ErrMonthlyLimitTripped = errors.New("已触发月流量熔断，暂停新任务与做种")
	ErrDiskQuotaFull       = errors.New("磁盘占用已达上限且当前为只存不删模式")
	ErrDiskProtectedFull   = errors.New("磁盘已满且现有种子均在保种保护期内，暂不拉新")
	ErrTorrentTooLarge     = errors.New("种子体积超过单种上限或磁盘总上限")
	ErrMaxTorrentsReached  = errors.New("已达到最大同时任务数上限")
	ErrAlreadyExists       = errors.New("该种子已在任务列表中")
)

var (
	hex40Re          = regexp.MustCompile(`^[a-fA-F0-9]{40}$`)
	base32Re         = regexp.MustCompile(`^[A-Za-z2-7]{32}$`)
	hex64Re          = regexp.MustCompile(`^[a-fA-F0-9]{64}$`)
	archiveDetailsRe = regexp.MustCompile(`(?i)^https?://(?:www\.)?archive\.org/details/([^/?#]+)`)
)

// Options configures optional low-level engine overrides (primarily for testing).
type Options struct {
	DisableNetwork bool // uses an in-memory mock Transmission RPC server for unit tests
}

// RequestOptions carries optional HTTP headers (e.g. PT site Cookie/User-Agent) for downloading .torrent files.
type RequestOptions struct {
	Cookie    string
	UserAgent string
}

// Engine controls BitTorrent seeding via a Transmission backend (managed local daemon or external RPC),
// providing tracker hot-injection, disk quota protection, monthly traffic circuit breaker, and peer telemetry.
type Engine struct {
	store      *store.Store
	opts       Options
	httpClient *http.Client

	backendMu   sync.RWMutex
	daemon      *transmission.Daemon
	mockSrv     *transmission.MockServer
	client      *transmission.Client
	backendMode string
	backendKey  string // fingerprint of current backend connection parameters

	startedAt time.Time
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup

	mu             sync.RWMutex
	live           map[string]transmission.Torrent
	peers          []PeerSnapshot
	speedHistory   []SpeedPoint
	globalUp       int64
	globalDown     int64
	diskUsed       int64
	torrentDisk    map[string]int64
	backendOnline  bool
	backendVersion string
	backendError   string
	lastPersist    time.Time
}

// New initializes the Transmission-backed BitTorrent engine and starts background telemetry.
func New(st *store.Store) (*Engine, error) {
	return NewWithOptions(st, Options{})
}

// NewWithOptions initializes the Transmission-backed BitTorrent engine with optional overrides.
func NewWithOptions(st *store.Store, opts Options) (*Engine, error) {
	ctx, cancel := context.WithCancel(context.Background())
	e := &Engine{
		store:        st,
		opts:         opts,
		httpClient:   &http.Client{Timeout: 30 * time.Second},
		startedAt:    time.Now(),
		ctx:          ctx,
		cancel:       cancel,
		live:         make(map[string]transmission.Torrent),
		peers:        []PeerSnapshot{},
		speedHistory: make([]SpeedPoint, 0, maxSpeedHistory),
		torrentDisk:  make(map[string]int64),
	}

	cfg := st.Config()
	if err := e.initBackend(cfg); err != nil {
		cancel()
		return nil, err
	}

	// Apply initial Transmission session settings and reconcile state.
	e.syncSessionSettings(cfg)
	e.sampleOnce()
	e.evaluateMonthlyState(time.Now())

	e.wg.Add(1)
	go e.sampleLoop()

	return e, nil
}

func (e *Engine) initBackend(cfg config.Config) error {
	if e.opts.DisableNetwork {
		mock := transmission.NewMockServer(cfg.DownloadDir)
		cl := transmission.NewClient(mock.RPCURL(), "", "")
		e.backendMu.Lock()
		e.mockSrv = mock
		e.client = cl
		e.backendMode = config.TransmissionModeManaged
		e.backendKey = "mock"
		e.backendMu.Unlock()
		return nil
	}

	key := backendFingerprint(cfg)
	if cfg.TransmissionMode == config.TransmissionModeExternal {
		cl := transmission.NewClient(cfg.TransmissionRPCURL, cfg.TransmissionUsername, cfg.TransmissionPassword)
		e.backendMu.Lock()
		e.client = cl
		e.backendMode = config.TransmissionModeExternal
		e.backendKey = key
		e.backendMu.Unlock()

		reqCtx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
		sess, err := cl.SessionGet(reqCtx)
		cancel()
		if err != nil {
			slog.Warn("external transmission RPC unreachable at startup, will keep retrying", "rpc", cl.RPCURL(), "err", err)
			e.mu.Lock()
			e.backendOnline = false
			e.backendError = err.Error()
			e.mu.Unlock()
		} else {
			e.mu.Lock()
			e.backendOnline = true
			e.backendVersion = sess.Version
			e.backendError = ""
			e.mu.Unlock()
		}
		return nil
	}

	// Managed local transmission-daemon mode.
	d, err := transmission.StartManaged(transmission.ManagedConfig{
		Binary:       cfg.TransmissionBinary,
		ConfigDir:    filepath.Join(e.store.DataDir(), "transmission"),
		DownloadDir:  cfg.DownloadDir,
		RPCPort:      cfg.TransmissionRPCPort,
		BTListenPort: cfg.BTListenPort,
		GlobalPTMode: cfg.GlobalPTMode,
	}, func() {
		e.syncSessionSettings(e.store.Config())
	})
	if err != nil {
		return err
	}

	e.backendMu.Lock()
	e.daemon = d
	e.client = d.Client()
	e.backendMode = config.TransmissionModeManaged
	e.backendKey = key
	e.backendMu.Unlock()

	e.mu.Lock()
	e.backendOnline = true
	e.backendVersion = d.Client().CachedVersion()
	e.backendError = ""
	e.mu.Unlock()
	slog.Info("managed transmission-daemon started", "version", d.Client().CachedVersion(), "rpc", d.RPCURL())
	return nil
}

func (e *Engine) currentClient() *transmission.Client {
	e.backendMu.RLock()
	defer e.backendMu.RUnlock()
	return e.client
}

// MockServer exposes the in-memory mock Transmission server when DisableNetwork is true (for unit tests).
func (e *Engine) MockServer() *transmission.MockServer {
	e.backendMu.RLock()
	defer e.backendMu.RUnlock()
	return e.mockSrv
}

// Close shuts down background workers, persists state, and stops any managed transmission-daemon.
func (e *Engine) Close() error {
	e.cancel()
	e.wg.Wait()
	_ = e.store.SaveState()

	e.backendMu.Lock()
	d := e.daemon
	m := e.mockSrv
	e.daemon = nil
	e.mockSrv = nil
	e.backendMu.Unlock()

	if d != nil {
		d.Stop()
	}
	if m != nil {
		m.Close()
	}
	return nil
}

// ApplyConfig dynamically applies speed limits, PT isolation, peer limits, monthly limits,
// and reconnects/switches Transmission backend if connection settings changed.
func (e *Engine) ApplyConfig(cfg config.Config) {
	if !e.opts.DisableNetwork {
		newKey := backendFingerprint(cfg)
		e.backendMu.RLock()
		oldKey := e.backendKey
		e.backendMu.RUnlock()
		if newKey != oldKey {
			e.switchBackend(cfg)
		}
	}

	e.syncSessionSettings(cfg)
	e.evaluateMonthlyState(time.Now())
}

func (e *Engine) switchBackend(cfg config.Config) {
	e.backendMu.Lock()
	oldDaemon := e.daemon
	e.daemon = nil
	e.backendMu.Unlock()

	if oldDaemon != nil {
		oldDaemon.Stop()
	}

	if err := e.initBackend(cfg); err != nil {
		slog.Error("failed to switch Transmission backend", "mode", cfg.TransmissionMode, "err", err)
		e.mu.Lock()
		e.backendOnline = false
		e.backendError = err.Error()
		e.mu.Unlock()
	}
}

func (e *Engine) syncSessionSettings(cfg config.Config) {
	cl := e.currentClient()
	if cl == nil {
		return
	}

	ctx, cancel := context.WithTimeout(e.ctx, 6*time.Second)
	defer cancel()

	if cl.CachedRPCVersion() == 0 {
		if sess, err := cl.SessionGet(ctx); err == nil {
			e.mu.Lock()
			e.backendOnline = true
			e.backendVersion = sess.Version
			e.backendError = ""
			e.mu.Unlock()
		}
	}

	globalPeers := cfg.MaxConnsPerTorrent * cfg.MaxActiveTorrents
	if globalPeers < 120 {
		globalPeers = 120
	}
	if globalPeers > 2000 {
		globalPeers = 2000
	}

	args := map[string]any{
		"speed-limit-up-enabled":   cfg.UploadLimitKB > 0,
		"speed-limit-down-enabled": cfg.DownloadLimitKB > 0,
		"dht-enabled":              !cfg.GlobalPTMode,
		"pex-enabled":              !cfg.GlobalPTMode,
		"lpd-enabled":              false,
		"peer-limit-per-torrent":   cfg.MaxConnsPerTorrent,
		"peer-limit-global":        globalPeers,
		"download-dir":             cfg.DownloadDir,
	}
	if cfg.UploadLimitKB > 0 {
		args["speed-limit-up"] = cfg.UploadLimitKB
	}
	if cfg.DownloadLimitKB > 0 {
		args["speed-limit-down"] = cfg.DownloadLimitKB
	}
	if cfg.BTListenPort > 0 {
		args["peer-port"] = cfg.BTListenPort
	}

	if err := cl.SessionSet(ctx, args); err != nil {
		slog.Warn("failed to apply Transmission session settings", "err", err)
	}
}

func backendFingerprint(cfg config.Config) string {
	return strings.Join([]string{
		cfg.TransmissionMode,
		cfg.TransmissionBinary,
		strconv.Itoa(cfg.TransmissionRPCPort),
		cfg.TransmissionRPCURL,
		cfg.TransmissionUsername,
		cfg.TransmissionPassword,
	}, "|")
}

// ArchiveDetailsToTorrent converts an archive.org/details/<id> URL into its canonical _archive.torrent download URL.
func ArchiveDetailsToTorrent(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if idx := strings.IndexAny(s, "?#"); idx > 0 {
		s = s[:idx]
	}
	m := archiveDetailsRe.FindStringSubmatch(s)
	if len(m) != 2 {
		return "", false
	}
	id := m[1]
	return fmt.Sprintf("https://archive.org/download/%s/%s_archive.torrent", url.PathEscape(id), url.PathEscape(id)), true
}

// NormalizeTarget converts magnet URIs, bare v1/v2 infohashes (hex40, base32, hex64),
// archive.org details URLs, or HTTP URLs into a canonical target.
func NormalizeTarget(raw string) (target string, isMagnet bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "magnet:") {
		return s, true
	}
	if hex40Re.MatchString(s) {
		return "magnet:?xt=urn:btih:" + strings.ToLower(s), true
	}
	if base32Re.MatchString(s) {
		return "magnet:?xt=urn:btih:" + strings.ToUpper(s), true
	}
	if hex64Re.MatchString(s) {
		return "magnet:?xt=urn:btmh:1220" + strings.ToLower(s), true
	}
	if archURL, ok := ArchiveDetailsToTorrent(s); ok {
		return archURL, false
	}
	return s, false
}

// InjectTrackers hot-injects trackers into all active NON-PRIVATE torrents in Transmission.
// Disabled completely in global PT mode, and strictly skips private (PT / IsPT feed) torrents.
func (e *Engine) InjectTrackers(trackers []string) {
	if e.store.Config().GlobalPTMode || len(trackers) == 0 {
		return
	}
	cl := e.currentClient()
	if cl == nil {
		return
	}

	limit := len(trackers)
	if limit > maxInjectTrackers {
		limit = maxInjectTrackers
	}
	extra := trackers[:limit]

	privateSet := make(map[string]bool)
	e.store.ReadState(func(st *store.State) {
		for ih, r := range st.Torrents {
			if r.Private {
				privateSet[ih] = true
			}
		}
	})

	ctx, cancel := context.WithTimeout(e.ctx, 15*time.Second)
	defer cancel()

	list, err := cl.TorrentGet(ctx, nil, []string{"id", "hashString", "isPrivate", "trackers"})
	if err != nil {
		slog.Warn("inject trackers: torrent-get failed", "err", err)
		return
	}
	for _, t := range list {
		if t.IsPrivate || privateSet[t.HashString] {
			continue
		}
		if err := cl.TorrentAddTrackers(ctx, t.ID, t.Trackers, extra); err != nil {
			slog.Warn("inject trackers failed for torrent", "hash", t.HashString, "err", err)
		}
	}
}

// AddTorrentBytes adds a torrent from raw .torrent file bytes.
func (e *Engine) AddTorrentBytes(raw []byte, source, feedID string) (*store.TorrentRecord, error) {
	cl := e.currentClient()
	if cl == nil {
		return nil, errors.New("Transmission 客户端未就绪")
	}

	meta, err := transmission.ParseTorrentMeta(raw)
	if err != nil {
		return nil, err
	}
	ih := strings.ToLower(meta.InfoHash)
	name := meta.Name
	if name == "" {
		name = ih
	}
	cfg := e.store.Config()
	isPrivate := meta.Private || e.isFeedPT(feedID) || cfg.GlobalPTMode

	if err := e.preAddChecks(ih, meta.TotalSize, source); err != nil {
		return nil, err
	}

	torrentPath := filepath.Join(e.store.TorrentDir(), ih+".torrent")
	_ = os.WriteFile(torrentPath, raw, 0o644)

	tripped, _ := e.IsMonthlyTripped()
	ctx, cancel := context.WithTimeout(e.ctx, 15*time.Second)
	defer cancel()

	res, err := cl.TorrentAdd(ctx, raw, "", cfg.DownloadDir, tripped)
	if err != nil {
		_ = os.Remove(torrentPath)
		return nil, fmt.Errorf("提交种子至 Transmission 失败: %w", err)
	}
	if res.HashString != "" {
		ih = res.HashString
	}
	if res.Name != "" {
		name = res.Name
	}

	now := time.Now()
	rec := &store.TorrentRecord{
		InfoHash:       ih,
		Name:           name,
		Source:         source,
		FeedID:         feedID,
		TorrentFile:    torrentPath,
		AddedAt:        now,
		LastUploadAt:   now,
		Private:        isPrivate,
		TotalSize:      meta.TotalSize,
		TrBaselineInit: true,
	}
	if err := e.store.UpdateState(true, func(st *store.State) {
		st.Torrents[ih] = rec
	}); err != nil {
		return nil, err
	}

	if !isPrivate && !cfg.GlobalPTMode {
		e.injectCachedTrackersForID(res.ID)
	}
	e.sampleOnce()
	return rec, nil
}

// AddTorrentURL downloads a .torrent file from HTTP/HTTPS and adds it.
func (e *Engine) AddTorrentURL(ctx context.Context, rawURL, source, feedID string) (*store.TorrentRecord, error) {
	return e.AddTorrentURLWithOptions(ctx, rawURL, source, feedID, RequestOptions{})
}

// AddTorrentURLWithOptions downloads a .torrent file with optional Cookie/User-Agent headers and adds it.
func (e *Engine) AddTorrentURLWithOptions(ctx context.Context, rawURL, source, feedID string, opts RequestOptions) (*store.TorrentRecord, error) {
	norm, isMag := NormalizeTarget(rawURL)
	if isMag {
		return e.AddMagnet(norm, source, feedID)
	}

	origURL, err := url.Parse(norm)
	if err != nil || (origURL.Scheme != "http" && origURL.Scheme != "https") {
		return nil, errors.New("仅支持 http/https 种子链接或磁力链接")
	}

	ua := strings.TrimSpace(opts.UserAgent)
	if ua == "" {
		ua = "BTSeeder/1.0 (+https://github.com)"
	}
	cookie := strings.TrimSpace(opts.Cookie)

	client := &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("重定向次数过多")
			}
			req.Header.Set("User-Agent", ua)
			if cookie != "" && strings.EqualFold(req.URL.Host, origURL.Host) {
				req.Header.Set("Cookie", cookie)
			}
			return nil
		},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, norm, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "application/x-bittorrent, application/octet-stream, */*;q=0.8")
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("下载种子文件失败，请检查网络或代理设置")
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("下载种子返回状态码 HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] != 'd' {
		if strings.HasPrefix(strings.ToLower(string(trimmed)), "magnet:") {
			return e.AddMagnet(string(trimmed), source, feedID)
		}
		if bytes.HasPrefix(bytes.ToLower(trimmed), []byte("<!doctype")) || bytes.HasPrefix(bytes.ToLower(trimmed), []byte("<html")) {
			return nil, errors.New("目标链接返回了 HTML 网页而非 .torrent 文件（PT 站请检查 passkey 或配置 Cookie）")
		}
	}
	return e.AddTorrentBytes(raw, source, feedID)
}

// AddMagnet parses a magnet URI (v1 or BEP 52 v2/hybrid) and submits it to Transmission.
func (e *Engine) AddMagnet(magnetURI, source, feedID string) (*store.TorrentRecord, error) {
	cl := e.currentClient()
	if cl == nil {
		return nil, errors.New("Transmission 客户端未就绪")
	}

	norm, isMag := NormalizeTarget(magnetURI)
	if !isMag {
		return nil, errors.New("无效的磁力链接或 InfoHash")
	}
	ih, name, err := parseMagnetInfo(norm)
	if err != nil {
		return nil, err
	}
	if name == "" {
		name = ih
	}

	if err := e.preAddChecks(ih, 0, source); err != nil {
		return nil, err
	}

	tripped, _ := e.IsMonthlyTripped()
	cfg := e.store.Config()
	ctx, cancel := context.WithTimeout(e.ctx, 15*time.Second)
	defer cancel()

	res, err := cl.TorrentAdd(ctx, nil, norm, cfg.DownloadDir, tripped)
	if err != nil {
		return nil, fmt.Errorf("提交磁力链接至 Transmission 失败: %w", err)
	}
	if res.HashString != "" {
		ih = res.HashString
	}
	if res.Name != "" && res.Name != ih {
		name = res.Name
	}

	isPrivate := e.isFeedPT(feedID) || cfg.GlobalPTMode
	now := time.Now()
	rec := &store.TorrentRecord{
		InfoHash:       ih,
		Name:           name,
		Source:         source,
		FeedID:         feedID,
		MagnetURI:      norm,
		AddedAt:        now,
		LastUploadAt:   now,
		Private:        isPrivate,
		TrBaselineInit: true,
	}
	if err := e.store.UpdateState(true, func(st *store.State) {
		st.Torrents[ih] = rec
	}); err != nil {
		return nil, err
	}

	if !isPrivate && !cfg.GlobalPTMode {
		e.injectCachedTrackersForID(res.ID)
	}
	e.sampleOnce()
	return rec, nil
}

func parseMagnetInfo(mag string) (infoHash string, name string, err error) {
	u, err := url.Parse(mag)
	if err != nil || !strings.EqualFold(u.Scheme, "magnet") {
		return "", "", errors.New("磁力链接格式无效")
	}
	q := u.Query()
	name = strings.TrimSpace(q.Get("dn"))
	var v1Hash, v2Hash string
	for _, xt := range q["xt"] {
		low := strings.ToLower(strings.TrimSpace(xt))
		if strings.HasPrefix(low, "urn:btih:") {
			raw := strings.TrimPrefix(low, "urn:btih:")
			if hex40Re.MatchString(raw) {
				v1Hash = raw
				break
			}
			if base32Re.MatchString(raw) {
				if decoded, decErr := base32.StdEncoding.DecodeString(strings.ToUpper(raw)); decErr == nil && len(decoded) == 20 {
					v1Hash = hex.EncodeToString(decoded)
					break
				}
			}
		} else if strings.HasPrefix(low, "urn:btmh:1220") {
			raw := strings.TrimPrefix(low, "urn:btmh:1220")
			if hex64Re.MatchString(raw) {
				v2Hash = raw[:40]
			}
		}
	}
	if v1Hash != "" {
		return v1Hash, name, nil
	}
	if v2Hash != "" {
		return v2Hash, name, nil
	}
	return "", "", errors.New("磁力链接中未包含有效的 InfoHash (btih/btmh)")
}

// PauseTorrent stops a running torrent in Transmission while keeping its files.
func (e *Engine) PauseTorrent(infoHash string) error {
	ih := strings.ToLower(strings.TrimSpace(infoHash))
	var found bool
	err := e.store.UpdateState(true, func(st *store.State) {
		if r, ok := st.Torrents[ih]; ok {
			r.Paused = true
			found = true
		}
	})
	if err != nil {
		return err
	}
	if !found {
		return errors.New("未找到该种子")
	}
	if cl := e.currentClient(); cl != nil {
		ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
		_ = cl.TorrentStop(ctx, []any{ih})
		cancel()
	}
	e.sampleOnce()
	return nil
}

// ResumeTorrent clears the manual pause flag and starts the torrent in Transmission.
func (e *Engine) ResumeTorrent(infoHash string) error {
	ih := strings.ToLower(strings.TrimSpace(infoHash))
	var found bool
	err := e.store.UpdateState(true, func(st *store.State) {
		if r, ok := st.Torrents[ih]; ok {
			r.Paused = false
			found = true
		}
	})
	if err != nil {
		return err
	}
	if !found {
		return errors.New("未找到该种子")
	}
	if tripped, _ := e.IsMonthlyTripped(); tripped {
		return ErrMonthlyLimitTripped
	}
	if cl := e.currentClient(); cl != nil {
		ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
		err = cl.TorrentStart(ctx, []any{ih})
		cancel()
		if err != nil {
			return fmt.Errorf("恢复任务失败: %w", err)
		}
	}
	e.sampleOnce()
	return nil
}

// RemoveTorrent stops and removes a torrent from Transmission and state, optionally deleting local files.
func (e *Engine) RemoveTorrent(infoHash string, deleteFiles bool) error {
	_, err := e.RemoveTorrents([]string{infoHash}, deleteFiles)
	return err
}

// RemoveTorrents removes multiple torrents in one Transmission RPC call and one state save.
func (e *Engine) RemoveTorrents(infoHashes []string, deleteFiles bool) (int, error) {
	seen := make(map[string]struct{}, len(infoHashes))
	hashes := make([]string, 0, len(infoHashes))
	ids := make([]any, 0, len(infoHashes))
	for _, raw := range infoHashes {
		ih := strings.ToLower(strings.TrimSpace(raw))
		if ih == "" {
			continue
		}
		if _, dup := seen[ih]; dup {
			continue
		}
		seen[ih] = struct{}{}
		hashes = append(hashes, ih)
		ids = append(ids, ih)
	}
	if len(hashes) == 0 {
		return 0, nil
	}

	if cl := e.currentClient(); cl != nil {
		ctx, cancel := context.WithTimeout(e.ctx, 15*time.Second)
		_ = cl.TorrentRemove(ctx, ids, deleteFiles)
		cancel()
	}

	var torrentFiles []string
	removed := 0
	err := e.store.UpdateState(true, func(st *store.State) {
		for _, ih := range hashes {
			if r, ok := st.Torrents[ih]; ok {
				if r.TorrentFile != "" {
					torrentFiles = append(torrentFiles, r.TorrentFile)
				}
				delete(st.Torrents, ih)
				removed++
			}
		}
	})
	if err != nil {
		return 0, err
	}

	for _, tf := range torrentFiles {
		_ = os.Remove(tf)
	}
	if deleteFiles {
		cfg := e.store.Config()
		for _, ih := range hashes {
			// Also clean up any legacy per-hash subdirectory if present.
			_ = os.RemoveAll(filepath.Join(cfg.DownloadDir, ih))
		}
	}

	e.mu.Lock()
	for _, ih := range hashes {
		delete(e.live, ih)
		delete(e.torrentDisk, ih)
	}
	e.mu.Unlock()

	e.sampleOnce()
	return removed, nil
}

func (e *Engine) isFeedPT(feedID string) bool {
	if feedID == "" {
		return false
	}
	for _, f := range e.store.Config().RSSFeeds {
		if f.ID == feedID {
			return f.IsPT
		}
	}
	return false
}

func (e *Engine) injectCachedTrackersForID(id any) {
	if e.store.Config().GlobalPTMode {
		return
	}
	var cached []string
	e.store.ReadState(func(st *store.State) {
		cached = append([]string(nil), st.CachedTrackers...)
	})
	if len(cached) == 0 {
		return
	}
	if len(cached) > maxInjectTrackers {
		cached = cached[:maxInjectTrackers]
	}
	cl := e.currentClient()
	if cl == nil {
		return
	}
	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	defer cancel()
	list, err := cl.TorrentGet(ctx, []any{id}, []string{"id", "isPrivate", "trackers"})
	if err != nil || len(list) == 0 || list[0].IsPrivate {
		return
	}
	_ = cl.TorrentAddTrackers(ctx, list[0].ID, list[0].Trackers, cached)
}

func (e *Engine) preAddChecks(infoHash string, knownSize int64, source string) error {
	cfg := e.store.Config()
	if source == "rss" {
		if tripped, _ := e.IsMonthlyTripped(); tripped {
			return ErrMonthlyLimitTripped
		}
	}

	var exists bool
	var count int
	e.store.ReadState(func(st *store.State) {
		_, exists = st.Torrents[infoHash]
		count = len(st.Torrents)
	})
	if exists {
		return ErrAlreadyExists
	}

	if source == "rss" {
		if cfg.MaxTorrentSizeGB > 0 && knownSize > int64(cfg.MaxTorrentSizeGB*bytesPerGB) {
			return ErrTorrentTooLarge
		}
		if cfg.MaxDiskGB > 0 && knownSize > int64(cfg.MaxDiskGB*bytesPerGB) {
			return ErrTorrentTooLarge
		}
	}

	if knownSize > 0 {
		if err := e.ensureDiskSpace(knownSize, source == "rss"); err != nil {
			return err
		}
	}

	if source == "rss" && cfg.MaxActiveTorrents > 0 && count >= cfg.MaxActiveTorrents {
		if cfg.DiskPolicy == config.DiskPolicyRolling {
			if err := e.evictAtLeastOne(); err != nil {
				return ErrMaxTorrentsReached
			}
		} else {
			return ErrMaxTorrentsReached
		}
	}
	return nil
}

// PrecheckExpectedSize validates expected size before downloading a feed's .torrent payload.
func (e *Engine) PrecheckExpectedSize(expectedBytes int64, source string) error {
	cfg := e.store.Config()
	if source == "rss" {
		if tripped, _ := e.IsMonthlyTripped(); tripped {
			return ErrMonthlyLimitTripped
		}
		if cfg.MaxTorrentSizeGB > 0 && expectedBytes > int64(cfg.MaxTorrentSizeGB*bytesPerGB) {
			return ErrTorrentTooLarge
		}
		if cfg.MaxDiskGB > 0 && expectedBytes > int64(cfg.MaxDiskGB*bytesPerGB) {
			return ErrTorrentTooLarge
		}
	}
	return nil
}

func (e *Engine) ensureDiskSpace(needBytes int64, enforce bool) error {
	cfg := e.store.Config()
	if !enforce || cfg.MaxDiskGB <= 0 {
		return nil
	}
	limitBytes := int64(cfg.MaxDiskGB * bytesPerGB)
	projected := e.projectedDiskBytes()
	if projected+needBytes <= limitBytes {
		return nil
	}
	if cfg.DiskPolicy == config.DiskPolicyStop {
		return ErrDiskQuotaFull
	}

	deficit := (projected + needBytes) - limitBytes
	var records []*store.TorrentRecord
	e.store.ReadState(func(st *store.State) {
		for _, r := range st.Torrents {
			cp := *r
			records = append(records, &cp)
		}
	})
	e.mu.RLock()
	diskMap := make(map[string]int64, len(e.torrentDisk))
	for k, v := range e.torrentDisk {
		diskMap[k] = v
	}
	e.mu.RUnlock()

	cands, ok := SelectEvictionCandidates(records, diskMap, cfg, time.Now(), deficit)
	if !ok || len(cands) == 0 {
		return ErrDiskProtectedFull
	}

	toRemove := make([]string, 0, len(cands))
	for _, c := range cands {
		slog.Info("rolling eviction removing eligible torrent", "hash", c.InfoHash, "name", c.Name, "ratio", TorrentShareRatio(c))
		toRemove = append(toRemove, c.InfoHash)
	}
	_, _ = e.RemoveTorrents(toRemove, true)
	return nil
}

func (e *Engine) evictAtLeastOne() error {
	cfg := e.store.Config()
	var records []*store.TorrentRecord
	e.store.ReadState(func(st *store.State) {
		for _, r := range st.Torrents {
			cp := *r
			records = append(records, &cp)
		}
	})
	e.mu.RLock()
	diskMap := make(map[string]int64, len(e.torrentDisk))
	for k, v := range e.torrentDisk {
		diskMap[k] = v
	}
	e.mu.RUnlock()

	cands, ok := SelectEvictionCandidates(records, diskMap, cfg, time.Now(), 1)
	if !ok || len(cands) == 0 {
		return ErrDiskProtectedFull
	}
	return e.RemoveTorrent(cands[0].InfoHash, true)
}

func (e *Engine) projectedDiskBytes() int64 {
	e.mu.RLock()
	diskMap := make(map[string]int64, len(e.torrentDisk))
	for k, v := range e.torrentDisk {
		diskMap[k] = v
	}
	e.mu.RUnlock()

	var total int64
	e.store.ReadState(func(st *store.State) {
		for ih, rec := range st.Torrents {
			sz := diskMap[ih]
			if rec.TotalSize > sz {
				sz = rec.TotalSize
			}
			total += sz
		}
	})
	return total
}

// IsMonthlyTripped returns whether the monthly traffic circuit breaker is currently active.
func (e *Engine) IsMonthlyTripped() (bool, string) {
	var tripped bool
	var reason string
	e.store.ReadState(func(st *store.State) {
		tripped = st.Monthly.Tripped
		reason = st.Monthly.TrippedReason
	})
	return tripped, reason
}

// ResetMonthlyUsage zeroes the current billing cycle usage and resumes seeding if tripped.
func (e *Engine) ResetMonthlyUsage() error {
	cfg := e.store.Config()
	now := time.Now()
	if err := e.store.UpdateState(true, func(st *store.State) {
		st.Monthly = store.MonthlyUsage{
			CycleStart: store.CycleStart(now, cfg.MonthlyResetDay),
		}
	}); err != nil {
		return err
	}
	e.resumeNonPausedTorrents()
	return nil
}

func (e *Engine) resumeNonPausedTorrents() {
	cl := e.currentClient()
	if cl == nil {
		return
	}
	var ids []any
	e.store.ReadState(func(st *store.State) {
		for ih, r := range st.Torrents {
			if !r.Paused {
				ids = append(ids, ih)
			}
		}
	})
	if len(ids) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	_ = cl.TorrentStart(ctx, ids)
	cancel()
}

func (e *Engine) stopAllInTransmission() {
	cl := e.currentClient()
	if cl == nil {
		return
	}
	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	_ = cl.TorrentStop(ctx, nil)
	cancel()
}

func (e *Engine) sampleLoop() {
	defer e.wg.Done()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-e.ctx.Done():
			return
		case <-ticker.C:
			e.sampleOnce()
		}
	}
}

func (e *Engine) sampleOnce() {
	now := time.Now()
	cl := e.currentClient()
	if cl == nil {
		return
	}

	ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
	list, err := cl.TorrentGet(ctx, nil, nil)
	cancel()

	if err != nil {
		e.mu.Lock()
		e.backendOnline = false
		e.backendError = err.Error()
		e.globalUp = 0
		e.globalDown = 0
		e.peers = []PeerSnapshot{}
		e.speedHistory = append(e.speedHistory, SpeedPoint{Timestamp: now.Unix()})
		if len(e.speedHistory) > maxSpeedHistory {
			e.speedHistory = e.speedHistory[len(e.speedHistory)-maxSpeedHistory:]
		}
		e.mu.Unlock()
		return
	}

	// If backend was previously offline or version unknown, refresh session & re-apply settings.
	e.mu.RLock()
	wasOffline := !e.backendOnline || e.backendVersion == ""
	e.mu.RUnlock()
	if wasOffline {
		sCtx, sCancel := context.WithTimeout(e.ctx, 5*time.Second)
		sess, sErr := cl.SessionGet(sCtx)
		sCancel()
		if sErr == nil {
			e.mu.Lock()
			e.backendOnline = true
			e.backendVersion = sess.Version
			e.backendError = ""
			e.mu.Unlock()
			e.syncSessionSettings(e.store.Config())
		}
	}

	var globalUpSpeed, globalDownSpeed, totalDisk int64
	liveMap := make(map[string]transmission.Torrent, len(list))
	diskMap := make(map[string]int64, len(list))
	peers := make([]PeerSnapshot, 0, 32)

	for _, t := range list {
		liveMap[t.HashString] = t
		globalUpSpeed += t.RateUpload
		globalDownSpeed += t.RateDownload

		used := t.HaveValid + t.HaveUnchecked
		if used <= 0 && t.SizeWhenDone > 0 && t.LeftUntilDone >= 0 && t.SizeWhenDone >= t.LeftUntilDone {
			used = t.SizeWhenDone - t.LeftUntilDone
		}
		diskMap[t.HashString] = used
		totalDisk += used

		for _, p := range t.Peers {
			addr := p.Address
			if p.Port > 0 {
				if strings.Contains(addr, ":") && !strings.HasPrefix(addr, "[") {
					addr = fmt.Sprintf("[%s]:%d", addr, p.Port)
				} else {
					addr = fmt.Sprintf("%s:%d", addr, p.Port)
				}
			}
			netName := "TCP"
			if p.IsUTP {
				netName = "uTP"
			}
			clientName := strings.TrimSpace(p.ClientName)
			if clientName == "" {
				clientName = "Unknown"
			}
			peers = append(peers, PeerSnapshot{
				Key:           t.HashString + "|" + addr,
				RemoteAddr:    addr,
				Client:        clientName,
				Network:       netName,
				TorrentHash:   t.HashString,
				TorrentName:   t.Name,
				UploadSpeed:   p.RateToPeer,
				DownloadSpeed: p.RateToClient,
				Progress:      p.Progress,
				Flags:         p.FlagStr,
				Encrypted:     p.IsEncrypted,
				Incoming:      p.IsIncoming,
			})
		}
	}

	sort.Slice(peers, func(i, j int) bool {
		ti := peers[i].UploadSpeed + peers[i].DownloadSpeed
		tj := peers[j].UploadSpeed + peers[j].DownloadSpeed
		if ti != tj {
			return ti > tj
		}
		return peers[i].RemoteAddr < peers[j].RemoteAddr
	})

	e.mu.Lock()
	e.backendOnline = true
	e.backendError = ""
	e.live = liveMap
	e.torrentDisk = diskMap
	e.diskUsed = totalDisk
	e.globalUp = globalUpSpeed
	e.globalDown = globalDownSpeed
	e.peers = peers
	e.speedHistory = append(e.speedHistory, SpeedPoint{
		Timestamp: now.Unix(),
		UpSpeed:   globalUpSpeed,
		DownSpeed: globalDownSpeed,
	})
	if len(e.speedHistory) > maxSpeedHistory {
		e.speedHistory = e.speedHistory[len(e.speedHistory)-maxSpeedHistory:]
	}
	needPersist := now.Sub(e.lastPersist) >= 15*time.Second
	if needPersist {
		e.lastPersist = now
	}
	e.mu.Unlock()

	// Reconcile Transmission torrents with persistent state and compute traffic deltas.
	var rssSizeCheck []transmission.Torrent
	cfg := e.store.Config()
	var stateDirty bool

	_ = e.store.UpdateState(false, func(st *store.State) {
		for ih, t := range liveMap {
			r, exists := st.Torrents[ih]
			if !exists {
				// External torrent already present in Transmission: adopt with current counters as baseline
				// so historical traffic does not falsely trip the current monthly quota.
				addedAt := now
				if t.AddedDate > 0 {
					addedAt = time.Unix(t.AddedDate, 0)
				}
				var completedAt *time.Time
				if t.DoneDate > 0 {
					dt := time.Unix(t.DoneDate, 0)
					completedAt = &dt
				} else if t.SizeWhenDone > 0 && t.LeftUntilDone == 0 {
					ct := now
					completedAt = &ct
				}
				lastAct := addedAt
				if t.ActivityDate > 0 {
					lastAct = time.Unix(t.ActivityDate, 0)
				}
				totalSz := t.TotalSize
				if totalSz <= 0 {
					totalSz = t.SizeWhenDone
				}
				st.Torrents[ih] = &store.TorrentRecord{
					InfoHash:         ih,
					Name:             t.Name,
					Source:           "manual",
					AddedAt:          addedAt,
					CompletedAt:      completedAt,
					LastUploadAt:     lastAct,
					Paused:           t.Status == transmission.StatusStopped && !st.Monthly.Tripped,
					Private:          t.IsPrivate,
					TotalSize:        totalSz,
					UploadedBytes:    t.UploadedEver,
					DownloadedBytes:  t.DownloadedEver,
					LastTrUploaded:   t.UploadedEver,
					LastTrDownloaded: t.DownloadedEver,
					TrBaselineInit:   true,
				}
				stateDirty = true
				continue
			}

			if !r.TrBaselineInit {
				r.LastTrUploaded = t.UploadedEver
				r.LastTrDownloaded = t.DownloadedEver
				r.TrBaselineInit = true
				if t.UploadedEver > r.UploadedBytes {
					r.UploadedBytes = t.UploadedEver
				}
				if t.DownloadedEver > r.DownloadedBytes {
					r.DownloadedBytes = t.DownloadedEver
				}
				stateDirty = true
			} else {
				var upDelta, downDelta int64
				if t.UploadedEver >= r.LastTrUploaded {
					upDelta = t.UploadedEver - r.LastTrUploaded
				}
				if t.DownloadedEver >= r.LastTrDownloaded {
					downDelta = t.DownloadedEver - r.LastTrDownloaded
				}
				r.LastTrUploaded = t.UploadedEver
				r.LastTrDownloaded = t.DownloadedEver
				if upDelta > 0 || downDelta > 0 {
					r.UploadedBytes += upDelta
					r.DownloadedBytes += downDelta
					st.TotalUploaded += upDelta
					st.TotalDownloaded += downDelta
					st.Monthly.Uploaded += upDelta
					st.Monthly.Downloaded += downDelta
					if upDelta > 0 {
						r.LastUploadAt = now
					}
					stateDirty = true
				}
			}

			if t.RateUpload > 0 {
				r.LastUploadAt = now
			}
			if t.Name != "" && t.Name != r.Name {
				r.Name = t.Name
				stateDirty = true
			}
			if t.IsPrivate && !r.Private {
				r.Private = true
				stateDirty = true
			}
			totalSz := t.TotalSize
			if totalSz <= 0 {
				totalSz = t.SizeWhenDone
			}
			if totalSz > 0 && r.TotalSize != totalSz {
				wasZero := r.TotalSize == 0
				r.TotalSize = totalSz
				stateDirty = true
				if wasZero && r.Source == "rss" {
					rssSizeCheck = append(rssSizeCheck, t)
				}
			}
			if r.CompletedAt == nil && t.SizeWhenDone > 0 && (t.LeftUntilDone == 0 || t.PercentDone >= 1) {
				ct := now
				if t.DoneDate > 0 {
					ct = time.Unix(t.DoneDate, 0)
				}
				r.CompletedAt = &ct
				stateDirty = true
			}
		}

		// Clean up state records removed directly inside Transmission (ignore very recent additions to avoid races).
		if !e.opts.DisableNetwork {
			for ih, r := range st.Torrents {
				if _, ok := liveMap[ih]; !ok && now.Sub(r.AddedAt) > 15*time.Second {
					delete(st.Torrents, ih)
					stateDirty = true
				}
			}
		}
	})

	if needPersist && stateDirty {
		_ = e.store.SaveState()
	}

	// Enforce post-metadata size & disk quota checks on RSS magnet torrents.
	for _, t := range rssSizeCheck {
		sz := t.TotalSize
		if sz <= 0 {
			sz = t.SizeWhenDone
		}
		if cfg.MaxTorrentSizeGB > 0 && sz > int64(cfg.MaxTorrentSizeGB*bytesPerGB) {
			slog.Info("magnet torrent exceeds max single torrent size, removing", "hash", t.HashString, "size", sz)
			_ = e.RemoveTorrent(t.HashString, true)
			continue
		}
		if err := e.ensureDiskSpace(0, true); err != nil {
			slog.Info("magnet torrent skipped due to disk quota/protection", "hash", t.HashString, "err", err)
			_ = e.RemoveTorrent(t.HashString, true)
		}
	}

	e.evaluateMonthlyState(now)
}

func (e *Engine) evaluateMonthlyState(now time.Time) {
	cfg := e.store.Config()
	expectedCycle := store.CycleStart(now, cfg.MonthlyResetDay)

	var shouldTrip bool
	var shouldResume bool
	var reason string

	_ = e.store.UpdateState(false, func(st *store.State) {
		if st.Monthly.CycleStart.Before(expectedCycle) {
			wasTripped := st.Monthly.Tripped
			st.Monthly = store.MonthlyUsage{
				CycleStart: expectedCycle,
			}
			if wasTripped {
				shouldResume = true
			}
		}

		tripped, rsn := CheckMonthlyLimit(st.Monthly, cfg)
		if tripped && !st.Monthly.Tripped {
			st.Monthly.Tripped = true
			st.Monthly.TrippedReason = rsn
			shouldTrip = true
			reason = rsn
		} else if !tripped && st.Monthly.Tripped {
			st.Monthly.Tripped = false
			st.Monthly.TrippedReason = ""
			shouldResume = true
		} else if tripped {
			st.Monthly.TrippedReason = rsn
		}
	})

	if shouldTrip {
		slog.Warn("monthly traffic limit reached, stopping all Transmission torrents", "reason", reason)
		_ = e.store.SaveState()
		e.stopAllInTransmission()
	} else if shouldResume {
		slog.Info("monthly traffic circuit breaker cleared, resuming Transmission torrents")
		_ = e.store.SaveState()
		e.resumeNonPausedTorrents()
	}
}

// Overview returns a full dashboard snapshot.
func (e *Engine) Overview() OverviewSnapshot {
	cfg := e.store.Config()
	now := time.Now()

	e.backendMu.RLock()
	bMode := e.backendMode
	e.backendMu.RUnlock()

	e.mu.RLock()
	upSpd := e.globalUp
	downSpd := e.globalDown
	diskUsed := e.diskUsed
	peerCount := len(e.peers)
	hist := append([]SpeedPoint(nil), e.speedHistory...)
	liveCopy := make(map[string]transmission.Torrent, len(e.live))
	for k, v := range e.live {
		liveCopy[k] = v
	}
	bOnline := e.backendOnline
	bVer := e.backendVersion
	bErr := e.backendError
	e.mu.RUnlock()

	var ov OverviewSnapshot
	ov.UploadSpeed = upSpd
	ov.DownloadSpeed = downSpd
	ov.DiskUsedBytes = diskUsed
	ov.DiskLimitBytes = int64(cfg.MaxDiskGB * bytesPerGB)
	ov.DiskPolicy = cfg.DiskPolicy
	ov.PeerCount = peerCount
	ov.SpeedHistory = hist
	ov.GlobalPTMode = cfg.GlobalPTMode
	ov.BackendMode = bMode
	ov.BackendVersion = bVer
	ov.BackendOnline = bOnline
	ov.BackendError = bErr
	ov.UptimeSec = int64(time.Since(e.startedAt).Seconds())

	e.store.ReadState(func(st *store.State) {
		ov.TotalUploaded = st.TotalUploaded
		ov.TotalDownloaded = st.TotalDownloaded
		ov.TorrentCount = len(st.Torrents)
		ov.TrackerCount = len(st.CachedTrackers)
		ov.TrackerLastSync = st.TrackerLastSync
		ov.TrackerLastError = st.TrackerLastError
		ov.RSSLastSync = st.RSSLastSync
		ov.RSSLastError = st.RSSLastError
		ov.Monthly = MonthlySnapshot{
			CycleStart:      st.Monthly.CycleStart,
			NextReset:       store.NextReset(now, cfg.MonthlyResetDay),
			Uploaded:        st.Monthly.Uploaded,
			Downloaded:      st.Monthly.Downloaded,
			Total:           st.Monthly.Uploaded + st.Monthly.Downloaded,
			UploadLimit:     int64(cfg.MonthlyUploadLimitGB * bytesPerGB),
			DownloadLimit:   int64(cfg.MonthlyDownloadLimitGB * bytesPerGB),
			TotalLimit:      int64(cfg.MonthlyTotalLimitGB * bytesPerGB),
			Tripped:         st.Monthly.Tripped,
			TrippedReason:   st.Monthly.TrippedReason,
			MonthlyResetDay: cfg.MonthlyResetDay,
		}

		for ih, r := range st.Torrents {
			if r.Paused || st.Monthly.Tripped {
				ov.PausedCount++
				continue
			}
			lt, ok := liveCopy[ih]
			if !ok || lt.Status == transmission.StatusStopped {
				ov.PausedCount++
				continue
			}
			ov.ActiveCount++
			if lt.Status == transmission.StatusSeed || lt.Status == transmission.StatusSeedWait || (lt.SizeWhenDone > 0 && lt.LeftUntilDone == 0) {
				ov.SeedingCount++
			} else {
				ov.DownloadingCount++
			}
		}
	})

	return ov
}

// Torrents returns the current list of all managed torrents.
func (e *Engine) Torrents() []TorrentSnapshot {
	cfg := e.store.Config()
	now := time.Now()

	e.mu.RLock()
	liveCopy := make(map[string]transmission.Torrent, len(e.live))
	for k, v := range e.live {
		liveCopy[k] = v
	}
	e.mu.RUnlock()

	var list []TorrentSnapshot
	e.store.ReadState(func(st *store.State) {
		for ih, r := range st.Torrents {
			snap := TorrentSnapshot{
				InfoHash:        ih,
				Name:            r.Name,
				Source:          r.Source,
				TotalSize:       r.TotalSize,
				UploadedBytes:   r.UploadedBytes,
				DownloadedBytes: r.DownloadedBytes,
				ShareRatio:      TorrentShareRatio(r),
				AddedAt:         r.AddedAt,
				CompletedAt:     r.CompletedAt,
				LastUploadAt:    r.LastUploadAt,
				Paused:          r.Paused,
				Private:         r.Private,
			}

			evictable, reason := IsEvictable(r, cfg, now)
			snap.Protected = !evictable
			snap.ProtectReason = reason

			lt, hasLive := liveCopy[ih]
			if hasLive {
				if lt.TotalSize > 0 {
					snap.TotalSize = lt.TotalSize
				} else if lt.SizeWhenDone > 0 {
					snap.TotalSize = lt.SizeWhenDone
				}
				if lt.SizeWhenDone > 0 && lt.LeftUntilDone >= 0 && lt.SizeWhenDone >= lt.LeftUntilDone {
					snap.CompletedBytes = lt.SizeWhenDone - lt.LeftUntilDone
				} else {
					snap.CompletedBytes = lt.HaveValid
				}
				snap.Progress = lt.PercentDone
				if snap.Progress == 0 && snap.TotalSize > 0 && snap.CompletedBytes > 0 {
					snap.Progress = float64(snap.CompletedBytes) / float64(snap.TotalSize)
				}
				snap.UploadSpeed = lt.RateUpload
				snap.DownloadSpeed = lt.RateDownload
				snap.PeerCount = lt.PeersConnected
				snap.Seeders = lt.PeersSendingToUs
				if lt.IsPrivate {
					snap.Private = true
				}
			} else if r.CompletedAt != nil {
				snap.CompletedBytes = r.TotalSize
				snap.Progress = 1
			}

			switch {
			case st.Monthly.Tripped:
				snap.Status = "monthly_limit"
			case r.Paused || !hasLive || lt.Status == transmission.StatusStopped:
				snap.Status = "paused"
			case lt.MetadataPercentComplete < 1 && lt.SizeWhenDone == 0:
				snap.Status = "metadata"
			case lt.Status == transmission.StatusSeed || lt.Status == transmission.StatusSeedWait || (lt.SizeWhenDone > 0 && lt.LeftUntilDone == 0):
				snap.Status = "seeding"
			default:
				snap.Status = "downloading"
			}

			list = append(list, snap)
		}
	})

	sort.Slice(list, func(i, j int) bool {
		return list[i].AddedAt.After(list[j].AddedAt)
	})
	return list
}

// Peers returns the latest snapshot of all connected peers reported by Transmission.
func (e *Engine) Peers() []PeerSnapshot {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]PeerSnapshot, len(e.peers))
	copy(out, e.peers)
	return out
}
