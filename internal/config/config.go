package config

import (
	"errors"
	"path/filepath"
	"strings"
)

const (
	DiskPolicyRolling = "rolling"
	DiskPolicyStop    = "stop"

	TransmissionModeManaged  = "managed"
	TransmissionModeExternal = "external"
)

// TrackerPreset defines a built-in GitHub/public tracker subscription with mirror fallbacks.
type TrackerPreset struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	URLs    []string `json:"urls"`
	Enabled bool     `json:"enabled"`
}

// RSSFeed defines an RSS/Atom/JSON/HTML source for automatically fetching public or PT torrents.
type RSSFeed struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	URL       string `json:"url"`
	Enabled   bool   `json:"enabled"`
	Builtin   bool   `json:"builtin"`
	IsPT      bool   `json:"is_pt,omitempty"`
	Cookie    string `json:"cookie,omitempty"`
	UserAgent string `json:"user_agent,omitempty"`
}

// Config holds all runtime and persistent user-configurable settings.
type Config struct {
	ListenAddr   string `json:"listen_addr"`
	BTListenPort int    `json:"bt_listen_port"`
	DownloadDir  string `json:"download_dir"`

	// Transmission backend configuration (managed local daemon or external RPC).
	TransmissionMode     string `json:"transmission_mode"`               // "managed" or "external"
	TransmissionBinary   string `json:"transmission_binary,omitempty"`   // managed mode executable path
	TransmissionRPCPort  int    `json:"transmission_rpc_port,omitempty"` // managed mode local RPC port (0 = auto)
	TransmissionRPCURL   string `json:"transmission_rpc_url,omitempty"`  // external mode RPC endpoint
	TransmissionUsername string `json:"transmission_username,omitempty"` // external mode RPC username
	TransmissionPassword string `json:"transmission_password,omitempty"` // external mode RPC password

	// HTTPS / TLS configuration.
	TLSEnabled        bool     `json:"tls_enabled,omitempty"`
	TLSAutoSelfSigned bool     `json:"tls_auto_self_signed,omitempty"`
	TLSCertFile       string   `json:"tls_cert_file,omitempty"`
	TLSKeyFile        string   `json:"tls_key_file,omitempty"`
	TLSHosts          []string `json:"tls_hosts,omitempty"`

	// Speed limits in KB/s (0 = unlimited).
	UploadLimitKB   int64 `json:"upload_limit_kb"`
	DownloadLimitKB int64 `json:"download_limit_kb"`

	// Disk quota & protected eviction policy.
	MaxDiskGB          float64 `json:"max_disk_gb"`
	DiskPolicy         string  `json:"disk_policy"`
	MinSeedHours       float64 `json:"min_seed_hours"`
	MinShareRatio      float64 `json:"min_share_ratio"`
	InactiveHours      float64 `json:"inactive_hours"`
	MaxTorrentSizeGB   float64 `json:"max_torrent_size_gb"`
	MaxActiveTorrents  int     `json:"max_active_torrents"`
	MaxConnsPerTorrent int     `json:"max_conns_per_torrent"`

	// Monthly traffic circuit breaker (GB, 0 = unlimited).
	MonthlyUploadLimitGB   float64 `json:"monthly_upload_limit_gb"`
	MonthlyDownloadLimitGB float64 `json:"monthly_download_limit_gb"`
	MonthlyTotalLimitGB    float64 `json:"monthly_total_limit_gb"`
	MonthlyResetDay        int     `json:"monthly_reset_day"`

	// Tracker & PT isolation settings.
	GlobalPTMode      bool            `json:"global_pt_mode"`
	TrackerPresets    []TrackerPreset `json:"tracker_presets"`
	CustomTrackerURLs []string        `json:"custom_tracker_urls"`
	ManualTrackers    []string        `json:"manual_trackers"`
	TrackerSyncHours  int             `json:"tracker_sync_hours"`

	// RSS auto-fetcher.
	RSSEnabled         bool      `json:"rss_enabled"`
	RSSIntervalMinutes int       `json:"rss_interval_minutes"`
	RSSMaxAddPerSync   int       `json:"rss_max_add_per_sync"`
	RSSPrioritizePeers bool      `json:"rss_prioritize_peers"`
	RSSMinSeeders      int       `json:"rss_min_seeders"`
	RSSMinLeechers     int       `json:"rss_min_leechers"`
	RSSMaxSeeders      int       `json:"rss_max_seeders"`
	RSSFeeds           []RSSFeed `json:"rss_feeds"`
}

