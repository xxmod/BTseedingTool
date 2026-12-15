package rss

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"btseeder/internal/config"
	"btseeder/internal/engine"
	"btseeder/internal/store"
)

// TorrentAdder abstracts the engine methods needed by the RSS fetcher.
type TorrentAdder interface {
	IsMonthlyTripped() (bool, string)
	PrecheckExpectedSize(expectedBytes int64, source string) error
	AddMagnet(magnetURI, source, feedID string) (*store.TorrentRecord, error)
	AddTorrentURLWithOptions(ctx context.Context, rawURL, source, feedID string, opts engine.RequestOptions) (*store.TorrentRecord, error)
}

// SyncResult summarizes an RSS fetch run.
type SyncResult struct {
	AddedCount   int       `json:"added_count"`
	SkippedCount int       `json:"skipped_count"`
	SyncedAt     time.Time `json:"synced_at"`
	Errors       []string  `json:"errors,omitempty"`
}

// Fetcher periodically polls enabled RSS/Atom/JSON/HTML feeds for torrents.
type Fetcher struct {
	store *store.Store
	adder TorrentAdder

	mu      sync.Mutex
	syncing bool
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

func NewFetcher(st *store.Store, adder TorrentAdder) *Fetcher {
	ctx, cancel := context.WithCancel(context.Background())
	return &Fetcher{
		store:  st,
		adder:  adder,
		ctx:    ctx,
		cancel: cancel,
	}
}

// Start begins periodic feed polling.
func (f *Fetcher) Start() {
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		// Wait briefly on boot so trackers have synced first.
		select {
		case <-f.ctx.Done():
			return
		case <-time.After(10 * time.Second):
			if f.store.Config().RSSEnabled {
				_, _ = f.SyncNow(f.ctx)
			}
		}

		for {
			cfg := f.store.Config()
			interval := time.Duration(cfg.RSSIntervalMinutes) * time.Minute
			if interval < 5*time.Minute {
				interval = 5 * time.Minute
			}
			timer := time.NewTimer(interval)
			select {
			case <-f.ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
				if f.store.Config().RSSEnabled {
					_, _ = f.SyncNow(f.ctx)
				}
			}
		}
	}()
}

// Stop terminates background feed polling.
func (f *Fetcher) Stop() {
	f.cancel()
	f.wg.Wait()
}

