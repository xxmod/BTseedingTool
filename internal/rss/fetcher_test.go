package rss

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/text/encoding/simplifiedchinese"

	"btseeder/internal/config"
	"btseeder/internal/engine"
	"btseeder/internal/store"
)

func TestParseRSSAndAtom(t *testing.T) {
	rssXML := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>Test Feed</title>
    <item>
      <title>Ubuntu 24.04 ISO</title>
      <guid>ubuntu-2404</guid>
      <enclosure url="https://releases.ubuntu.com/24.04/ubuntu.iso.torrent" length="2147483648" type="application/x-bittorrent"/>
    </item>
    <item>
      <title>Arch Linux Magnet</title>
      <guid>arch-mag</guid>
      <description><![CDATA[Download: magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=Arch]]></description>
    </item>
  </channel>
</rss>`)

	items, err := ParseFeed(rssXML)
	if err != nil {
		t.Fatalf("ParseFeed RSS failed: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(items))
	}
	if items[0].IsMagnet || items[0].Target != "https://releases.ubuntu.com/24.04/ubuntu.iso.torrent" || items[0].ExpectedSize != 2147483648 {
		t.Fatalf("unexpected item 0: %+v", items[0])
	}
	if !items[1].IsMagnet || items[1].DedupeKey != "arch-mag" {
		t.Fatalf("unexpected item 1: %+v", items[1])
	}

	atomXML := []byte(`<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <entry>
    <title>Debian ISO</title>
    <id>deb-12</id>
    <link href="https://cdimage.debian.org/debian.iso.torrent" type="application/x-bittorrent" />
  </entry>
</feed>`)

	atomItems, err := ParseFeed(atomXML)
	if err != nil || len(atomItems) != 1 || atomItems[0].IsMagnet {
		t.Fatalf("ParseFeed Atom unexpected: items=%+v err=%v", atomItems, err)
	}
}

func TestParsePTNexusPHPTorznabAndNyaa(t *testing.T) {
	// 1. NexusPHP PT feed: <link> is details.php, real download is in <enclosure> with passkey.
	nexusXML := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <item>
      <title>[Free] Sample PT Release</title>
      <link>https://pt.example.org/details.php?id=9981</link>
      <enclosure url="https://pt.example.org/download.php?id=9981&amp;passkey=secretkey123" length="4294967296" type="application/x-bittorrent"/>
      <guid isPermaLink="false">9981</guid>
    </item>
  </channel>
</rss>`)
	items, err := ParseSource(nexusXML, "application/rss+xml", "https://pt.example.org/torrentrss.php")
	if err != nil || len(items) != 1 {
		t.Fatalf("NexusPHP parse failed: items=%+v err=%v", items, err)
	}
	if items[0].IsMagnet || !strings.Contains(items[0].Target, "download.php?id=9981&passkey=secretkey123") {
		t.Fatalf("expected download.php enclosure, got %+v", items[0])
	}
	if items[0].ExpectedSize != 4294967296 {
		t.Fatalf("expected size 4GiB, got %d", items[0].ExpectedSize)
	}

	// 2. Torznab (Jackett/Prowlarr) feed with torznab:attr
	torznabXML := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed">
  <channel>
    <item>
      <title>Jackett Result</title>
      <guid>jkt-1</guid>
      <torznab:attr name="size" value="1073741824"/>
      <torznab:attr name="infohash" value="abcdef0123456789abcdef0123456789abcdef01"/>
    </item>
  </channel>
