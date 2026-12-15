package engine

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"btseeder/internal/config"
	"btseeder/internal/store"
	"btseeder/internal/transmission"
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

func TestNormalizeTarget(t *testing.T) {
	if got, ok := NormalizeTarget("0123456789ABCDEF0123456789abcdef01234567"); !ok || got != "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("hex40 failed: got=%q ok=%v", got, ok)
	}
	if got, ok := NormalizeTarget("ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"); !ok || !strings.HasPrefix(got, "magnet:?xt=urn:btih:") {
		t.Fatalf("base32 failed: got=%q ok=%v", got, ok)
	}
	h64 := strings.Repeat("a", 64)
	if got, ok := NormalizeTarget(h64); !ok || got != "magnet:?xt=urn:btmh:1220"+h64 {
		t.Fatalf("hex64 v2 failed: got=%q ok=%v", got, ok)
	}
	if got, ok := NormalizeTarget("https://archive.org/details/BigBuckBunny_328?tab=about"); ok || got != "https://archive.org/download/BigBuckBunny_328/BigBuckBunny_328_archive.torrent" {
		t.Fatalf("archive.org details failed: got=%q ok=%v", got, ok)
	}
	if got, ok := NormalizeTarget("https://pt.example.org/download.php?id=1"); ok || got != "https://pt.example.org/download.php?id=1" {
		t.Fatalf("http url failed: got=%q ok=%v", got, ok)
	}
}

func makeTestTorrent(name string, private bool, announce string) []byte {
	priv := ""
	if private {
		priv = "7:privatei1e"
	}
	pieces := "01234567890123456789"
	info := fmt.Sprintf("d6:lengthi1024e4:name%d:%s12:piece lengthi16384e6:pieces20:%s%se",
		len(name), name, pieces, priv)
	return []byte(fmt.Sprintf("d8:announce%d:%s4:info%se", len(announce), announce, info))
}

