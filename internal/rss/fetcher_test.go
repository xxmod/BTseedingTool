package rss

import "testing"

func TestParseRSSAndAtom(t *testing.T) {
	rssXML := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>Test Feed</title>
    <item>
      <title>Ubuntu 24.04 ISO</title>
      <guid>ubuntu-2404</guid>
      <enclosure url="https://releases.ubuntu.com/24.04/ubuntu.iso.torrent" type="application/x-bittorrent"/>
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
	if items[0].IsMagnet || items[0].Target != "https://releases.ubuntu.com/24.04/ubuntu.iso.torrent" {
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
