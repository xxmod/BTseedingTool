package store

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"btseeder/internal/config"
)

// MonthlyUsage tracks the billing-cycle traffic for the circuit breaker.
type MonthlyUsage struct {
	CycleStart    time.Time `json:"cycle_start"`
	Uploaded      int64     `json:"uploaded"`
	Downloaded    int64     `json:"downloaded"`
	Tripped       bool      `json:"tripped"`
	TrippedReason string    `json:"tripped_reason,omitempty"`
}

// TorrentRecord persists per-torrent metadata and cumulative traffic across restarts.
type TorrentRecord struct {
	InfoHash        string     `json:"info_hash"`
	Name            string     `json:"name"`
	Source          string     `json:"source"` // "rss" or "manual"
	FeedID          string     `json:"feed_id,omitempty"`
	MagnetURI       string     `json:"magnet_uri,omitempty"`
	TorrentFile     string     `json:"torrent_file,omitempty"`
	AddedAt         time.Time  `json:"added_at"`
	CompletedAt     *time.Time `json:"completed_at,omitempty"`
	LastUploadAt    time.Time  `json:"last_upload_at"`
	Paused          bool       `json:"paused"`
	Private         bool       `json:"private,omitempty"`
	TotalSize        int64 `json:"total_size"`
	UploadedBytes    int64 `json:"uploaded_bytes"`
	DownloadedBytes  int64 `json:"downloaded_bytes"`
	LastTrUploaded   int64 `json:"last_tr_uploaded,omitempty"`
	LastTrDownloaded int64 `json:"last_tr_downloaded,omitempty"`
	TrBaselineInit   bool  `json:"tr_baseline_init,omitempty"`
}

// State holds all persistent runtime state.
type State struct {
	PasswordHash     string                    `json:"password_hash"`
	APIKeyHash       string                    `json:"api_key_hash,omitempty"`
	SessionSecret    string                    `json:"session_secret"`
	TotalUploaded    int64                     `json:"total_uploaded"`
	TotalDownloaded  int64                     `json:"total_downloaded"`
	Monthly          MonthlyUsage              `json:"monthly"`
	Torrents         map[string]*TorrentRecord `json:"torrents"`
	SeenRSS          map[string]time.Time      `json:"seen_rss"`
	CachedTrackers   []string                  `json:"cached_trackers"`
	TrackerLastSync  time.Time                 `json:"tracker_last_sync"`
	TrackerLastError string                    `json:"tracker_last_error,omitempty"`
	RSSLastSync      time.Time                 `json:"rss_last_sync"`
	RSSLastError     string                    `json:"rss_last_error,omitempty"`
}

// Store manages thread-safe atomic JSON persistence for config and state.
type Store struct {
	mu         sync.RWMutex
	dataDir    string
	configPath string
	statePath  string
	torrentDir string

	cfg   config.Config
	state State
}

// Open initializes the data directory and loads or creates config and state files.
func Open(dataDir string) (*Store, error) {
	absDir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, err
	}
	torrentDir := filepath.Join(absDir, "torrents")
	if err := os.MkdirAll(torrentDir, 0o755); err != nil {
		return nil, err
	}

	s := &Store{
		dataDir:    absDir,
		configPath: filepath.Join(absDir, "config.json"),
		statePath:  filepath.Join(absDir, "state.json"),
		torrentDir: torrentDir,
		cfg:        config.Default(absDir),
	}

	if err := s.loadConfig(); err != nil {
		return nil, err
	}
	if err := s.loadState(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.cfg.DownloadDir, 0o755); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) DataDir() string {
	return s.dataDir
}

func (s *Store) TorrentDir() string {
	return s.torrentDir
}

func (s *Store) loadConfig() error {
	raw, err := os.ReadFile(s.configPath)
	if errors.Is(err, os.ErrNotExist) {
		if err := s.cfg.Normalize(s.dataDir); err != nil {
			return err
		}
		return writeJSONAtomic(s.configPath, &s.cfg, 0o600)
	}
	if err != nil {
		return err
	}
	cfg := config.Default(s.dataDir)
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return err
	}
	if err := cfg.Normalize(s.dataDir); err != nil {
		return err
	}
	s.cfg = cfg
	return nil
}

