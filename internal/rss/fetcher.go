package rss

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"btseeder/internal/engine"
	"btseeder/internal/store"
)

var (
	magnetRe     = regexp.MustCompile(`magnet:\?xt=urn:btih:[A-Za-z0-9]+[^\s"'<>]*`)
	torrentURLRe = regexp.MustCompile(`https?://[^\s"'<>]+\.torrent(?:\?[^\s"'<>]*)?`)
)

// TorrentAdder abstracts the engine methods needed by the RSS fetcher.
type TorrentAdder interface {
	IsMonthlyTripped() (bool, string)
	AddMagnet(magnetURI, source, feedID string) (*store.TorrentRecord, error)
	AddTorrentURL(ctx context.Context, rawURL, source, feedID string) (*store.TorrentRecord, error)
}

// FeedItem represents a parsed torrent entry from an RSS/Atom feed.
type FeedItem struct {
	Title      string
	Target     string
	IsMagnet   bool
	DedupeKey  string
}

// SyncResult summarizes an RSS fetch run.
type SyncResult struct {
	AddedCount   int       `json:"added_count"`
	SkippedCount int       `json:"skipped_count"`
	SyncedAt     time.Time `json:"synced_at"`
	Errors       []string  `json:"errors,omitempty"`
}

// Fetcher periodically polls enabled RSS/Atom feeds for public torrents.
type Fetcher struct {
	store      *store.Store
	adder      TorrentAdder
	httpClient *http.Client

	mu      sync.Mutex
	syncing bool
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

func NewFetcher(st *store.Store, adder TorrentAdder) *Fetcher {
	ctx, cancel := context.WithCancel(context.Background())
	return &Fetcher{
		store: adderStore(st),
		adder: adder,
		httpClient: &http.Client{
			Timeout: 25 * time.Second,
		},
		ctx:    ctx,
		cancel: cancel,
	}
}

func adderStore(st *store.Store) *store.Store { return st }

// Start begins periodic RSS polling.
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

// Stop terminates background RSS polling.
func (f *Fetcher) Stop() {
	f.cancel()
	f.wg.Wait()
}

// SyncNow polls all enabled RSS feeds immediately.
func (f *Fetcher) SyncNow(ctx context.Context) (SyncResult, error) {
	f.mu.Lock()
	if f.syncing {
		f.mu.Unlock()
		return SyncResult{}, errors.New("RSS 正在拉取中，请稍候")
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
	stopAdding := false

	for _, feed := range cfg.RSSFeeds {
		if !feed.Enabled || strings.TrimSpace(feed.URL) == "" {
			continue
		}
		if stopAdding || added >= maxAdd {
			break
		}

		items, err := f.fetchFeed(ctx, feed.URL)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", feed.Name, err))
			continue
		}

		for _, item := range items {
			if added >= maxAdd || stopAdding {
				break
			}
			if f.isSeen(item.DedupeKey) {
				skipped++
				continue
			}

			var addErr error
			if item.IsMagnet {
				_, addErr = f.adder.AddMagnet(item.Target, "rss", feed.ID)
			} else {
				_, addErr = f.adder.AddTorrentURL(ctx, item.Target, "rss", feed.ID)
			}

			if addErr == nil {
				f.markSeen(item.DedupeKey)
				added++
				slog.Info("rss added torrent", "feed", feed.Name, "title", item.Title)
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
				stopAdding = true
			default:
				skipped++
				slog.Warn("rss item add failed", "feed", feed.Name, "title", item.Title, "err", addErr)
			}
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

func (f *Fetcher) fetchFeed(ctx context.Context, rawURL string) ([]FeedItem, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "BTSeeder/1.0 (+https://github.com)")
	resp, err := f.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	return ParseFeed(data)
}

type rssDoc struct {
	Channel struct {
		Items []rssItem `xml:"item"`
	} `xml:"channel"`
}

type rssItem struct {
	Title       string `xml:"title"`
	Link        string `xml:"link"`
	GUID        string `xml:"guid"`
	Description string `xml:"description"`
	MagnetURI   string `xml:"magnetURI"`
	Torrent     struct {
		MagnetURI string `xml:"magnetURI"`
	} `xml:"torrent"`
	Enclosures []struct {
		URL  string `xml:"url,attr"`
		Type string `xml:"type,attr"`
	} `xml:"enclosure"`
}

type atomDoc struct {
	Entries []atomEntry `xml:"entry"`
}

type atomEntry struct {
	Title   string `xml:"title"`
	ID      string `xml:"id"`
	Summary string `xml:"summary"`
	Content string `xml:"content"`
	Links   []struct {
		Href string `xml:"href,attr"`
		Rel  string `xml:"rel,attr"`
		Type string `xml:"type,attr"`
	} `xml:"link"`
}

// ParseFeed parses RSS 2.0 or Atom XML and extracts torrent URLs or magnet links.
func ParseFeed(data []byte) ([]FeedItem, error) {
	var rdoc rssDoc
	if err := xml.Unmarshal(data, &rdoc); err == nil && len(rdoc.Channel.Items) > 0 {
		out := make([]FeedItem, 0, len(rdoc.Channel.Items))
		for _, it := range rdoc.Channel.Items {
			target, isMag := extractFromRSSItem(it)
			if target == "" {
				continue
			}
			key := target
			if strings.TrimSpace(it.GUID) != "" {
				key = strings.TrimSpace(it.GUID)
			}
			out = append(out, FeedItem{
				Title:     strings.TrimSpace(it.Title),
				Target:    target,
				IsMagnet:  isMag,
				DedupeKey: key,
			})
		}
		return out, nil
	}

	var adoc atomDoc
	if err := xml.Unmarshal(data, &adoc); err == nil && len(adoc.Entries) > 0 {
		out := make([]FeedItem, 0, len(adoc.Entries))
		for _, ent := range adoc.Entries {
			target, isMag := extractFromAtomEntry(ent)
			if target == "" {
				continue
			}
			key := target
			if strings.TrimSpace(ent.ID) != "" {
				key = strings.TrimSpace(ent.ID)
			}
			out = append(out, FeedItem{
				Title:     strings.TrimSpace(ent.Title),
				Target:    target,
				IsMagnet:  isMag,
				DedupeKey: key,
			})
		}
		return out, nil
	}

	return nil, errors.New("无法解析为有效的 RSS 或 Atom 订阅源")
}

func extractFromRSSItem(it rssItem) (string, bool) {
	for _, enc := range it.Enclosures {
		u := strings.TrimSpace(html.UnescapeString(enc.URL))
		if u == "" {
			continue
		}
		if strings.HasPrefix(u, "magnet:") {
			return u, true
		}
		if strings.Contains(strings.ToLower(enc.Type), "bittorrent") || strings.Contains(strings.ToLower(u), ".torrent") {
			return u, false
		}
	}
	for _, m := range []string{it.MagnetURI, it.Torrent.MagnetURI} {
		m = strings.TrimSpace(html.UnescapeString(m))
		if strings.HasPrefix(m, "magnet:") {
			return m, true
		}
	}
	link := strings.TrimSpace(html.UnescapeString(it.Link))
	if strings.HasPrefix(link, "magnet:") {
		return link, true
	}
	if looksLikeTorrentURL(link) {
		return link, false
	}
	desc := html.UnescapeString(it.Description)
	if m := magnetRe.FindString(desc); m != "" {
		return m, true
	}
	if u := torrentURLRe.FindString(desc); u != "" {
		return u, false
	}
	return "", false
}

func extractFromAtomEntry(ent atomEntry) (string, bool) {
	for _, l := range ent.Links {
		u := strings.TrimSpace(html.UnescapeString(l.Href))
		if u == "" {
			continue
		}
		if strings.HasPrefix(u, "magnet:") {
			return u, true
		}
		if strings.Contains(strings.ToLower(l.Type), "bittorrent") || looksLikeTorrentURL(u) {
			return u, false
		}
	}
	body := html.UnescapeString(ent.Summary + " " + ent.Content)
	if m := magnetRe.FindString(body); m != "" {
		return m, true
	}
	if u := torrentURLRe.FindString(body); u != "" {
		return u, false
	}
	return "", false
}

func looksLikeTorrentURL(u string) bool {
	lu := strings.ToLower(u)
	if !strings.HasPrefix(lu, "http://") && !strings.HasPrefix(lu, "https://") {
		return false
	}
	return strings.Contains(lu, ".torrent") || strings.Contains(lu, "download.php")
}
