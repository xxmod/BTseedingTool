package tracker

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"btseeder/internal/store"
)

// Injector receives updated tracker lists and applies them to active torrents.
type Injector interface {
	InjectTrackers(trackers []string)
}

// SyncResult summarizes a tracker sync run.
type SyncResult struct {
	TotalCount   int       `json:"total_count"`
	FetchedCount int       `json:"fetched_count"`
	SyncedAt     time.Time `json:"synced_at"`
	Errors       []string  `json:"errors,omitempty"`
}

// Manager handles scheduled and on-demand tracker list synchronization.
type Manager struct {
	store      *store.Store
	injector   Injector
	httpClient *http.Client

	mu      sync.Mutex
	syncing bool
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

func NewManager(st *store.Store, inj Injector) *Manager {
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{
		store:    st,
		injector: inj,
		httpClient: &http.Client{
			Timeout: 20 * time.Second,
		},
		ctx:    ctx,
		cancel: cancel,
	}
}

// Start launches the background periodic sync loop.
func (m *Manager) Start() {
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		// Sync shortly after boot unless global PT mode is active.
		select {
		case <-m.ctx.Done():
			return
		case <-time.After(2 * time.Second):
			if !m.store.Config().GlobalPTMode {
				_, _ = m.SyncNow(m.ctx)
			}
		}

		for {
			cfg := m.store.Config()
			interval := time.Duration(cfg.TrackerSyncHours) * time.Hour
			if interval < time.Hour {
				interval = time.Hour
			}
			timer := time.NewTimer(interval)
			select {
			case <-m.ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
				if !m.store.Config().GlobalPTMode {
					_, _ = m.SyncNow(m.ctx)
				}
			}
		}
	}()
}

// Stop terminates the background loop.
func (m *Manager) Stop() {
	m.cancel()
	m.wg.Wait()
}

// SyncNow fetches enabled presets and custom URLs, merges manual trackers, persists and hot-injects them.
func (m *Manager) SyncNow(ctx context.Context) (SyncResult, error) {
	m.mu.Lock()
	if m.syncing {
		m.mu.Unlock()
		return SyncResult{}, fmt.Errorf("Tracker 列表正在同步中")
	}
	m.syncing = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.syncing = false
		m.mu.Unlock()
	}()

	cfg := m.store.Config()
	if cfg.GlobalPTMode {
		return SyncResult{}, fmt.Errorf("已启用全局 PT 模式，已禁止拉取和注入公共 Tracker")
	}
	seen := make(map[string]struct{})
	merged := make([]string, 0, 128)
	addUnique := func(list []string) int {
		added := 0
		for _, raw := range list {
			u := normalizeTrackerURL(raw)
			if u == "" {
				continue
			}
			if _, ok := seen[u]; ok {
				continue
			}
			seen[u] = struct{}{}
			merged = append(merged, u)
			added++
		}
		return added
	}

	// Manual trackers take highest priority.
	addUnique(cfg.ManualTrackers)

	var errs []string
	fetchedRemote := 0
	attemptedRemote := 0

	for _, preset := range cfg.TrackerPresets {
		if !preset.Enabled {
			continue
		}
		attemptedRemote++
		list, err := m.fetchWithFallback(ctx, preset.URLs)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", preset.Name, err))
			continue
		}
		fetchedRemote += addUnique(list)
	}

	for _, rawURL := range cfg.CustomTrackerURLs {
		rawURL = strings.TrimSpace(rawURL)
		if rawURL == "" {
			continue
		}
		attemptedRemote++
		list, err := m.fetchSingle(ctx, rawURL)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", rawURL, err))
			continue
		}
		fetchedRemote += addUnique(list)
	}

	// If remote fetches all failed, keep existing cached trackers alongside manual ones.
	if attemptedRemote > 0 && fetchedRemote == 0 {
		m.store.ReadState(func(st *store.State) {
			addUnique(st.CachedTrackers)
		})
	}

	now := time.Now()
	errText := strings.Join(errs, "; ")
	_ = m.store.UpdateState(true, func(st *store.State) {
		st.CachedTrackers = merged
		st.TrackerLastSync = now
		st.TrackerLastError = errText
	})

	if m.injector != nil && len(merged) > 0 {
		m.injector.InjectTrackers(merged)
	}

	slog.Info("tracker sync finished", "total", len(merged), "remote_fetched", fetchedRemote, "errors", len(errs))
	return SyncResult{
		TotalCount:   len(merged),
		FetchedCount: fetchedRemote,
		SyncedAt:     now,
		Errors:       errs,
	}, nil
}

func (m *Manager) fetchWithFallback(ctx context.Context, urls []string) ([]string, error) {
	var lastErr error
	for _, u := range urls {
		list, err := m.fetchSingle(ctx, u)
		if err == nil && len(list) > 0 {
			return list, nil
		}
		if err != nil {
			lastErr = err
		} else {
			lastErr = fmt.Errorf("列表为空 (%s)", u)
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("未配置订阅地址")
	}
	return nil, lastErr
}

func (m *Manager) fetchSingle(ctx context.Context, rawURL string) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "BTSeeder/1.0")
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return ParseTrackerList(io.LimitReader(resp.Body, 4<<20)), nil
}

// ParseTrackerList extracts valid tracker URLs from newline-delimited text.
func ParseTrackerList(r io.Reader) []string {
	var out []string
	seen := make(map[string]struct{})
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			continue
		}
		if u := normalizeTrackerURL(line); u != "" {
			if _, ok := seen[u]; !ok {
				seen[u] = struct{}{}
				out = append(out, u)
			}
		}
	}
	return out
}

func normalizeTrackerURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "udp", "ws", "wss":
		return raw
	default:
		return ""
	}
}
