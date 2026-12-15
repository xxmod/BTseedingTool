package engine

import (
	"time"
)

// SpeedPoint represents a 1-second global speed sample for the dashboard chart.
type SpeedPoint struct {
	Timestamp int64 `json:"ts"`
	UpSpeed   int64 `json:"up"`
	DownSpeed int64 `json:"down"`
}

// PeerSnapshot describes a single connected BitTorrent peer reported natively by Transmission.
type PeerSnapshot struct {
	Key           string  `json:"key"`
	RemoteAddr    string  `json:"remote_addr"`
	Client        string  `json:"client"`
	Network       string  `json:"network"` // "uTP" or "TCP"
	TorrentHash   string  `json:"torrent_hash"`
	TorrentName   string  `json:"torrent_name"`
	UploadSpeed   int64   `json:"upload_speed"`
	DownloadSpeed int64   `json:"download_speed"`
	Progress      float64 `json:"progress"`
	Flags         string  `json:"flags"`
	Encrypted     bool    `json:"encrypted"`
	Incoming      bool    `json:"incoming"`
}

// TorrentSnapshot is the API view of a managed torrent.
type TorrentSnapshot struct {
	InfoHash        string     `json:"info_hash"`
	Name            string     `json:"name"`
	Source          string     `json:"source"`
	Status          string     `json:"status"` // "seeding", "downloading", "metadata", "paused", "monthly_limit"
	TotalSize       int64      `json:"total_size"`
	CompletedBytes  int64      `json:"completed_bytes"`
	Progress        float64    `json:"progress"`
	UploadSpeed     int64      `json:"upload_speed"`
	DownloadSpeed   int64      `json:"download_speed"`
	UploadedBytes   int64      `json:"uploaded_bytes"`
	DownloadedBytes int64      `json:"downloaded_bytes"`
	ShareRatio      float64    `json:"share_ratio"`
	PeerCount       int        `json:"peer_count"`
	Seeders         int        `json:"seeders"`
	AddedAt         time.Time  `json:"added_at"`
	CompletedAt     *time.Time `json:"completed_at,omitempty"`
	LastUploadAt    time.Time  `json:"last_upload_at"`
	Paused          bool       `json:"paused"`
	Private         bool       `json:"private"`
	Protected       bool       `json:"protected"`
	ProtectReason   string     `json:"protect_reason,omitempty"`
}

// MonthlySnapshot reports current monthly traffic usage and limits.
type MonthlySnapshot struct {
	CycleStart      time.Time `json:"cycle_start"`
	NextReset       time.Time `json:"next_reset"`
	Uploaded        int64     `json:"uploaded"`
	Downloaded      int64     `json:"downloaded"`
	Total           int64     `json:"total"`
	UploadLimit     int64     `json:"upload_limit"`
	DownloadLimit   int64     `json:"download_limit"`
	TotalLimit      int64     `json:"total_limit"`
	Tripped         bool      `json:"tripped"`
	TrippedReason   string    `json:"tripped_reason,omitempty"`
	MonthlyResetDay int       `json:"monthly_reset_day"`
}

// OverviewSnapshot aggregates all top-level dashboard metrics.
type OverviewSnapshot struct {
	UploadSpeed      int64           `json:"upload_speed"`
	DownloadSpeed    int64           `json:"download_speed"`
	TotalUploaded    int64           `json:"total_uploaded"`
	TotalDownloaded  int64           `json:"total_downloaded"`
	DiskUsedBytes    int64           `json:"disk_used_bytes"`
	DiskLimitBytes   int64           `json:"disk_limit_bytes"`
	DiskPolicy       string          `json:"disk_policy"`
	TorrentCount     int             `json:"torrent_count"`
	ActiveCount      int             `json:"active_count"`
	SeedingCount     int             `json:"seeding_count"`
	DownloadingCount int             `json:"downloading_count"`
	PausedCount      int             `json:"paused_count"`
	PeerCount        int             `json:"peer_count"`
	Monthly          MonthlySnapshot `json:"monthly"`
	SpeedHistory     []SpeedPoint    `json:"speed_history"`
	GlobalPTMode     bool            `json:"global_pt_mode"`
	TrackerCount     int             `json:"tracker_count"`
	TrackerLastSync  time.Time       `json:"tracker_last_sync"`
	TrackerLastError string          `json:"tracker_last_error,omitempty"`
	RSSLastSync      time.Time       `json:"rss_last_sync"`
	RSSLastError     string          `json:"rss_last_error,omitempty"`
	BackendMode      string          `json:"backend_mode"`
	BackendVersion   string          `json:"backend_version,omitempty"`
	BackendOnline    bool            `json:"backend_online"`
	BackendError     string          `json:"backend_error,omitempty"`
	UptimeSec        int64           `json:"uptime_sec"`
}
