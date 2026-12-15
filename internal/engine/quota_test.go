package engine

import (
	"testing"
	"time"

	"btseeder/internal/config"
	"btseeder/internal/store"
)

func TestEvictionProtectionThresholds(t *testing.T) {
	now := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)
	cfg := config.Config{
		MinSeedHours:  72,
		MinShareRatio: 1.5,
		InactiveHours: 48,
	}

	// 1. Downloading torrent -> never evictable.
	dl := &store.TorrentRecord{InfoHash: "dl", TotalSize: 5 * bytesPerGB}
	if ok, _ := IsEvictable(dl, cfg, now); ok {
		t.Fatal("downloading torrent should never be evictable")
	}

	// 2. Completed only 24h ago even with high ratio -> protected by MinSeedHours.
	t24 := now.Add(-24 * time.Hour)
	young := &store.TorrentRecord{
		InfoHash:      "young",
		TotalSize:     5 * bytesPerGB,
		UploadedBytes: 15 * bytesPerGB,
		CompletedAt:   &t24,
		LastUploadAt:  now.Add(-1 * time.Hour),
	}
	if ok, reason := IsEvictable(young, cfg, now); ok || reason != "min_seed_time" {
		t.Fatalf("expected min_seed_time protection, got ok=%v reason=%s", ok, reason)
	}

	// 3. Seeded 100h, low ratio (0.3), uploaded 2h ago -> protected!
	t100 := now.Add(-100 * time.Hour)
	activeLowRatio := &store.TorrentRecord{
		InfoHash:      "active_low",
		TotalSize:     10 * bytesPerGB,
		UploadedBytes: 3 * bytesPerGB,
		CompletedAt:   &t100,
		LastUploadAt:  now.Add(-2 * time.Hour),
	}
	if ok, reason := IsEvictable(activeLowRatio, cfg, now); ok || reason != "protected_ratio" {
		t.Fatalf("expected protected_ratio, got ok=%v reason=%s", ok, reason)
	}

	// 4. Seeded 100h, ratio >= 1.5 -> evictable (ratio_reached).
	ratioOK := &store.TorrentRecord{
		InfoHash:      "ratio_ok",
		TotalSize:     10 * bytesPerGB,
		UploadedBytes: 16 * bytesPerGB,
		CompletedAt:   &t100,
		LastUploadAt:  now.Add(-1 * time.Hour),
	}
	if ok, reason := IsEvictable(ratioOK, cfg, now); !ok || reason != "ratio_reached" {
		t.Fatalf("expected ratio_reached, got ok=%v reason=%s", ok, reason)
	}

	// 5. Seeded 100h, low ratio, but inactive for 60h (> 48h) -> evictable (inactive).
	dead := &store.TorrentRecord{
		InfoHash:      "dead",
		TotalSize:     8 * bytesPerGB,
		UploadedBytes: 1 * bytesPerGB,
		CompletedAt:   &t100,
		LastUploadAt:  now.Add(-60 * time.Hour),
	}
	if ok, reason := IsEvictable(dead, cfg, now); !ok || reason != "inactive" {
		t.Fatalf("expected inactive, got ok=%v reason=%s", ok, reason)
	}

	// 6. SelectEvictionCandidates prioritizes dead over ratioOK, and refuses to force-evict protected torrents.
	records := []*store.TorrentRecord{dl, young, activeLowRatio, ratioOK, dead}
	disk := map[string]int64{
		"dead":     8 * bytesPerGB,
		"ratio_ok": 10 * bytesPerGB,
	}

	selected, ok := SelectEvictionCandidates(records, disk, cfg, now, 6*bytesPerGB)
	if !ok || len(selected) != 1 || selected[0].InfoHash != "dead" {
		t.Fatalf("expected dead torrent to be selected first, got ok=%v selected=%v", ok, selected)
	}

	// Need 25GB, only 18GB evictable -> must refuse instead of deleting protected torrents.
	if selected, ok := SelectEvictionCandidates(records, disk, cfg, now, 25*bytesPerGB); ok || len(selected) != 0 {
		t.Fatalf("expected refusal when protected torrents would be needed, got ok=%v", ok)
	}
}

func TestCheckMonthlyLimit(t *testing.T) {
	cfg := config.Config{
		MonthlyUploadLimitGB:   100,
		MonthlyDownloadLimitGB: 50,
		MonthlyTotalLimitGB:    120,
	}

	if tripped, _ := CheckMonthlyLimit(store.MonthlyUsage{
		Uploaded:   60 * bytesPerGB,
		Downloaded: 40 * bytesPerGB,
	}, cfg); tripped {
		t.Fatal("should not trip below all caps")
	}

	if tripped, _ := CheckMonthlyLimit(store.MonthlyUsage{
		Uploaded:   100 * bytesPerGB,
		Downloaded: 10 * bytesPerGB,
	}, cfg); !tripped {
		t.Fatal("should trip on upload limit")
	}

	if tripped, _ := CheckMonthlyLimit(store.MonthlyUsage{
		Uploaded:   20 * bytesPerGB,
		Downloaded: 50 * bytesPerGB,
	}, cfg); !tripped {
		t.Fatal("should trip on download limit")
	}

	if tripped, _ := CheckMonthlyLimit(store.MonthlyUsage{
		Uploaded:   80 * bytesPerGB,
		Downloaded: 45 * bytesPerGB,
	}, cfg); !tripped {
		t.Fatal("should trip on combined total limit")
	}
}

func TestParsePeerClient(t *testing.T) {
	var qb [20]byte
	copy(qb[:], "-qB4650-xxxxxxxxxxxx")
	if got := ParsePeerClient("", qb); got != "qBittorrent 4.6.5" {
		t.Fatalf("unexpected peer client: %q", got)
	}
	if got := ParsePeerClient("Transmission 4.0.5", qb); got != "Transmission 4.0.5" {
		t.Fatalf("extended name should take priority, got %q", got)
	}
}