// DefaultTrackerPresets returns mainstream GitHub tracker lists with CDN mirror fallbacks.
func DefaultTrackerPresets() []TrackerPreset {
	return []TrackerPreset{
		{
			ID:   "xiu2-best",
			Name: "XIU2/TrackersListCollection - Best (精选)",
			URLs: []string{
				"https://cf.trackerslist.com/best.txt",
				"https://raw.githubusercontent.com/XIU2/TrackersListCollection/master/best.txt",
				"https://fastly.jsdelivr.net/gh/XIU2/TrackersListCollection/best.txt",
			},
			Enabled: true,
		},
		{
			ID:   "xiu2-all",
			Name: "XIU2/TrackersListCollection - All (全量)",
			URLs: []string{
				"https://cf.trackerslist.com/all.txt",
				"https://raw.githubusercontent.com/XIU2/TrackersListCollection/master/all.txt",
				"https://fastly.jsdelivr.net/gh/XIU2/TrackersListCollection/all.txt",
			},
			Enabled: false,
		},
		{
			ID:   "xiu2-http",
			Name: "XIU2/TrackersListCollection - HTTP/HTTPS",
			URLs: []string{
				"https://cf.trackerslist.com/http.txt",
				"https://raw.githubusercontent.com/XIU2/TrackersListCollection/master/http.txt",
				"https://fastly.jsdelivr.net/gh/XIU2/TrackersListCollection/http.txt",
			},
			Enabled: false,
		},
		{
			ID:   "ngosang-best",
			Name: "ngosang/trackerslist - Best (精选)",
			URLs: []string{
				"https://raw.githubusercontent.com/ngosang/trackerslist/master/trackers_best.txt",
				"https://fastly.jsdelivr.net/gh/ngosang/trackerslist/trackers_best.txt",
			},
			Enabled: false,
		},
		{
			ID:   "ngosang-all",
			Name: "ngosang/trackerslist - All (全量)",
			URLs: []string{
				"https://raw.githubusercontent.com/ngosang/trackerslist/master/trackers_all.txt",
				"https://fastly.jsdelivr.net/gh/ngosang/trackerslist/trackers_all.txt",
			},
			Enabled: false,
		},
	}
}

// DefaultRSSFeeds returns open-source / public-domain torrent RSS sources.
func DefaultRSSFeeds() []RSSFeed {
	return []RSSFeed{
		{
			ID:      "linuxtracker-latest",
			Name:    "LinuxTracker - 开源 Linux 镜像最新种子",
			URL:     "https://linuxtracker.org/rss_torrents.php",
			Enabled: true,
			Builtin: true,
		},
		{
			ID:      "distrowatch-torrents",
			Name:    "DistroWatch - Linux/BSD 发行版种子",
			URL:     "https://distrowatch.com/news/torrents.xml",
			Enabled: false,
			Builtin: true,
		},
		{
			ID:      "archlinux-releases",
			Name:    "Arch Linux - 官方 ISO 镜像发布",
			URL:     "https://archlinux.org/feeds/releases/",
			Enabled: false,
			Builtin: true,
		},
		{
			ID:      "archive-opensource-movies",
			Name:    "Internet Archive - 开源/公共领域视频 (官方 BT 种子)",
			URL:     "https://archive.org/advancedsearch.php?q=collection%3Aopensource_movies+AND+format%3A%22Archive+BitTorrent%22&fl%5B%5D=identifier&fl%5B%5D=title&fl%5B%5D=item_size&sort%5B%5D=addeddate+desc&rows=20&output=json",
			Enabled: false,
			Builtin: true,
		},
	}
}

// Default returns a sensible VPS-friendly default configuration.
func Default(dataDir string) Config {
	return Config{
		ListenAddr:             ":8080",
		BTListenPort:           51413,
		DownloadDir:            filepath.Join(dataDir, "downloads"),
		TransmissionMode:       TransmissionModeManaged,
		TransmissionBinary:     "transmission-daemon",
		TransmissionRPCPort:    0,
		TransmissionRPCURL:     "http://127.0.0.1:9091/transmission/rpc",
		TLSHosts:               []string{},
		UploadLimitKB:          0,
		DownloadLimitKB:        0,
		MaxDiskGB:              40,
		DiskPolicy:             DiskPolicyRolling,
		MinSeedHours:           72,
		MinShareRatio:          1.5,
		InactiveHours:          48,
		MaxTorrentSizeGB:       10,
		MaxActiveTorrents:      20,
		MaxConnsPerTorrent:     40,
		MonthlyUploadLimitGB:   0,
		MonthlyDownloadLimitGB: 0,
		MonthlyTotalLimitGB:    0,
		MonthlyResetDay:        1,
		TrackerPresets:         DefaultTrackerPresets(),
		CustomTrackerURLs:      []string{},
		ManualTrackers:         []string{},
		TrackerSyncHours:       24,
		RSSEnabled:             true,
		RSSIntervalMinutes:     60,
		RSSMaxAddPerSync:       3,
		RSSPrioritizePeers:     true,
		RSSMinSeeders:          1,
		RSSMinLeechers:         0,
		RSSMaxSeeders:          0,
		RSSFeeds:               DefaultRSSFeeds(),
	}
}

