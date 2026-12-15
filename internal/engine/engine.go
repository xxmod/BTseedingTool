package engine

import (
	"bytes"
	"context"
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
	"strings"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"golang.org/x/time/rate"

	"btseeder/internal/config"
	"btseeder/internal/store"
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

type torrentRuntime struct {
	t           *torrent.Torrent
	prevUp      int64
	prevDown    int64
	upSpeed     int64
	downSpeed   int64
	lastSampled time.Time
}

type peerPrev struct {
	up   int64
	down int64
	at   time.Time
}

// Engine wraps anacrolix/torrent with rate limiting, peer telemetry, disk quota protection, and monthly circuit breaker.
type Engine struct {
	store       *store.Store
	opts        Options
	clientMu    sync.RWMutex
	client      *torrent.Client
	clientPT    bool
	fileStorage storage.ClientImplCloser
	httpClient  *http.Client

	uploadLimiter   *rate.Limiter
	downloadLimiter *rate.Limiter

	startedAt time.Time
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup

	mu           sync.RWMutex
	active       map[string]*torrentRuntime
	peerPrevs    map[string]peerPrev
	peers        []PeerSnapshot
	speedHistory []SpeedPoint
	globalUp     int64
	globalDown   int64
	diskUsed     int64
	torrentDisk  map[string]int64
	lastDiskScan time.Time
	lastPersist  time.Time
}

// Options configures optional low-level engine overrides (primarily for testing).
type Options struct {
	DisableNetwork bool
}

// New initializes the embedded BitTorrent client and starts background telemetry.
func New(st *store.Store) (*Engine, error) {
	return NewWithOptions(st, Options{})
}

// NewWithOptions initializes the embedded BitTorrent client with optional overrides.
func NewWithOptions(st *store.Store, opts Options) (*Engine, error) {
	cfg := st.Config()

	upLim := rate.NewLimiter(rate.Inf, 0)
	downLim := rate.NewLimiter(rate.Inf, 0)
	applyLimiter(upLim, cfg.UploadLimitKB)
	applyLimiter(downLim, cfg.DownloadLimitKB)

	pc, err := storage.NewBoltPieceCompletion(st.DataDir())
	if err != nil {
		slog.Warn("bolt piece completion unavailable, falling back to memory", "err", err)
		pc = storage.NewMapPieceCompletion()
	}

	downloadDir := cfg.DownloadDir
	fileStorage := storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir: downloadDir,
		TorrentDirMaker: func(baseDir string, _ *metainfo.Info, infoHash metainfo.Hash) string {
			return filepath.Join(baseDir, infoHash.HexString())
		},
		PieceCompletion: pc,
		DisableMmap:     true,
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	cc := buildClientConfig(cfg, fileStorage, upLim, downLim, opts)

	client, err := torrent.NewClient(cc)
	if err != nil {
		_ = fileStorage.Close()
		return nil, fmt.Errorf("init torrent client: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	e := &Engine{
		store:           st,
		opts:            opts,
		client:          client,
		clientPT:        cfg.GlobalPTMode,
		fileStorage:     fileStorage,
		httpClient:      &http.Client{Timeout: 30 * time.Second},
		uploadLimiter:   upLim,
		downloadLimiter: downLim,
		startedAt:       time.Now(),
		ctx:             ctx,
		cancel:          cancel,
		active:          make(map[string]*torrentRuntime),
		peerPrevs:       make(map[string]peerPrev),
		peers:           []PeerSnapshot{},
		speedHistory:    make([]SpeedPoint, 0, maxSpeedHistory),
		torrentDisk:     make(map[string]int64),
	}

	e.refreshDiskUsage()
	e.evaluateMonthlyState(time.Now())
	e.RestoreTorrents()

	e.wg.Add(1)
	go e.sampleLoop()

	return e, nil
}

// Close gracefully stops telemetry, persists state, and shuts down the BT engine.
func (e *Engine) Close() error {
	e.cancel()
	e.wg.Wait()
	_ = e.store.SaveState()
	e.clientMu.Lock()
	var errs []error
	if e.client != nil {
		errs = e.client.Close()
	}
	e.clientMu.Unlock()
	_ = e.fileStorage.Close()
	if len(errs) > 0 {
		return errs[0]
	}
	return nil
}

// ApplyConfig applies updated runtime settings (speed limits, global PT mode, monthly circuit breaker).
func (e *Engine) ApplyConfig(cfg config.Config) {
	applyLimiter(e.uploadLimiter, cfg.UploadLimitKB)
	applyLimiter(e.downloadLimiter, cfg.DownloadLimitKB)

	e.clientMu.RLock()
	ptChanged := cfg.GlobalPTMode != e.clientPT
	e.clientMu.RUnlock()
	if ptChanged {
		if err := e.rebuildClient(cfg); err != nil {
			slog.Error("failed to rebuild BT client for global PT mode change", "global_pt_mode", cfg.GlobalPTMode, "err", err)
		}
	}

	e.evaluateMonthlyState(time.Now())
}

func (e *Engine) rebuildClient(cfg config.Config) error {
	e.dropAllActive()

	e.clientMu.Lock()
	if e.client != nil {
		_ = e.client.Close()
		e.client = nil
	}
	cc := buildClientConfig(cfg, e.fileStorage, e.uploadLimiter, e.downloadLimiter, e.opts)
	newClient, err := torrent.NewClient(cc)
	if err != nil {
		e.clientMu.Unlock()
		return err
	}
	e.client = newClient
	e.clientPT = cfg.GlobalPTMode
	e.clientMu.Unlock()

	slog.Info("rebuilt BT client", "global_pt_mode", cfg.GlobalPTMode)
	e.RestoreTorrents()
	return nil
}

func buildClientConfig(cfg config.Config, fileStorage storage.ClientImplCloser, upLim, downLim *rate.Limiter, opts Options) *torrent.ClientConfig {
	cc := torrent.NewDefaultClientConfig()
	cc.DefaultStorage = fileStorage
	cc.ListenPort = cfg.BTListenPort
	cc.Seed = true
	cc.UploadRateLimiter = upLim
	cc.DownloadRateLimiter = downLim
	cc.EstablishedConnsPerTorrent = cfg.MaxConnsPerTorrent
	halfOpen := cfg.MaxConnsPerTorrent / 2
	if halfOpen < 10 {
		halfOpen = 10
	}
	if halfOpen > 25 {
		halfOpen = 25
	}
	cc.HalfOpenConnsPerTorrent = halfOpen
	cc.TotalHalfOpenConns = 64
	cc.MaxUnverifiedBytes = 32 << 20 // 32 MiB cap for low-memory VPS
	cc.Slogger = slog.New(slog.NewTextHandler(io.Discard, nil))
	cc.HTTPProxy = http.ProxyFromEnvironment
	if cfg.GlobalPTMode {
		// Strict PT isolation: disable DHT, PEX, and periodic DHT announcements globally.
		cc.NoDHT = true
		cc.DisablePEX = true
		cc.PeriodicallyAnnounceTorrentsToDht = false
	} else {
		cc.PeriodicallyAnnounceTorrentsToDht = true
	}
	if opts.DisableNetwork {
		cc.DisableTCP = true
		cc.DisableUTP = true
		cc.NoDHT = true
		cc.NoDefaultPortForwarding = true
		cc.DisableTrackers = true
	}
	return cc
}

func (e *Engine) isPTFeed(feedID string) bool {
	if feedID == "" {
		return false
	}
	cfg := e.store.Config()
	for _, f := range cfg.RSSFeeds {
		if f.ID == feedID {
			return f.IsPT
		}
	}
	return false
}

// ResetMonthlyUsage clears the current billing cycle usage and resumes seeding if previously tripped.
func (e *Engine) ResetMonthlyUsage() error {
	cfg := e.store.Config()
	now := time.Now()
	var wasTripped bool
	err := e.store.UpdateState(true, func(st *store.State) {
		wasTripped = st.Monthly.Tripped
		st.Monthly = store.MonthlyUsage{
			CycleStart: store.CycleStart(now, cfg.MonthlyResetDay),
		}
	})
	if err != nil {
		return err
	}
	if wasTripped {
		e.RestoreTorrents()
	}
	return nil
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

var (
	hex40Re          = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
	hex64Re          = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	base32Re         = regexp.MustCompile(`^[A-Z2-7a-z]{32}$`)
	archiveDetailsRe = regexp.MustCompile(`^https?://(?:www\.)?archive\.org/details/([A-Za-z0-9._\-]+)(?:/.*)?$`)
)

// RequestOptions carries optional HTTP headers (e.g. PT site Cookie/User-Agent) for downloading .torrent files.
type RequestOptions struct {
	Cookie    string
	UserAgent string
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

// InjectTrackers hot-injects trackers into all currently active NON-PRIVATE torrents.
// Disabled completely in global PT mode, and strictly skips private (PT / IsPT feed) torrents.
func (e *Engine) InjectTrackers(trackers []string) {
	if e.store.Config().GlobalPTMode {
		return
	}
	tiers := trackersToTiers(trackers)
	if len(tiers) == 0 {
		return
	}

	privateSet := make(map[string]bool)
	e.store.ReadState(func(st *store.State) {
		for ih, r := range st.Torrents {
			if r.Private {
				privateSet[ih] = true
			}
		}
	})

	e.mu.RLock()
	torrents := make([]*torrent.Torrent, 0, len(e.active))
	for ih, rt := range e.active {
		if privateSet[ih] {
			continue
		}
		if rt.t != nil && isPrivateMetaInfo(rt.t.Info()) {
			continue
		}
		torrents = append(torrents, rt.t)
	}
	e.mu.RUnlock()

	for _, t := range torrents {
		t.AddTrackers(tiers)
	}
}

// RestoreTorrents starts all persisted non-paused torrents unless the monthly circuit breaker is tripped.
func (e *Engine) RestoreTorrents() {
	if tripped, _ := e.IsMonthlyTripped(); tripped {
		return
	}

	var recs []*store.TorrentRecord
	e.store.ReadState(func(st *store.State) {
		for _, r := range st.Torrents {
			cp := *r
			recs = append(recs, &cp)
		}
	})

	for _, r := range recs {
		if r.Paused {
			continue
		}
		if err := e.startTorrentRecord(r); err != nil {
			slog.Warn("failed to restore torrent", "hash", r.InfoHash, "name", r.Name, "err", err)
		}
	}
}

// AddTorrentBytes adds a torrent from raw .torrent file bytes.
func (e *Engine) AddTorrentBytes(raw []byte, source, feedID string) (*store.TorrentRecord, error) {
	mi, err := metainfo.Load(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("解析 .torrent 文件失败: %w", err)
	}
	info, err := mi.UnmarshalInfo()
	if err != nil {
		return nil, fmt.Errorf("解析种子元数据失败: %w", err)
	}

	ih := strings.ToLower(mi.HashInfoBytes().HexString())
	name := info.BestName()
	totalSize := info.TotalLength()
	isPriv := isPrivateMetaInfo(&info) || e.isPTFeed(feedID) || e.store.Config().GlobalPTMode

	if err := e.preAddChecks(ih, totalSize, source); err != nil {
		return nil, err
	}

	torrentFile := filepath.Join(e.store.TorrentDir(), ih+".torrent")
	if err := os.WriteFile(torrentFile, raw, 0o644); err != nil {
		return nil, fmt.Errorf("保存 .torrent 文件失败: %w", err)
	}

	now := time.Now()
	rec := &store.TorrentRecord{
		InfoHash:     ih,
		Name:         name,
		Source:       source,
		FeedID:       feedID,
		TorrentFile:  torrentFile,
		AddedAt:      now,
		LastUploadAt: now,
		Private:      isPriv,
		TotalSize:    totalSize,
	}

	if err := e.store.UpdateState(true, func(st *store.State) {
		st.Torrents[ih] = rec
	}); err != nil {
		return nil, err
	}

	if tripped, _ := e.IsMonthlyTripped(); !tripped {
		if err := e.startFromMetaInfo(mi, rec); err != nil {
			return nil, err
		}
	}

	cp := *rec
	return &cp, nil
}

// PrecheckExpectedSize validates an advertised feed item size before downloading its .torrent file.
func (e *Engine) PrecheckExpectedSize(expectedBytes int64, source string) error {
	if expectedBytes <= 0 {
		return nil
	}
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

// AddTorrentURL downloads a .torrent file from HTTP(S) and adds it.
func (e *Engine) AddTorrentURL(ctx context.Context, rawURL, source, feedID string) (*store.TorrentRecord, error) {
	return e.AddTorrentURLWithOptions(ctx, rawURL, source, feedID, RequestOptions{})
}

// AddTorrentURLWithOptions downloads a .torrent file with optional Cookie/User-Agent headers and handles magnet redirects.
func (e *Engine) AddTorrentURLWithOptions(ctx context.Context, rawURL, source, feedID string, opts RequestOptions) (*store.TorrentRecord, error) {
	parsedOrig, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("无效的种子地址: %w", err)
	}
	ua := strings.TrimSpace(opts.UserAgent)
	if ua == "" {
		ua = "BTSeeder/1.0"
	}
	cookie := strings.TrimSpace(opts.Cookie)

	var redirectedMagnet string
	client := &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if strings.EqualFold(req.URL.Scheme, "magnet") {
				redirectedMagnet = req.URL.String()
				return http.ErrUseLastResponse
			}
			if len(via) >= 10 {
				return errors.New("重定向次数过多")
			}
			req.Header.Set("User-Agent", ua)
			if cookie != "" && strings.EqualFold(req.URL.Host, parsedOrig.Host) {
				req.Header.Set("Cookie", cookie)
			}
			return nil
		},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "application/x-bittorrent, */*;q=0.8")
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if redirectedMagnet != "" {
		return e.AddMagnet(redirectedMagnet, source, feedID)
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		if loc := strings.TrimSpace(resp.Header.Get("Location")); strings.HasPrefix(strings.ToLower(loc), "magnet:") {
			return e.AddMagnet(loc, source, feedID)
		}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("下载种子失败: HTTP %d", resp.StatusCode)
	}

	// Limit .torrent metadata download to 10 MiB.
	data, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != 'd' {
		if strings.HasPrefix(strings.ToLower(string(trimmed)), "magnet:") {
			return e.AddMagnet(string(trimmed), source, feedID)
		}
		return nil, errors.New("下载内容不是有效的 .torrent 文件（站点可能返回了登录页或限流页，请检查 Cookie/Passkey）")
	}
	return e.AddTorrentBytes(data, source, feedID)
}

// AddMagnet adds a torrent from a v1, v2 (BEP 52), hybrid magnet URI, or bare infohash.
func (e *Engine) AddMagnet(magnetURI, source, feedID string) (*store.TorrentRecord, error) {
	norm, isMag := NormalizeTarget(magnetURI)
	if !isMag {
		return nil, errors.New("无效的磁力链接或 InfoHash")
	}
	m, err := metainfo.ParseMagnetV2Uri(norm)
	if err != nil {
		return nil, fmt.Errorf("无效的磁力链接: %w", err)
	}

	var ih string
	switch {
	case m.InfoHash.Ok:
		ih = strings.ToLower(m.InfoHash.Value.HexString())
	case m.V2InfoHash.Ok:
		ih = strings.ToLower(m.V2InfoHash.Value.HexString())
	default:
		return nil, errors.New("磁力链接中缺少有效的 InfoHash")
	}

	if err := e.preAddChecks(ih, 0, source); err != nil {
		return nil, err
	}

	name := m.DisplayName
	if name == "" {
		name = ih
	}

	now := time.Now()
	isPriv := e.isPTFeed(feedID) || e.store.Config().GlobalPTMode
	rec := &store.TorrentRecord{
		InfoHash:     ih,
		Name:         name,
		Source:       source,
		FeedID:       feedID,
		MagnetURI:    norm,
		AddedAt:      now,
		LastUploadAt: now,
		Private:      isPriv,
	}

	if err := e.store.UpdateState(true, func(st *store.State) {
		st.Torrents[ih] = rec
	}); err != nil {
		return nil, err
	}

	if tripped, _ := e.IsMonthlyTripped(); !tripped {
		if err := e.startTorrentRecord(rec); err != nil {
			return nil, err
		}
	}

	cp := *rec
	return &cp, nil
}

// PauseTorrent stops a running torrent while keeping its files and metadata.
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
	e.dropActive(ih)
	return nil
}

// ResumeTorrent clears the manual pause flag and restarts the torrent if not blocked by monthly limit.
func (e *Engine) ResumeTorrent(infoHash string) error {
	ih := strings.ToLower(strings.TrimSpace(infoHash))
	var rec *store.TorrentRecord
	err := e.store.UpdateState(true, func(st *store.State) {
		if r, ok := st.Torrents[ih]; ok {
			r.Paused = false
			cp := *r
			rec = &cp
		}
	})
	if err != nil {
		return err
	}
	if rec == nil {
		return errors.New("未找到该种子")
	}
	if tripped, _ := e.IsMonthlyTripped(); tripped {
		return ErrMonthlyLimitTripped
	}
	return e.startTorrentRecord(rec)
}

// RemoveTorrent stops and removes a torrent from state, optionally deleting local downloaded files.
func (e *Engine) RemoveTorrent(infoHash string, deleteFiles bool) error {
	ih := strings.ToLower(strings.TrimSpace(infoHash))
	e.dropActive(ih)

	var torrentFile string
	err := e.store.UpdateState(true, func(st *store.State) {
		if r, ok := st.Torrents[ih]; ok {
			torrentFile = r.TorrentFile
			delete(st.Torrents, ih)
		}
	})
	if err != nil {
		return err
	}

	if torrentFile != "" {
		_ = os.Remove(torrentFile)
	}
	if deleteFiles {
		cfg := e.store.Config()
		_ = os.RemoveAll(filepath.Join(cfg.DownloadDir, ih))
		e.refreshDiskUsage()
	}
	return nil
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

	// Handle disk quota & max active torrents before adding.
	if knownSize > 0 {
		if err := e.ensureDiskSpace(knownSize, source == "rss"); err != nil {
			return err
		}
	}

	if source == "rss" && cfg.MaxActiveTorrents > 0 && count >= cfg.MaxActiveTorrents {
		// In rolling mode, try to evict one eligible torrent to make room.
		if cfg.DiskPolicy == config.DiskPolicyRolling {
			evicted := e.evictOneEligible()
			if !evicted {
				return ErrMaxTorrentsReached
			}
		} else {
			return ErrMaxTorrentsReached
		}
	}
	return nil
}

func (e *Engine) ensureDiskSpace(needSize int64, allowAutoEvict bool) error {
	cfg := e.store.Config()
	if cfg.MaxDiskGB <= 0 || needSize <= 0 {
		return nil
	}
	maxBytes := int64(cfg.MaxDiskGB * bytesPerGB)
	if needSize > maxBytes {
		return ErrTorrentTooLarge
	}

	projected := e.projectedDiskBytes()
	if projected+needSize <= maxBytes {
		return nil
	}

	deficit := (projected + needSize) - maxBytes
	if !allowAutoEvict || cfg.DiskPolicy == config.DiskPolicyStop {
		return ErrDiskQuotaFull
	}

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

	candidates, ok := SelectEvictionCandidates(records, diskMap, cfg, time.Now(), deficit)
	if !ok {
		return ErrDiskProtectedFull
	}
	for _, cand := range candidates {
		slog.Info("rolling eviction removing eligible torrent", "hash", cand.InfoHash, "name", cand.Name)
		_ = e.RemoveTorrent(cand.InfoHash, true)
	}
	return nil
}

func (e *Engine) evictOneEligible() bool {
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
		return false
	}
	slog.Info("rolling eviction freeing torrent slot", "hash", cands[0].InfoHash, "name", cands[0].Name)
	_ = e.RemoveTorrent(cands[0].InfoHash, true)
	return true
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

func (e *Engine) startTorrentRecord(rec *store.TorrentRecord) error {
	e.mu.RLock()
	_, running := e.active[rec.InfoHash]
	e.mu.RUnlock()
	if running {
		return nil
	}

	if rec.TorrentFile != "" {
		if mi, err := metainfo.LoadFromFile(rec.TorrentFile); err == nil {
			return e.startFromMetaInfo(mi, rec)
		}
	}

	if rec.MagnetURI != "" {
		e.clientMu.RLock()
		cl := e.client
		e.clientMu.RUnlock()
		if cl == nil {
			return errors.New("BT 引擎未就绪")
		}
		t, err := cl.AddMagnet(rec.MagnetURI)
		if err != nil {
			return err
		}
		e.registerActive(rec.InfoHash, t)
		if !rec.Private && !e.store.Config().GlobalPTMode {
			e.injectCachedTrackers(t)
		}
		go e.waitMagnetInfo(rec.InfoHash, rec.Source, t)
		return nil
	}

	return errors.New("缺少种子文件或磁力链接，无法启动")
}

func (e *Engine) startFromMetaInfo(mi *metainfo.MetaInfo, rec *store.TorrentRecord) error {
	e.clientMu.RLock()
	cl := e.client
	e.clientMu.RUnlock()
	if cl == nil {
		return errors.New("BT 引擎未就绪")
	}
	t, err := cl.AddTorrent(mi)
	if err != nil {
		return err
	}
	e.registerActive(rec.InfoHash, t)
	info, _ := mi.UnmarshalInfo()
	if !rec.Private && !isPrivateMetaInfo(&info) && !e.store.Config().GlobalPTMode {
		e.injectCachedTrackers(t)
	}
	t.DownloadAll()
	return nil
}

func isPrivateMetaInfo(info *metainfo.Info) bool {
	return info != nil && info.Private != nil && *info.Private
}

func (e *Engine) registerActive(ih string, t *torrent.Torrent) {
	st := t.Stats()
	e.mu.Lock()
	e.active[ih] = &torrentRuntime{
		t:           t,
		prevUp:      st.BytesWritten.Int64(),
		prevDown:    st.BytesRead.Int64(),
		lastSampled: time.Now(),
	}
	e.mu.Unlock()
}

func (e *Engine) dropActive(ih string) {
	e.mu.Lock()
	rt, ok := e.active[ih]
	if ok {
		delete(e.active, ih)
	}
	e.mu.Unlock()
	if ok && rt.t != nil {
		rt.t.Drop()
	}
}

func (e *Engine) dropAllActive() {
	e.mu.Lock()
	list := make([]*torrent.Torrent, 0, len(e.active))
	for ih, rt := range e.active {
		list = append(list, rt.t)
		delete(e.active, ih)
	}
	e.peers = []PeerSnapshot{}
	e.peerPrevs = make(map[string]peerPrev)
	e.globalUp = 0
	e.globalDown = 0
	e.mu.Unlock()

	for _, t := range list {
		if t != nil {
			t.Drop()
		}
	}
}

func (e *Engine) waitMagnetInfo(ih, source string, t *torrent.Torrent) {
	timer := time.NewTimer(5 * time.Minute)
	defer timer.Stop()

	select {
	case <-e.ctx.Done():
		return
	case <-t.Closed():
		return
	case <-timer.C:
		if source == "rss" {
			slog.Warn("magnet metadata timeout for rss torrent, removing", "hash", ih)
			_ = e.RemoveTorrent(ih, true)
		}
		return
	case <-t.GotInfo():
	}

	info := t.Info()
	if info == nil {
		return
	}

	totalSize := info.TotalLength()
	cfg := e.store.Config()
	if source == "rss" {
		if cfg.MaxTorrentSizeGB > 0 && totalSize > int64(cfg.MaxTorrentSizeGB*bytesPerGB) {
			slog.Info("magnet torrent exceeds max single torrent size, dropping", "hash", ih, "size", totalSize)
			_ = e.RemoveTorrent(ih, true)
			return
		}
		if err := e.ensureDiskSpace(totalSize, true); err != nil {
			slog.Info("magnet torrent skipped due to disk quota/protection", "hash", ih, "err", err)
			_ = e.RemoveTorrent(ih, true)
			return
		}
	}

	// Persist .torrent file for instant restarts.
	mi := t.Metainfo()
	var buf bytes.Buffer
	torrentPath := filepath.Join(e.store.TorrentDir(), ih+".torrent")
	if err := mi.Write(&buf); err == nil {
		_ = os.WriteFile(torrentPath, buf.Bytes(), 0o644)
	}

	_ = e.store.UpdateState(true, func(st *store.State) {
		if r, ok := st.Torrents[ih]; ok {
			r.Name = info.BestName()
			r.TotalSize = totalSize
			r.TorrentFile = torrentPath
			if isPrivateMetaInfo(info) {
				r.Private = true
			}
		}
	})

	if tripped, _ := e.IsMonthlyTripped(); !tripped {
		t.DownloadAll()
	}
}

func (e *Engine) injectCachedTrackers(t *torrent.Torrent) {
	if e.store.Config().GlobalPTMode {
		return
	}
	var trackers []string
	e.store.ReadState(func(st *store.State) {
		trackers = append(trackers, st.CachedTrackers...)
	})
	if tiers := trackersToTiers(trackers); len(tiers) > 0 {
		t.AddTrackers(tiers)
	}
}

func (e *Engine) sampleLoop() {
	defer e.wg.Done()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-e.ctx.Done():
			return
		case now := <-ticker.C:
			e.sampleOnce(now)
		}
	}
}