</rss>`)
	tItems, err := ParseSource(torznabXML, "application/xml", "")
	if err != nil || len(tItems) != 1 {
		t.Fatalf("Torznab parse failed: items=%+v err=%v", tItems, err)
	}
	if !tItems[0].IsMagnet || !strings.Contains(tItems[0].Target, "urn:btih:abcdef0123456789abcdef0123456789abcdef01") {
		t.Fatalf("expected synthesized magnet from torznab infohash, got %+v", tItems[0])
	}
	if tItems[0].ExpectedSize != 1073741824 {
		t.Fatalf("expected 1GiB, got %d", tItems[0].ExpectedSize)
	}

	// 3. Nyaa feed with nyaa:infoHash and human-readable nyaa:size
	nyaaXML := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:nyaa="https://nyaa.si/xmlns/nyaa">
  <channel>
    <item>
      <title>[SubGroup] Open Anime 01</title>
      <guid>nyaa-1</guid>
      <nyaa:infoHash>111122223333444455556666777788889999aaaa</nyaa:infoHash>
      <nyaa:size>1.5 GiB</nyaa:size>
    </item>
  </channel>
</rss>`)
	nItems, err := ParseSource(nyaaXML, "application/xml", "")
	if err != nil || len(nItems) != 1 || !nItems[0].IsMagnet {
		t.Fatalf("Nyaa parse failed: items=%+v err=%v", nItems, err)
	}
	if nItems[0].ExpectedSize < 1500*1024*1024 {
		t.Fatalf("expected ~1.5 GiB parsed size, got %d", nItems[0].ExpectedSize)
	}
}

func TestParseGBKJSONHTMLAndPlainText(t *testing.T) {
	// 1. GBK-encoded Chinese RSS
	utf8XML := `<?xml version="1.0" encoding="GBK"?>
<rss version="2.0"><channel><item>
  <title>中文高清开源纪录片</title>
  <guid>gbk-1</guid>
  <enclosure url="https://cn.example.org/dl.torrent" type="application/x-bittorrent"/>
</item></channel></rss>`
	gbkBytes, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte(utf8XML))
	if err != nil {
		t.Fatal(err)
	}
	items, err := ParseSource(gbkBytes, "application/xml; charset=gbk", "")
	if err != nil || len(items) != 1 || items[0].Title != "中文高清开源纪录片" {
		t.Fatalf("GBK RSS parse failed: items=%+v err=%v", items, err)
	}

	// 2. JSON API (e.g. YTS / custom JSON feed)
	jsonBody := []byte(`{
		"data": {
			"movies": [{
				"title": "Big Buck Bunny",
				"torrents": [{
					"hash": "AABBCCDDEEFF00112233445566778899AABBCCDD",
					"size_bytes": 536870912
				}]
			}]
		}
	}`)
	jItems, err := ParseSource(jsonBody, "application/json", "")
	if err != nil || len(jItems) != 1 || !jItems[0].IsMagnet || jItems[0].ExpectedSize != 536870912 {
		t.Fatalf("JSON parse failed: items=%+v err=%v", jItems, err)
	}

	// 3. HTML directory listing (relative .torrent link + magnet)
	htmlBody := []byte(`<!doctype html><html><body>
		<a href="ubuntu-24.04.iso.torrent">Ubuntu 24.04</a>
		<a href="magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567">Magnet Mirror</a>
		<a href="details.php?id=5">Details Page Should Skip</a>
	</body></html>`)
	hItems, err := ParseSource(htmlBody, "text/html", "https://releases.ubuntu.com/24.04/")
	if err != nil || len(hItems) != 2 {
		t.Fatalf("HTML parse failed: items=%+v err=%v", hItems, err)
	}
	if hItems[0].Target != "https://releases.ubuntu.com/24.04/ubuntu-24.04.iso.torrent" {
		t.Fatalf("expected resolved relative URL, got %s", hItems[0].Target)
	}

	// 4. Plain text list with bare infohash and .torrent URL
	txtBody := []byte("# comment\n0123456789abcdef0123456789abcdef01234567\nhttps://example.org/file.torrent\n")
	pItems, err := ParseSource(txtBody, "text/plain", "")
	if err != nil || len(pItems) != 2 || !pItems[0].IsMagnet || pItems[1].IsMagnet {
		t.Fatalf("Plain text parse failed: items=%+v err=%v", pItems, err)
	}
}