func (s *Store) loadState() error {
	s.state = State{
		Torrents:       make(map[string]*TorrentRecord),
		SeenRSS:        make(map[string]time.Time),
		CachedTrackers: []string{},
		Monthly: MonthlyUsage{
			CycleStart: CycleStart(time.Now(), s.cfg.MonthlyResetDay),
		},
	}

	raw, err := os.ReadFile(s.statePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil {
		if err := json.Unmarshal(raw, &s.state); err != nil {
			return err
		}
	}

	if s.state.Torrents == nil {
		s.state.Torrents = make(map[string]*TorrentRecord)
	}
	if s.state.SeenRSS == nil {
		s.state.SeenRSS = make(map[string]time.Time)
	}
	if s.state.CachedTrackers == nil {
		s.state.CachedTrackers = []string{}
	}
	if s.state.SessionSecret == "" {
		s.state.SessionSecret = randomHex(32)
	}
	if s.state.Monthly.CycleStart.IsZero() {
		s.state.Monthly.CycleStart = CycleStart(time.Now(), s.cfg.MonthlyResetDay)
	}
	return writeJSONAtomic(s.statePath, &s.state, 0o600)
}

// Config returns a deep-enough copy of the current configuration.
func (s *Store) Config() config.Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneConfig(s.cfg)
}

// SaveConfig validates and persists a new configuration.
func (s *Store) SaveConfig(cfg config.Config) error {
	if err := cfg.Normalize(s.dataDir); err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.DownloadDir, 0o755); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg = cloneConfig(cfg)
	return writeJSONAtomic(s.configPath, &s.cfg, 0o600)
}

// ReadState executes fn under a read lock.
func (s *Store) ReadState(fn func(st *State)) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	fn(&s.state)
}

// UpdateState executes fn under a write lock and persists state atomically if persist is true.
func (s *Store) UpdateState(persist bool, fn func(st *State)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(&s.state)
	trimSeenRSS(s.state.SeenRSS, 5000)
	if !persist {
		return nil
	}
	return writeJSONAtomic(s.statePath, &s.state, 0o600)
}

// SaveState writes current state to disk.
func (s *Store) SaveState() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return writeJSONAtomic(s.statePath, &s.state, 0o600)
}

// RotateSessionSecret generates a new session signing secret to invalidate old sessions.
func (s *Store) RotateSessionSecret() error {
	return s.UpdateState(true, func(st *State) {
		st.SessionSecret = randomHex(32)
	})
}

// CycleStart computes the start of the active monthly traffic cycle for the given time and reset day (1..28).
func CycleStart(now time.Time, resetDay int) time.Time {
	if resetDay < 1 || resetDay > 28 {
		resetDay = 1
	}
	loc := now.Location()
	y, m, d := now.Date()
	if d >= resetDay {
		return time.Date(y, m, resetDay, 0, 0, 0, 0, loc)
	}
	prev := time.Date(y, m, 1, 0, 0, 0, 0, loc).AddDate(0, -1, 0)
	return time.Date(prev.Year(), prev.Month(), resetDay, 0, 0, 0, 0, loc)
}

// NextReset returns the next monthly reset timestamp.
func NextReset(now time.Time, resetDay int) time.Time {
	return CycleStart(now, resetDay).AddDate(0, 1, 0)
}

func writeJSONAtomic(path string, v any, perm os.FileMode) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func cloneConfig(c config.Config) config.Config {
	out := c
	if c.TrackerPresets != nil {
		out.TrackerPresets = make([]config.TrackerPreset, len(c.TrackerPresets))
		for i, p := range c.TrackerPresets {
			p.URLs = append([]string(nil), p.URLs...)
			out.TrackerPresets[i] = p
		}
	}
	out.CustomTrackerURLs = append([]string(nil), c.CustomTrackerURLs...)
	out.ManualTrackers = append([]string(nil), c.ManualTrackers...)
	out.TLSHosts = append([]string(nil), c.TLSHosts...)
	if c.RSSFeeds != nil {
		out.RSSFeeds = make([]config.RSSFeed, len(c.RSSFeeds))
		copy(out.RSSFeeds, c.RSSFeeds)
	}
	return out
}

func trimSeenRSS(m map[string]time.Time, max int) {
	if len(m) <= max {
		return
	}
	type kv struct {
		k string
		t time.Time
	}
	items := make([]kv, 0, len(m))
	for k, t := range m {
		items = append(items, kv{k: k, t: t})
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].t.After(items[j].t)
	})
	for i := max; i < len(items); i++ {
		delete(m, items[i].k)
	}
}