func (e *Engine) sampleOnce(now time.Time) {
	e.mu.Lock()
	activeCopy := make(map[string]*torrentRuntime, len(e.active))
	for k, v := range e.active {
		activeCopy[k] = v
	}
	e.mu.Unlock()

	var totalUpDelta, totalDownDelta int64
	var globalUpSpeed, globalDownSpeed int64

	type deltaUpdate struct {
		upDelta   int64
		downDelta int64
		completed bool
		totalSize int64
		name      string
	}
	updates := make(map[string]deltaUpdate, len(activeCopy))
	nextPeerPrevs := make(map[string]peerPrev)
	peers := make([]PeerSnapshot, 0, 32)

	e.mu.RLock()
	oldPeerPrevs := e.peerPrevs
	e.mu.RUnlock()

	for ih, rt := range activeCopy {
		t := rt.t
		if t == nil {
			continue
		}
		st := t.Stats()
		curUp := st.BytesWritten.Int64()
		curDown := st.BytesRead.Int64()

		elapsed := now.Sub(rt.lastSampled).Seconds()
		if elapsed < 0.2 {
			elapsed = 1
		}

		dUp := curUp - rt.prevUp
		if dUp < 0 {
			dUp = 0
		}
		dDown := curDown - rt.prevDown
		if dDown < 0 {
			dDown = 0
		}

		rt.prevUp = curUp
		rt.prevDown = curDown
		rt.upSpeed = int64(float64(dUp) / elapsed)
		rt.downSpeed = int64(float64(dDown) / elapsed)
		rt.lastSampled = now

		totalUpDelta += dUp
		totalDownDelta += dDown
		globalUpSpeed += rt.upSpeed
		globalDownSpeed += rt.downSpeed

		upd := deltaUpdate{
			upDelta:   dUp,
			downDelta: dDown,
		}
		tName := ih
		numPieces := 0
		if info := t.Info(); info != nil {
			tName = info.BestName()
			upd.name = tName
			upd.totalSize = info.TotalLength()
			numPieces = t.NumPieces()
			if t.Length() > 0 && t.BytesCompleted() >= t.Length() {
				upd.completed = true
			}
		}
		updates[ih] = upd

		// Sample all connected peers on this torrent.
		for _, pc := range t.PeerConns() {
			if pc == nil || pc.RemoteAddr == nil {
				continue
			}
			addr := pc.RemoteAddr.String()
			key := ih + "|" + addr
			ps := pc.Stats()
			pUp := ps.BytesWritten.Int64()
			pDown := ps.BytesRead.Int64()

			var pUpSpd, pDownSpd int64
			if prev, ok := oldPeerPrevs[key]; ok {
				dt := now.Sub(prev.at).Seconds()
				if dt >= 0.2 {
					if d := pUp - prev.up; d > 0 {
						pUpSpd = int64(float64(d) / dt)
					}
					if d := pDown - prev.down; d > 0 {
						pDownSpd = int64(float64(d) / dt)
					}
				}
			}
			nextPeerPrevs[key] = peerPrev{up: pUp, down: pDown, at: now}

			var prog float64
			if numPieces > 0 {
				prog = float64(ps.RemotePieceCount) / float64(numPieces)
				if prog > 1 {
					prog = 1
				}
			}
			extClient, _ := pc.PeerClientName.Load().(string)
			peers = append(peers, PeerSnapshot{
				Key:           key,
				RemoteAddr:    addr,
				Client:        ParsePeerClient(extClient, pc.PeerID),
				Network:       pc.Network,
				TorrentHash:   ih,
				TorrentName:   tName,
				UploadSpeed:   pUpSpd,
				DownloadSpeed: pDownSpd,
				Uploaded:      pUp,
				Downloaded:    pDown,
				Progress:      prog,
			})
		}
	}

	sort.Slice(peers, func(i, j int) bool {
		if peers[i].UploadSpeed != peers[j].UploadSpeed {
			return peers[i].UploadSpeed > peers[j].UploadSpeed
		}
		if peers[i].DownloadSpeed != peers[j].DownloadSpeed {
			return peers[i].DownloadSpeed > peers[j].DownloadSpeed
		}
		return peers[i].Uploaded > peers[j].Uploaded
	})

	// Update in-memory telemetry & speed ring buffer.
	e.mu.Lock()
	e.globalUp = globalUpSpeed
	e.globalDown = globalDownSpeed
	e.peerPrevs = nextPeerPrevs
	e.peers = peers
	e.speedHistory = append(e.speedHistory, SpeedPoint{
		Timestamp: now.Unix(),
		UpSpeed:   globalUpSpeed,
		DownSpeed: globalDownSpeed,
	})
	if len(e.speedHistory) > maxSpeedHistory {
		e.speedHistory = e.speedHistory[len(e.speedHistory)-maxSpeedHistory:]
	}
	needDiskScan := now.Sub(e.lastDiskScan) >= 15*time.Second
	needPersist := now.Sub(e.lastPersist) >= 15*time.Second
	if needPersist {
		e.lastPersist = now
	}
	e.mu.Unlock()

	if totalUpDelta > 0 || totalDownDelta > 0 || len(updates) > 0 {
		_ = e.store.UpdateState(needPersist, func(st *store.State) {
			st.TotalUploaded += totalUpDelta
			st.TotalDownloaded += totalDownDelta
			st.Monthly.Uploaded += totalUpDelta
			st.Monthly.Downloaded += totalDownDelta
			for ih, u := range updates {
				r, ok := st.Torrents[ih]
				if !ok {
					continue
				}
				r.UploadedBytes += u.upDelta
				r.DownloadedBytes += u.downDelta
				if u.upDelta > 0 {
					r.LastUploadAt = now
				}
				if u.name != "" {
					r.Name = u.name
				}
				if u.totalSize > 0 {
					r.TotalSize = u.totalSize
				}
				if u.completed && r.CompletedAt == nil {
					tCopy := now
					r.CompletedAt = &tCopy
				}
			}
		})
	} else if needPersist {
		_ = e.store.SaveState()
	}

	if needDiskScan {
		e.refreshDiskUsage()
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
		// Roll over billing cycle automatically on reset day.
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
		slog.Warn("monthly traffic limit reached, stopping all torrents", "reason", reason)
		_ = e.store.SaveState()
		e.dropAllActive()
	} else if shouldResume {
		slog.Info("monthly traffic circuit breaker cleared, resuming torrents")
		_ = e.store.SaveState()
		e.RestoreTorrents()
	}
}