// Normalize fills missing defaults and validates fields.
func (c *Config) Normalize(dataDir string) error {
	if strings.TrimSpace(c.ListenAddr) == "" {
		c.ListenAddr = ":8080"
	}
	if c.BTListenPort <= 0 || c.BTListenPort > 65535 {
		c.BTListenPort = 51413
	}
	if strings.TrimSpace(c.DownloadDir) == "" {
		c.DownloadDir = filepath.Join(dataDir, "downloads")
	}
	c.TransmissionMode = strings.ToLower(strings.TrimSpace(c.TransmissionMode))
	if c.TransmissionMode != TransmissionModeManaged && c.TransmissionMode != TransmissionModeExternal {
		c.TransmissionMode = TransmissionModeManaged
	}
	c.TransmissionBinary = strings.TrimSpace(c.TransmissionBinary)
	if c.TransmissionBinary == "" {
		c.TransmissionBinary = "transmission-daemon"
	}
	if c.TransmissionRPCPort < 0 || c.TransmissionRPCPort > 65535 {
		return errors.New("Transmission 本地 RPC 端口必须在 0 到 65535 之间")
	}
	c.TransmissionRPCURL = strings.TrimSpace(c.TransmissionRPCURL)
	if c.TransmissionRPCURL == "" {
		c.TransmissionRPCURL = "http://127.0.0.1:9091/transmission/rpc"
	}
	c.TransmissionUsername = strings.TrimSpace(c.TransmissionUsername)
	if c.UploadLimitKB < 0 || c.DownloadLimitKB < 0 {
		return errors.New("限速值不能为负数")
	}
	if c.MaxDiskGB < 0 {
		return errors.New("硬盘上限不能为负数")
	}
	if c.DiskPolicy != DiskPolicyRolling && c.DiskPolicy != DiskPolicyStop {
		c.DiskPolicy = DiskPolicyRolling
	}
	if c.MinSeedHours < 0 || c.MinShareRatio < 0 || c.InactiveHours < 0 {
		return errors.New("淘汰保护参数不能为负数")
	}
	if c.MaxTorrentSizeGB < 0 {
		return errors.New("单种体积上限不能为负数")
	}
	if c.MaxActiveTorrents <= 0 {
		c.MaxActiveTorrents = 20
	}
	if c.MaxConnsPerTorrent <= 0 {
		c.MaxConnsPerTorrent = 40
	}
	if c.MonthlyUploadLimitGB < 0 || c.MonthlyDownloadLimitGB < 0 || c.MonthlyTotalLimitGB < 0 {
		return errors.New("月流量上限不能为负数")
	}
	if c.MonthlyResetDay < 1 || c.MonthlyResetDay > 28 {
		return errors.New("每月流量重置日必须在 1 到 28 之间")
	}
	if c.TrackerSyncHours <= 0 {
		c.TrackerSyncHours = 24
	}
	if c.RSSIntervalMinutes < 5 {
		c.RSSIntervalMinutes = 5
	}
	if c.RSSMaxAddPerSync <= 0 {
		c.RSSMaxAddPerSync = 3
	}
	if c.RSSMinSeeders < 0 || c.RSSMinLeechers < 0 || c.RSSMaxSeeders < 0 {
		return errors.New("选种做种者/下载者阈值不能为负数")
	}
	if len(c.TrackerPresets) == 0 {
		c.TrackerPresets = DefaultTrackerPresets()
	}
	if c.CustomTrackerURLs == nil {
		c.CustomTrackerURLs = []string{}
	}
	if c.ManualTrackers == nil {
		c.ManualTrackers = []string{}
	}
	if c.RSSFeeds == nil {
		c.RSSFeeds = DefaultRSSFeeds()
	} else {
		existing := make(map[string]struct{}, len(c.RSSFeeds))
		for _, f := range c.RSSFeeds {
			existing[f.ID] = struct{}{}
		}
		for _, def := range DefaultRSSFeeds() {
			if _, ok := existing[def.ID]; !ok {
				def.Enabled = false
				c.RSSFeeds = append(c.RSSFeeds, def)
			}
		}
	}

	// Clean whitespace from string slices.
	c.CustomTrackerURLs = cleanStringSlice(c.CustomTrackerURLs)
	c.ManualTrackers = cleanStringSlice(c.ManualTrackers)
	c.TLSHosts = cleanStringSlice(c.TLSHosts)
	c.TLSCertFile = strings.TrimSpace(c.TLSCertFile)
	c.TLSKeyFile = strings.TrimSpace(c.TLSKeyFile)
	if c.TLSEnabled && !c.TLSAutoSelfSigned && (c.TLSCertFile == "" || c.TLSKeyFile == "") {
		if c.TLSCertFile == "" && c.TLSKeyFile == "" {
			c.TLSAutoSelfSigned = true
		} else {
			return errors.New("自定义 HTTPS 证书需同时填写证书路径与私钥路径")
		}
	}
	return nil
}

func cleanStringSlice(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}