func TestPrivateTorrentSkipsPublicTrackerInjection(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_ = st.UpdateState(true, func(s *store.State) {
		s.CachedTrackers = []string{"udp://public.tracker.one:1337/announce"}
	})

	eng, err := NewWithOptions(st, Options{DisableNetwork: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	privRaw := makeTestTorrent("pt-private-file", true, "https://pt.example.org/announce?passkey=xyz")
	pubRaw := makeTestTorrent("public-iso-file", false, "https://open.example.org/announce")

	privRec, err := eng.AddTorrentBytes(privRaw, "manual", "")
	if err != nil {
		t.Fatalf("add private torrent failed: %v", err)
	}
	if !privRec.Private {
		t.Fatal("expected Private=true for private=1 torrent")
	}

	pubRec, err := eng.AddTorrentBytes(pubRaw, "manual", "")
	if err != nil {
		t.Fatalf("add public torrent failed: %v", err)
	}
	if pubRec.Private {
		t.Fatal("expected Private=false for public torrent")
	}

	eng.InjectTrackers([]string{"udp://public.tracker.two:6969/announce"})

	privT, ok := eng.MockServer().TorrentByHash(privRec.InfoHash)
	if !ok {
		t.Fatal("private torrent missing in Transmission mock")
	}
	for _, tr := range privT.Trackers {
		if strings.Contains(tr.Announce, "public.tracker") {
			t.Fatalf("private PT torrent was polluted with public tracker: %s", tr.Announce)
		}
	}

	pubT, ok := eng.MockServer().TorrentByHash(pubRec.InfoHash)
	if !ok {
		t.Fatal("public torrent missing in Transmission mock")
	}
	foundInjected := false
	for _, tr := range pubT.Trackers {
		if strings.Contains(tr.Announce, "public.tracker.two") {
			foundInjected = true
		}
	}
	if !foundInjected {
		t.Fatalf("expected public torrent to receive hot-injected tracker, got %+v", pubT.Trackers)
	}
}

func TestPTFeedTagAndGlobalPTModeIsolation(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := st.Config()
	cfg.RSSFeeds = append(cfg.RSSFeeds, config.RSSFeed{
		ID:      "my-pt-feed",
		Name:    "Private PT Feed",
		URL:     "https://pt.example.org/rss.php",
		Enabled: true,
		IsPT:    true,
	})
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	_ = st.UpdateState(true, func(s *store.State) {
		s.CachedTrackers = []string{"udp://public.tracker.cached:1337/announce"}
	})

	eng, err := NewWithOptions(st, Options{DisableNetwork: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	// 1. Torrent from an IsPT=true feed must never receive public trackers.
	ptFeedRaw := makeTestTorrent("no-private-flag-pt", false, "https://pt.example.org/announce?passkey=abc")
	rec, err := eng.AddTorrentBytes(ptFeedRaw, "rss", "my-pt-feed")
	if err != nil {
		t.Fatalf("add from PT feed failed: %v", err)
	}
	if !rec.Private {
		t.Fatal("expected Private=true for torrent from IsPT feed")
	}

	eng.InjectTrackers([]string{"udp://public.tracker.hot:6969/announce"})
	ptT, ok := eng.MockServer().TorrentByHash(rec.InfoHash)
	if !ok {
		t.Fatal("IsPT torrent missing in Transmission mock")
	}
	for _, tr := range ptT.Trackers {
		if strings.Contains(tr.Announce, "public.tracker") {
			t.Fatalf("IsPT feed torrent polluted with public tracker: %s", tr.Announce)
		}
	}

	// 2. Enabling GlobalPTMode must disable DHT/PEX via Transmission session-set and block ALL tracker injection.
	cfg.GlobalPTMode = true
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	eng.ApplyConfig(cfg)
	if !eng.Overview().GlobalPTMode {
		t.Fatal("expected Overview.GlobalPTMode=true")
	}
	sess := eng.MockServer().Session()
	if sess.DHTEnabled || sess.PEXEnabled || sess.LPDEnabled {
		t.Fatalf("expected Transmission DHT/PEX/LPD disabled in GlobalPTMode, got %+v", sess)
	}

	pubRaw := makeTestTorrent("manual-torrent-in-global-pt", false, "https://site.example.org/announce")
	rec2, err := eng.AddTorrentBytes(pubRaw, "manual", "")
	if err != nil {
		t.Fatalf("add torrent in global PT mode failed: %v", err)
	}
	if !rec2.Private {
		t.Fatal("expected Private=true in GlobalPTMode")
	}
	eng.InjectTrackers([]string{"udp://public.tracker.blocked:1337/announce"})
	t2, _ := eng.MockServer().TorrentByHash(rec2.InfoHash)
	for _, tr := range t2.Trackers {
		if strings.Contains(tr.Announce, "public.tracker") {
			t.Fatalf("torrent polluted with public tracker while GlobalPTMode is enabled: %s", tr.Announce)
		}
	}
}

func TestTransmissionPeersAndMonthlyDelta(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	eng, err := NewWithOptions(st, Options{DisableNetwork: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	// Seed a torrent with existing historical traffic (should be adopted as baseline, not counted as monthly delta).
	ih := "1234567890abcdef1234567890abcdef12345678"
	eng.MockServer().SeedTorrent(transmission.Torrent{
		HashString:              ih,
		Name:                    "linux-iso",
		Status:                  transmission.StatusSeed,
		TotalSize:               2 * bytesPerGB,
		SizeWhenDone:            2 * bytesPerGB,
		HaveValid:               2 * bytesPerGB,
		PercentDone:             1,
		MetadataPercentComplete: 1,
		RateUpload:              512000,
		UploadedEver:            5 * bytesPerGB,
		DownloadedEver:          2 * bytesPerGB,
		PeersConnected:          1,
		Peers: []transmission.PeerInfo{
			{
				Address:      "203.0.113.5",
				Port:         51413,
				ClientName:   "qBittorrent 5.0",
				FlagStr:      "TDE",
				Progress:     0.65,
				RateToPeer:   512000,
				RateToClient: 0,
				IsUTP:        true,
				IsEncrypted:  true,
				IsIncoming:   true,
			},
		},
	})
	eng.sampleOnce()

	ov := eng.Overview()
	if !ov.BackendOnline || ov.Monthly.Uploaded != 0 || ov.DiskUsedBytes != 2*bytesPerGB {
		t.Fatalf("unexpected baseline overview: %+v", ov)
	}
	peers := eng.Peers()
	if len(peers) != 1 || peers[0].Network != "uTP" || !peers[0].Encrypted || !peers[0].Incoming || peers[0].Flags != "TDE" {
		t.Fatalf("unexpected native transmission peers: %+v", peers)
	}

	// Simulate +100MB upload delta.
	tr, _ := eng.MockServer().TorrentByHash(ih)
	tr.UploadedEver += 100 * 1024 * 1024
	eng.MockServer().SeedTorrent(tr)
	eng.sampleOnce()

	ov2 := eng.Overview()
	if ov2.Monthly.Uploaded != 100*1024*1024 {
		t.Fatalf("expected 100MB monthly delta, got %d", ov2.Monthly.Uploaded)
	}
}