func (e *Engine) refreshDiskUsage() {
	cfg := e.store.Config()
	entries, err := os.ReadDir(cfg.DownloadDir)
	torrentSizes := make(map[string]int64)
	var total int64
	if err == nil {
		for _, ent := range entries {
			p := filepath.Join(cfg.DownloadDir, ent.Name())
			if ent.IsDir() {
				sz := DirSizeBytes(p)
				torrentSizes[strings.ToLower(ent.Name())] = sz
				total += sz
			} else if info, err := ent.Info(); err == nil {
				total += info.Size()
			}
		}
	}
	e.mu.Lock()
	e.diskUsed = total
	e.torrentDisk = torrentSizes
	e.lastDiskScan = time.Now()
	e.mu.Unlock()
}

// Overview returns a full dashboard snapshot.
func (e *Engine) Overview() OverviewSnapshot {
	cfg := e.store.Config()
	now := time.Now()

	e.mu.RLock()
	upSpd := e.globalUp
	downSpd := e.globalDown
	diskUsed := e.diskUsed
	peerCount := len(e.peers)
	hist := append([]SpeedPoint(nil), e.speedHistory...)
	activeMap := make(map[string]*torrentRuntime, len(e.active))
	for k, v := range e.active {
		activeMap[k] = v
	}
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
			rt, ok := activeMap[ih]
			if !ok {
				ov.PausedCount++
				continue
			}
			ov.ActiveCount++
			if rt.t.Info() != nil && rt.t.Length() > 0 && rt.t.BytesCompleted() >= rt.t.Length() {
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
	activeMap := make(map[string]*torrentRuntime, len(e.active))
	for k, v := range e.active {
		activeMap[k] = v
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

			if st.Monthly.Tripped {
				snap.Status = "monthly_limit"
				if r.CompletedAt != nil {
					snap.CompletedBytes = r.TotalSize
					snap.Progress = 1
				}
			} else if r.Paused {
				snap.Status = "paused"
				if r.CompletedAt != nil {
					snap.CompletedBytes = r.TotalSize
					snap.Progress = 1
				}
			} else if rt, ok := activeMap[ih]; ok && rt.t != nil {
				ts := rt.t.Stats()
				snap.UploadSpeed = rt.upSpeed
				snap.DownloadSpeed = rt.downSpeed
				snap.PeerCount = ts.ActivePeers
				snap.Seeders = ts.ConnectedSeeders
				if rt.t.Info() == nil {
					snap.Status = "metadata"
				} else {
					snap.TotalSize = rt.t.Length()
					snap.CompletedBytes = rt.t.BytesCompleted()
					if snap.TotalSize > 0 {
						snap.Progress = float64(snap.CompletedBytes) / float64(snap.TotalSize)
					}
					if snap.TotalSize > 0 && snap.CompletedBytes >= snap.TotalSize {
						snap.Status = "seeding"
					} else {
						snap.Status = "downloading"
					}
				}
			} else {
				snap.Status = "paused"
			}

			list = append(list, snap)
		}
	})

	sort.Slice(list, func(i, j int) bool {
		return list[i].AddedAt.After(list[j].AddedAt)
	})
	return list
}

// Peers returns the latest snapshot of all connected peers.
func (e *Engine) Peers() []PeerSnapshot {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]PeerSnapshot, len(e.peers))
	copy(out, e.peers)
	return out
}

func applyLimiter(l *rate.Limiter, kbPerSec int64) {
	if kbPerSec <= 0 {
		l.SetLimit(rate.Inf)
		l.SetBurst(0)
		return
	}
	bps := float64(kbPerSec * 1024)
	burst := int(bps / 2)
	if burst < 64*1024 {
		burst = 64 * 1024 // must exceed 16KiB chunk size for anacrolix/torrent
	}
	if burst > 4*1024*1024 {
		burst = 4 * 1024 * 1024
	}
	l.SetLimit(rate.Limit(bps))
	l.SetBurst(burst)
}

func trackersToTiers(urls []string) [][]string {
	limit := len(urls)
	if limit > maxInjectTrackers {
		limit = maxInjectTrackers
	}
	tiers := make([][]string, 0, limit)
	for i := 0; i < limit; i++ {
		u := strings.TrimSpace(urls[i])
		if u != "" {
			tiers = append(tiers, []string{u})
		}
	}
	return tiers
}