// SyncNow polls all enabled feeds immediately.
func (f *Fetcher) SyncNow(ctx context.Context) (SyncResult, error) {
	f.mu.Lock()
	if f.syncing {
		f.mu.Unlock()
		return SyncResult{}, errors.New("订阅源正在拉取中，请稍候")
	}
	f.syncing = true
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.syncing = false
		f.mu.Unlock()
	}()

	now := time.Now()
	if tripped, reason := f.adder.IsMonthlyTripped(); tripped {
		res := SyncResult{
			SyncedAt: now,
			Errors:   []string{"月流量熔断中，已跳过自动拉新: " + reason},
		}
		_ = f.store.UpdateState(true, func(st *store.State) {
			st.RSSLastSync = now
			st.RSSLastError = res.Errors[0]
		})
		return res, nil
	}

	cfg := f.store.Config()
	maxAdd := cfg.RSSMaxAddPerSync
	if maxAdd <= 0 {
		maxAdd = 3
	}

	var added, skipped int
	var errs []string

	type candidate struct {
		feed config.RSSFeed
		item FeedItem
	}
	candidates := make([]candidate, 0, 32)
	seenInBatch := make(map[string]struct{})

	for _, feed := range cfg.RSSFeeds {
		if !feed.Enabled || strings.TrimSpace(feed.URL) == "" {
			continue
		}

		items, err := f.fetchFeed(ctx, feed)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", feed.Name, err))
			continue
		}

		for _, item := range items {
			if f.isSeen(item.DedupeKey) {
				skipped++
				continue
			}
			if _, dup := seenInBatch[item.DedupeKey]; dup {
				continue
			}
			seenInBatch[item.DedupeKey] = struct{}{}

			if !MatchesPeerFilter(item, cfg.RSSMinSeeders, cfg.RSSMinLeechers, cfg.RSSMaxSeeders) {
				skipped++
				continue
			}

			// Fast-reject oversized items advertised in feed metadata before ranking/downloading.
			if item.ExpectedSize > 0 {
				if preErr := f.adder.PrecheckExpectedSize(item.ExpectedSize, "rss"); preErr != nil {
					if errors.Is(preErr, engine.ErrTorrentTooLarge) {
						f.markSeen(item.DedupeKey)
						skipped++
						continue
					}
					if errors.Is(preErr, engine.ErrMonthlyLimitTripped) {
						errs = append(errs, preErr.Error())
						break
					}
				}
			}

			candidates = append(candidates, candidate{feed: feed, item: item})
		}
	}

	if cfg.RSSPrioritizePeers && len(candidates) > 1 {
		sort.SliceStable(candidates, func(i, j int) bool {
			ti, si := itemPriority(candidates[i].item)
			tj, sj := itemPriority(candidates[j].item)
			if ti != tj {
				return ti > tj
			}
			if si != sj {
				return si > sj
			}
			return false
		})
	}

	for _, cand := range candidates {
		if added >= maxAdd {
			break
		}
		feed := cand.feed
		item := cand.item
		reqOpts := engine.RequestOptions{
			Cookie:    feed.Cookie,
			UserAgent: feed.UserAgent,
		}

		var addErr error
		if item.IsMagnet {
			_, addErr = f.adder.AddMagnet(item.Target, "rss", feed.ID)
		} else {
			_, addErr = f.adder.AddTorrentURLWithOptions(ctx, item.Target, "rss", feed.ID, reqOpts)
		}

		if addErr == nil {
			f.markSeen(item.DedupeKey)
			added++
			slog.Info("feed added torrent",
				"feed", feed.Name,
				"title", item.Title,
				"seeders", item.Seeders,
				"leechers", item.Leechers,
			)
			continue
		}

		switch {
		case errors.Is(addErr, engine.ErrAlreadyExists), errors.Is(addErr, engine.ErrTorrentTooLarge):
			f.markSeen(item.DedupeKey)
			skipped++
		case errors.Is(addErr, engine.ErrDiskQuotaFull),
			errors.Is(addErr, engine.ErrDiskProtectedFull),
			errors.Is(addErr, engine.ErrMaxTorrentsReached),
			errors.Is(addErr, engine.ErrMonthlyLimitTripped):
			errs = append(errs, addErr.Error())
			added = maxAdd // stop adding more in this round
		default:
			skipped++
			slog.Warn("feed item add failed", "feed", feed.Name, "title", item.Title, "target", SanitizeURL(item.Target), "err", addErr)
		}
	}

	errText := strings.Join(errs, "; ")
	_ = f.store.UpdateState(true, func(st *store.State) {
		st.RSSLastSync = now
		st.RSSLastError = errText
	})

	return SyncResult{
		AddedCount:   added,
		SkippedCount: skipped,
		SyncedAt:     now,
		Errors:       errs,
	}, nil
}

func (f *Fetcher) isSeen(key string) bool {
	var ok bool
	f.store.ReadState(func(st *store.State) {
		_, ok = st.SeenRSS[key]
	})
	return ok
}

func (f *Fetcher) markSeen(key string) {
	_ = f.store.UpdateState(false, func(st *store.State) {
		st.SeenRSS[key] = time.Now()
	})
}

func (f *Fetcher) fetchFeed(ctx context.Context, feed config.RSSFeed) ([]FeedItem, error) {
	origURL, err := url.Parse(feed.URL)
	if err != nil {
		return nil, errors.New("订阅地址格式无效")
	}

	ua := strings.TrimSpace(feed.UserAgent)
	if ua == "" {
		ua = "BTSeeder/1.0 (+https://github.com)"
	}
	cookie := strings.TrimSpace(feed.Cookie)

	client := &http.Client{
		Timeout: 25 * time.Second,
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

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, feed.URL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "application/rss+xml, application/atom+xml, application/xml, application/json, text/html, text/plain, */*;q=0.8")
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("请求订阅源失败")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}

	finalURL := feed.URL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	return ParseSource(data, resp.Header.Get("Content-Type"), finalURL)
}
