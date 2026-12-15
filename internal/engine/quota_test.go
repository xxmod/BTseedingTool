package engine

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"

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

func TestNormalizeTarget(t *testing.T) {
	// Bare 40-char hex -> v1 magnet
	if got, ok := NormalizeTarget("0123456789ABCDEF0123456789abcdef01234567"); !ok || got != "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("hex40 failed: got=%q ok=%v", got, ok)
	}
	// Bare 32-char base32 -> v1 magnet
	if got, ok := NormalizeTarget("ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"); !ok || !strings.HasPrefix(got, "magnet:?xt=urn:btih:") {
		t.Fatalf("base32 failed: got=%q ok=%v", got, ok)
	}
	// Bare 64-char SHA-256 hex -> BEP 52 v2 magnet
	h64 := strings.Repeat("a", 64)
	if got, ok := NormalizeTarget(h64); !ok || got != "magnet:?xt=urn:btmh:1220"+h64 {
		t.Fatalf("hex64 v2 failed: got=%q ok=%v", got, ok)
	}
	// Internet Archive details page -> canonical _archive.torrent URL
	if got, ok := NormalizeTarget("https://archive.org/details/BigBuckBunny_328?tab=about"); ok || got != "https://archive.org/download/BigBuckBunny_328/BigBuckBunny_328_archive.torrent" {
		t.Fatalf("archive.org details failed: got=%q ok=%v", got, ok)
	}
	// HTTP URL -> not magnet
	if got, ok := NormalizeTarget("https://pt.example.org/download.php?id=1"); ok || got != "https://pt.example.org/download.php?id=1" {
		t.Fatalf("http url failed: got=%q ok=%v", got, ok)
	}
}

func makeTestTorrent(t *testing.T, name string, private bool, announce string) []byte {
	t.Helper()
	priv := private
	info := metainfo.Info{
		Name:        name,
		PieceLength: 16384,
		Length:      1024,
		Pieces:      make([]byte, 20),
	}
	if private {
		info.Private = &priv
	}
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	mi := metainfo.MetaInfo{
		Announce:  announce,
		InfoBytes: infoBytes,
	}
	var buf bytes.Buffer
	if err := mi.Write(&buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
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

	privRaw := makeTestTorrent(t, "pt-private-file", true, "https://pt.example.org/announce?passkey=xyz")
	pubRaw := makeTestTorrent(t, "public-iso-file", false, "https://open.example.org/announce")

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

	// Inspect underlying active torrent announce lists.
	eng.mu.RLock()
	privT := eng.active[privRec.InfoHash].t
	pubT := eng.active[pubRec.InfoHash].t
	eng.mu.RUnlock()

	privMI := privT.Metainfo()
	for _, tier := range privMI.UpvertedAnnounceList() {
		for _, tr := range tier {
			if strings.Contains(tr, "public.tracker") {
				t.Fatalf("private PT torrent was polluted with public tracker: %s", tr)
			}
		}
	}

	pubMI := pubT.Metainfo()
	foundInjected := false
	for _, tier := range pubMI.UpvertedAnnounceList() {
		for _, tr := range tier {
			if strings.Contains(tr, "public.tracker.two") {
				foundInjected = true
			}
		}
	}
	if !foundInjected {
		t.Fatal("expected public torrent to receive hot-injected tracker")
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

	// 1. A torrent without private=1 in metainfo, but fetched from an IsPT=true feed,
	// must be treated as Private and must NEVER receive public trackers.
	ptFeedRaw := makeTestTorrent(t, "no-private-flag-pt", false, "https://pt.example.org/announce?passkey=abc")
	rec, err := eng.AddTorrentBytes(ptFeedRaw, "rss", "my-pt-feed")
	if err != nil {
		t.Fatalf("add from PT feed failed: %v", err)
	}
	if !rec.Private {
		t.Fatal("expected Private=true for torrent from IsPT feed")
	}

	eng.InjectTrackers([]string{"udp://public.tracker.hot:6969/announce"})
	eng.mu.RLock()
	ptT := eng.active[rec.InfoHash].t
	eng.mu.RUnlock()
	ptMI := ptT.Metainfo()
	for _, tier := range ptMI.UpvertedAnnounceList() {
		for _, tr := range tier {
			if strings.Contains(tr, "public.tracker") {
				t.Fatalf("IsPT feed torrent polluted with public tracker: %s", tr)
			}
		}
	}

	// 2. Enabling GlobalPTMode must hot-rebuild the client and block ALL public tracker injection globally.
	cfg.GlobalPTMode = true
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	eng.ApplyConfig(cfg)
	if !eng.Overview().GlobalPTMode {
		t.Fatal("expected Overview.GlobalPTMode=true")
	}

	pubRaw := makeTestTorrent(t, "manual-torrent-in-global-pt", false, "https://site.example.org/announce")
	rec2, err := eng.AddTorrentBytes(pubRaw, "manual", "")
	if err != nil {
		t.Fatalf("add torrent in global PT mode failed: %v", err)
	}
	if !rec2.Private {
		t.Fatal("expected Private=true in GlobalPTMode")
	}
	eng.InjectTrackers([]string{"udp://public.tracker.blocked:1337/announce"})
	eng.mu.RLock()
	t2 := eng.active[rec2.InfoHash].t
	eng.mu.RUnlock()
	t2MI := t2.Metainfo()
	for _, tier := range t2MI.UpvertedAnnounceList() {
		for _, tr := range tier {
			if strings.Contains(tr, "public.tracker") {
				t.Fatalf("torrent polluted with public tracker while GlobalPTMode is enabled: %s", tr)
			}
		}
	}
}
