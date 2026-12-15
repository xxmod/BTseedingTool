package engine

import (
	"io/fs"
	"path/filepath"
	"sort"
	"time"

	"btseeder/internal/config"
	"btseeder/internal/store"
)

const bytesPerGB = 1024 * 1024 * 1024

// DirSizeBytes walks dir and returns the total size of regular files in bytes.
func DirSizeBytes(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

// TorrentShareRatio computes upload / max(downloaded, totalSize).
func TorrentShareRatio(rec *store.TorrentRecord) float64 {
	denom := rec.DownloadedBytes
	if rec.TotalSize > denom {
		denom = rec.TotalSize
	}
	if denom <= 0 {
		return 0
	}
	return float64(rec.UploadedBytes) / float64(denom)
}

// IsEvictable checks whether a completed torrent has passed the protection thresholds and can be evicted.
func IsEvictable(rec *store.TorrentRecord, cfg config.Config, now time.Time) (bool, string) {
	if rec == nil || rec.CompletedAt == nil {
		return false, "downloading"
	}
	seedHours := now.Sub(*rec.CompletedAt).Hours()
	if seedHours < cfg.MinSeedHours {
		return false, "min_seed_time"
	}

	ratio := TorrentShareRatio(rec)
	if cfg.MinShareRatio <= 0 || ratio >= cfg.MinShareRatio {
		return true, "ratio_reached"
	}

	if cfg.InactiveHours > 0 {
		lastActive := rec.LastUploadAt
		if lastActive.IsZero() || lastActive.Before(*rec.CompletedAt) {
			lastActive = *rec.CompletedAt
		}
		if now.Sub(lastActive).Hours() >= cfg.InactiveHours {
			return true, "inactive"
		}
	}

	return false, "protected_ratio"
}

type evictCandidate struct {
	rec      *store.TorrentRecord
	reason   string
	size     int64
	ratio    float64
	lastAct  time.Time
	seedTime time.Time
}

// SelectEvictionCandidates picks evictable torrents to free at least needBytes.
// If not enough evictable torrents exist without touching protected ones, ok is false.
func SelectEvictionCandidates(records []*store.TorrentRecord, diskSizes map[string]int64, cfg config.Config, now time.Time, needBytes int64) ([]*store.TorrentRecord, bool) {
	if needBytes <= 0 {
		return nil, true
	}
	var cands []evictCandidate
	for _, rec := range records {
		ok, reason := IsEvictable(rec, cfg, now)
		if !ok {
			continue
		}
		sz := diskSizes[rec.InfoHash]
		if sz <= 0 {
			sz = rec.TotalSize
		}
		lastAct := rec.LastUploadAt
		if lastAct.IsZero() && rec.CompletedAt != nil {
			lastAct = *rec.CompletedAt
		}
		cands = append(cands, evictCandidate{
			rec:      rec,
			reason:   reason,
			size:     sz,
			ratio:    TorrentShareRatio(rec),
			lastAct:  lastAct,
			seedTime: *rec.CompletedAt,
		})
	}

	// Evict inactive (dead) torrents first; among same category, evict least recently uploaded / highest ratio / oldest.
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].reason != cands[j].reason {
			return cands[i].reason == "inactive"
		}
		if !cands[i].lastAct.Equal(cands[j].lastAct) {
			return cands[i].lastAct.Before(cands[j].lastAct)
		}
		if cands[i].ratio != cands[j].ratio {
			return cands[i].ratio > cands[j].ratio
		}
		return cands[i].seedTime.Before(cands[j].seedTime)
	})

	var selected []*store.TorrentRecord
	var freed int64
	for _, c := range cands {
		selected = append(selected, c.rec)
		freed += c.size
		if freed >= needBytes {
			return selected, true
		}
	}
	return nil, false
}

// CheckMonthlyLimit evaluates whether any non-zero monthly traffic cap has been exceeded.
func CheckMonthlyLimit(usage store.MonthlyUsage, cfg config.Config) (tripped bool, reason string) {
	if cfg.MonthlyUploadLimitGB > 0 {
		limit := int64(cfg.MonthlyUploadLimitGB * bytesPerGB)
		if usage.Uploaded >= limit {
			return true, "当月上传流量已达上限"
		}
	}
	if cfg.MonthlyDownloadLimitGB > 0 {
		limit := int64(cfg.MonthlyDownloadLimitGB * bytesPerGB)
		if usage.Downloaded >= limit {
			return true, "当月下载流量已达上限"
		}
	}
	if cfg.MonthlyTotalLimitGB > 0 {
		limit := int64(cfg.MonthlyTotalLimitGB * bytesPerGB)
		if usage.Uploaded+usage.Downloaded >= limit {
			return true, "当月双向总流量已达上限"
		}
	}
	return false, ""
}