func TestParseInternetArchive(t *testing.T) {
	// 1. Archive.org collection-rss.php (items link to /details/<id>)
	archRSS := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>Internet Archive Collection</title>
    <item>
      <title>Sintel Open Movie</title>
      <link>https://archive.org/details/Sintel_2010</link>
      <guid>https://archive.org/details/Sintel_2010</guid>
    </item>
  </channel>
</rss>`)
	rItems, err := ParseSource(archRSS, "application/rss+xml", "https://archive.org/services/collection-rss.php?collection=opensource_movies")
	if err != nil || len(rItems) != 1 {
		t.Fatalf("Archive.org RSS parse failed: items=%+v err=%v", rItems, err)
	}
	want := "https://archive.org/download/Sintel_2010/Sintel_2010_archive.torrent"
	if rItems[0].IsMagnet || rItems[0].Target != want {
		t.Fatalf("expected %s, got %+v", want, rItems[0])
	}

	// 2. Archive.org advancedsearch.php?output=json
	archJSON := []byte(`{
		"response": {
			"numFound": 1,
			"docs": [
				{
					"identifier": "BigBuckBunny_328",
					"title": "Big Buck Bunny",
					"item_size": 734003200
				}
			]
		}
	}`)
	jItems, err := ParseSource(archJSON, "application/json", "https://archive.org/advancedsearch.php?output=json")
	if err != nil || len(jItems) != 1 {
		t.Fatalf("Archive.org JSON parse failed: items=%+v err=%v", jItems, err)
	}
	wantJSON := "https://archive.org/download/BigBuckBunny_328/BigBuckBunny_328_archive.torrent"
	if jItems[0].IsMagnet || jItems[0].Target != wantJSON || jItems[0].ExpectedSize != 734003200 {
		t.Fatalf("unexpected Archive.org JSON item: %+v", jItems[0])
	}
}

func TestSanitizeURLAndCookieForwarding(t *testing.T) {
	sanitized := SanitizeURL("https://pt.example.org/download.php?id=10&passkey=mysecret&token=abc")
	if strings.Contains(sanitized, "mysecret") || strings.Contains(sanitized, "abc") {
		t.Fatalf("sensitive query params leaked: %s", sanitized)
	}

	var gotFeedCookie, gotFeedUA string
	var gotOpts engine.RequestOptions
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotFeedCookie = r.Header.Get("Cookie")
		gotFeedUA = r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = w.Write([]byte(`<?xml version="1.0"?><rss version="2.0"><channel><item>
			<title>PT Item</title>
			<enclosure url="/download.php?id=42&amp;passkey=p1" type="application/x-bittorrent"/>
		</item></channel></rss>`))
	}))
	defer srv.Close()

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := st.Config()
	cfg.RSSFeeds = []config.RSSFeed{
		{
			ID:        "pt-test",
			Name:      "PT Test",
			URL:       srv.URL + "/rss.php",
			Enabled:   true,
			Cookie:    "c_secure_uid=123",
			UserAgent: "CustomPTAgent/2.0",
		},
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}

	mockAdder := &recordingAdder{onURL: func(opts engine.RequestOptions) { gotOpts = opts }}
	fetcher := NewFetcher(st, mockAdder)
	res, err := fetcher.SyncNow(context.Background())
	if err != nil || res.AddedCount != 1 {
		t.Fatalf("SyncNow failed: res=%+v err=%v", res, err)
	}
	if gotFeedCookie != "c_secure_uid=123" || gotFeedUA != "CustomPTAgent/2.0" {
		t.Fatalf("feed headers not sent: cookie=%q ua=%q", gotFeedCookie, gotFeedUA)
	}
	if gotOpts.Cookie != "c_secure_uid=123" || gotOpts.UserAgent != "CustomPTAgent/2.0" {
		t.Fatalf("torrent download headers not forwarded: %+v", gotOpts)
	}
	_ = bytes.Buffer{}
}

type recordingAdder struct {
	onURL    func(opts engine.RequestOptions)
	added    []string
}

func (r *recordingAdder) IsMonthlyTripped() (bool, string)               { return false, "" }
func (r *recordingAdder) PrecheckExpectedSize(int64, string) error       { return nil }
func (r *recordingAdder) AddMagnet(u, _, _ string) (*store.TorrentRecord, error) {
	r.added = append(r.added, u)
	return &store.TorrentRecord{}, nil
}
func (r *recordingAdder) AddTorrentURLWithOptions(_ context.Context, u, _, _ string, opts engine.RequestOptions) (*store.TorrentRecord, error) {
	r.added = append(r.added, u)
	if r.onURL != nil {
		r.onURL(opts)
	}
	return &store.TorrentRecord{}, nil
}

func TestPeerExtractionRankingAndSyncSelection(t *testing.T) {
	// 1. Torznab peers - seeders derivation
	torznabXML := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed">
  <channel><item>
    <title>Torznab Hot</title>
    <guid>t-hot</guid>
    <torznab:attr name="infohash" value="1111111111111111111111111111111111111111"/>
    <torznab:attr name="seeders" value="4"/>
    <torznab:attr name="peers" value="54"/>
  </item></channel>
</rss>`)
	items, err := ParseSource(torznabXML, "application/xml", "")
	if err != nil || len(items) != 1 || items[0].Seeders != 4 || items[0].Leechers != 50 {
		t.Fatalf("expected seeders=4 leechers=50, got items=%+v err=%v", items, err)
	}

	// 2. Direct ranking order check
	list := []FeedItem{
		{Title: "dead_zero_seeders", Seeders: 0, Leechers: 30},
		{Title: "zero_leechers", Seeders: 10, Leechers: 0},
		{Title: "unknown_stats", Seeders: -1, Leechers: -1},
		{Title: "crowded_old", Seeders: 500, Leechers: 50},
		{Title: "small_new", Seeders: 1, Leechers: 5},
		{Title: "big_hot", Seeders: 10, Leechers: 100},
		{Title: "best_ratio_hot", Seeders: 2, Leechers: 50},
	}
	RankItems(list)
	gotOrder := make([]string, len(list))
	for i, it := range list {
		gotOrder[i] = it.Title
	}
	wantOrder := []string{
		"best_ratio_hot",
		"big_hot",
		"small_new",
		"crowded_old",
		"unknown_stats",
		"zero_leechers",
		"dead_zero_seeders",
	}
	for i := range wantOrder {
		if gotOrder[i] != wantOrder[i] {
			t.Fatalf("rank mismatch at %d: got %v, want %v", i, gotOrder, wantOrder)
		}
	}

	// 3. End-to-end Fetcher SyncNow selects top 2 high-leecher/low-seeder items and filters dead/crowded ones.
	nyaaFeed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:nyaa="https://nyaa.si/xmlns/nyaa">
  <channel>
    <item>
      <title>Dead Torrent</title>
      <guid>g1</guid>
      <link>https://nyaa.si/download/1.torrent</link>
      <nyaa:seeders>0</nyaa:seeders>
      <nyaa:leechers>40</nyaa:leechers>
    </item>
    <item>
      <title>Overcrowded Old</title>
      <guid>g2</guid>
      <link>https://nyaa.si/download/2.torrent</link>
      <nyaa:seeders>300</nyaa:seeders>
      <nyaa:leechers>5</nyaa:leechers>
    </item>
    <item>
      <title>Hot Release A</title>
      <guid>g3</guid>
      <link>https://nyaa.si/download/3.torrent</link>
      <nyaa:seeders>2</nyaa:seeders>
      <nyaa:leechers>60</nyaa:leechers>
    </item>
    <item>
      <title>Hot Release B</title>
      <guid>g4</guid>
      <link>https://nyaa.si/download/4.torrent</link>
      <nyaa:seeders>5</nyaa:seeders>
      <nyaa:leechers>80</nyaa:leechers>
    </item>
  </channel>
</rss>`))
	}))
	defer nyaaFeed.Close()

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := st.Config()
	cfg.RSSMaxAddPerSync = 2
	cfg.RSSPrioritizePeers = true
	cfg.RSSMinSeeders = 1
	cfg.RSSMaxSeeders = 100
	cfg.RSSFeeds = []config.RSSFeed{
		{ID: "nyaa-test", Name: "Nyaa Test", URL: nyaaFeed.URL, Enabled: true},
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}

	rec := &recordingAdder{}
	f := NewFetcher(st, rec)
	res, err := f.SyncNow(context.Background())
	if err != nil || res.AddedCount != 2 {
		t.Fatalf("SyncNow failed: res=%+v err=%v", res, err)
	}
	if len(rec.added) != 2 || rec.added[0] != "https://nyaa.si/download/3.torrent" || rec.added[1] != "https://nyaa.si/download/4.torrent" {
		t.Fatalf("expected hot releases 3 then 4, got %v", rec.added)
	}
}
