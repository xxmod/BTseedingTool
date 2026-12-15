package rss

import (
	"bufio"
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"math"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/transform"

	"btseeder/internal/engine"
)

var (
	magnetAnyRe   = regexp.MustCompile(`magnet:\?xt=urn:(?:btih:[A-Za-z0-9]{32,40}|btmh:1220[0-9a-fA-F]{64})[^\s"'<>]*`)
	torrentLinkRe = regexp.MustCompile(`https?://[^\s"'<>]+\.torrent(?:\?[^\s"'<>]*)?`)
	hrefRe        = regexp.MustCompile(`(?is)<a\b[^>]*?\bhref\s*=\s*(?:"([^"]+)"|'([^']+)'|([^\s"'<>]+))[^>]*>(.*?)</a>`)
	tagStripRe    = regexp.MustCompile(`<[^>]+>`)
	xmlEncRe      = regexp.MustCompile(`(?i)(<\?xml[^>]*?\bencoding\s*=\s*["'])([^"']+)(["'][^>]*\?>)`)
	metaCharsetRe = regexp.MustCompile(`(?i)charset\s*=\s*["']?([A-Za-z0-9_\-]+)`)
	humanSizeRe   = regexp.MustCompile(`(?i)^\s*([0-9]+(?:\.[0-9]+)?)\s*(b|kb|kib|mb|mib|gb|gib|tb|tib)\s*$`)
	hex40Re       = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
	hex64Re       = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	base32Re      = regexp.MustCompile(`^[A-Z2-7a-z]{32}$`)
	descSeedersRe = regexp.MustCompile(`(?i)\b(?:seeders?|seeds?)\s*[:：=]\s*(\d+)`)
	descLeechRe   = regexp.MustCompile(`(?i)\b(?:leechers?|leech(?:ing)?)\s*[:：=]\s*(\d+)`)
)

// FeedItem represents a parsed torrent entry from RSS, Atom, JSON, HTML, or plain text sources.
type FeedItem struct {
	Title        string
	Target       string
	IsMagnet     bool
	DedupeKey    string
	ExpectedSize int64
	Seeders      int // -1 if not provided by source
	Leechers     int // -1 if not provided by source
}

// ParseFeed parses RSS/Atom XML with UTF-8/non-UTF-8 encoding detection (kept for backward compatibility).
func ParseFeed(data []byte) ([]FeedItem, error) {
	return ParseSource(data, "", "")
}

// ParseSource auto-detects and parses RSS 2.0 (including Torznab/NexusPHP/Nyaa/torrent namespaces),
// Atom, JSON Feed/API, HTML directory/listing pages, and plain-text torrent/magnet lists.
func ParseSource(raw []byte, contentType, baseURL string) ([]FeedItem, error) {
	utf8Bytes := decodeToUTF8(raw, contentType)
	trimmed := bytes.TrimSpace(utf8Bytes)
	if len(trimmed) == 0 {
		return nil, errors.New("订阅源返回内容为空")
	}

	ctLower := strings.ToLower(contentType)

	// 1. JSON Feed / API JSON
	if strings.Contains(ctLower, "json") || trimmed[0] == '{' || trimmed[0] == '[' {
		if items, err := parseJSONSource(trimmed, baseURL); err == nil && len(items) > 0 {
			return dedupeItems(items), nil
		}
	}

	// 2. XML: RSS 2.0 / Atom / Torznab / NexusPHP / Nyaa
	looksXML := strings.Contains(ctLower, "xml") ||
		strings.Contains(ctLower, "rss") ||
		strings.Contains(ctLower, "atom") ||
		bytes.HasPrefix(trimmed, []byte("<?xml")) ||
		bytes.Contains(bytes.ToLower(trimmed[:minInt(len(trimmed), 512)]), []byte("<rss")) ||
		bytes.Contains(bytes.ToLower(trimmed[:minInt(len(trimmed), 512)]), []byte("<feed"))

	if looksXML {
		if items, err := parseXMLFeed(trimmed, baseURL); err == nil && len(items) > 0 {
			return dedupeItems(items), nil
		}
	}

	// 3. HTML page (e.g. open-source ISO mirror directory or BT listing page)
	looksHTML := strings.Contains(ctLower, "html") ||
		bytes.Contains(bytes.ToLower(trimmed[:minInt(len(trimmed), 512)]), []byte("<html")) ||
		bytes.Contains(bytes.ToLower(trimmed[:minInt(len(trimmed), 512)]), []byte("<!doctype html")) ||
		bytes.Contains(bytes.ToLower(trimmed), []byte("<a "))
	if looksHTML {
		if items := parseHTMLSource(string(trimmed), baseURL); len(items) > 0 {
			return dedupeItems(items), nil
		}
	}

	// 4. Plain-text list of magnets, .torrent URLs, or infohashes
	if items := parsePlainTextSource(string(trimmed), baseURL); len(items) > 0 {
		return dedupeItems(items), nil
	}

	// 5. Fallback XML attempt even if Content-Type was text/plain without <?xml header
	if !looksXML {
		if items, err := parseXMLFeed(trimmed, baseURL); err == nil && len(items) > 0 {
			return dedupeItems(items), nil
		}
	}

	return nil, errors.New("未在订阅源中解析到任何有效的种子或磁力链接（支持 RSS/Atom/Torznab/NexusPHP/JSON/HTML/纯文本）")
}

// --- XML (RSS 2.0 + Atom + Torznab + NexusPHP + Nyaa + torrent:*) ---

type rawXMLItem struct {
	title         string
	guid          string
	enclosureURL  string
	enclosureType string
	enclosureLen  int64
	linkURL       string
	atomLinks     []atomLinkInfo
	magnetURI     string
	infoHash      string
	sizeBytes     int64
	seeders       int
	leechers      int
	peers         int
	body          strings.Builder
}

type atomLinkInfo struct {
	href   string
	rel    string
	typ    string
	length int64
}

func parseXMLFeed(data []byte, baseURL string) ([]FeedItem, error) {
	// Replace non-UTF-8 encoding declaration because data is already decoded to UTF-8.
	cleaned := xmlEncRe.ReplaceAll(data, []byte("${1}UTF-8${3}"))
	dec := xml.NewDecoder(bytes.NewReader(cleaned))
	dec.Strict = false
	dec.Entity = xml.HTMLEntity
	dec.CharsetReader = charsetReader

	var items []FeedItem
	var cur *rawXMLItem
	var depthInItem int
	var elemStack []string

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			// Return already-parsed items on trailing malformed XML.
			if len(items) > 0 {
				return items, nil
			}
			return nil, err
		}

		switch t := tok.(type) {
		case xml.StartElement:
			local := strings.ToLower(t.Name.Local)
			if cur == nil && (local == "item" || local == "entry") {
				cur = &rawXMLItem{seeders: -1, leechers: -1, peers: -1}
				depthInItem = 1
				elemStack = elemStack[:0]
				continue
			}
			if cur == nil {
				continue
			}
			depthInItem++
			elemStack = append(elemStack, local)

			switch local {
			case "enclosure":
				var u, typ string
				var ln int64
				for _, a := range t.Attr {
					switch strings.ToLower(a.Name.Local) {
					case "url":
						u = strings.TrimSpace(html.UnescapeString(a.Value))
					case "type":
						typ = strings.TrimSpace(a.Value)
					case "length":
						ln = parseSize(a.Value)
					}
				}
				if u != "" && cur.enclosureURL == "" {
					cur.enclosureURL = u
					cur.enclosureType = typ
					cur.enclosureLen = ln
				}
			case "link":
				// Atom <link href="..." rel="..." type="..." length="..."/>
				var li atomLinkInfo
				for _, a := range t.Attr {
					switch strings.ToLower(a.Name.Local) {
					case "href":
						li.href = strings.TrimSpace(html.UnescapeString(a.Value))
					case "rel":
						li.rel = strings.ToLower(strings.TrimSpace(a.Value))
					case "type":
						li.typ = strings.ToLower(strings.TrimSpace(a.Value))
					case "length":
						li.length = parseSize(a.Value)
					}
				}
				if li.href != "" {
					cur.atomLinks = append(cur.atomLinks, li)
				}
			case "attr":
				// Torznab / Newznab: <torznab:attr name="magneturl|infohash|size|..." value="..."/>
				var name, val string
				for _, a := range t.Attr {
					switch strings.ToLower(a.Name.Local) {
					case "name":
						name = strings.ToLower(strings.TrimSpace(a.Value))
					case "value":
						val = strings.TrimSpace(html.UnescapeString(a.Value))
					}
				}
				applyTorznabAttr(cur, name, val)
			}

		case xml.CharData:
			if cur == nil || len(elemStack) == 0 {
				continue
			}
			text := strings.TrimSpace(string(t))
			if text == "" {
				continue
			}
			top := elemStack[len(elemStack)-1]
			switch top {
			case "title":
				if cur.title == "" {
					cur.title = text
				}
			case "guid", "id":
				if cur.guid == "" {
					cur.guid = text
				}
			case "link":
				if cur.linkURL == "" {
					cur.linkURL = html.UnescapeString(text)
				}
			case "magneturi", "magnet", "magnet_uri", "magneturl":
				if cur.magnetURI == "" {
					cur.magnetURI = html.UnescapeString(text)
				}
			case "infohash", "info_hash", "hash":
				if cur.infoHash == "" {
					cur.infoHash = text
				}
			case "size", "contentlength", "length":
				if sz := parseSize(text); sz > 0 && cur.sizeBytes == 0 {
					cur.sizeBytes = sz
				}
			case "seeders", "seeds":
				if n, ok := parseNonNegInt(text); ok && cur.seeders < 0 {
					cur.seeders = n
				}
			case "leechers", "leech":
				if n, ok := parseNonNegInt(text); ok && cur.leechers < 0 {
					cur.leechers = n
				}
			case "peers":
				if n, ok := parseNonNegInt(text); ok && cur.peers < 0 {
					cur.peers = n
				}
			case "description", "summary", "content", "encoded":
				cur.body.WriteString(text)
				cur.body.WriteByte(' ')
			}

		case xml.EndElement:
			if cur == nil {
				continue
			}
			depthInItem--
			if len(elemStack) > 0 {
				elemStack = elemStack[:len(elemStack)-1]
			}
			if depthInItem <= 0 {
				if fi, ok := buildXMLFeedItem(cur, baseURL); ok {
					items = append(items, fi)
				}
				cur = nil
			}
		}
	}

	return items, nil
}

func applyTorznabAttr(cur *rawXMLItem, name, val string) {
	if val == "" {
		return
	}
	switch name {
	case "magneturl", "magneturi", "magnet":
		if cur.magnetURI == "" {
			cur.magnetURI = val
		}
	case "infohash", "hash":
		if cur.infoHash == "" {
			cur.infoHash = val
		}
	case "size":
		if sz := parseSize(val); sz > 0 {
			cur.sizeBytes = sz
		}
	case "downloadurl", "torrenturl":
		if cur.enclosureURL == "" {
			cur.enclosureURL = val
		}
	case "seeders", "seeds":
		if n, ok := parseNonNegInt(val); ok {
			cur.seeders = n
		}
	case "leechers", "leech":
		if n, ok := parseNonNegInt(val); ok {
			cur.leechers = n
		}
	case "peers":
		if n, ok := parseNonNegInt(val); ok {
			cur.peers = n
		}
	}
}

func buildXMLFeedItem(cur *rawXMLItem, baseURL string) (FeedItem, bool) {
	size := cur.sizeBytes
	if cur.enclosureLen > size {
		size = cur.enclosureLen
	}

	target, isMag := resolveXMLTarget(cur, baseURL)
	if target == "" {
		return FeedItem{}, false
	}

	seeders := cur.seeders
	leechers := cur.leechers
	// In Torznab, "peers" is typically seeders + leechers.
	if leechers < 0 && cur.peers >= 0 {
		if seeders >= 0 {
			leechers = cur.peers - seeders
			if leechers < 0 {
				leechers = 0
			}
		} else {
			leechers = cur.peers
		}
	}
	// Fallback parse from description if explicit tags were missing.
	if seeders < 0 || leechers < 0 {
		body := cur.body.String()
		if seeders < 0 {
			if m := descSeedersRe.FindStringSubmatch(body); len(m) == 2 {
				if n, ok := parseNonNegInt(m[1]); ok {
					seeders = n
				}
			}
		}
		if leechers < 0 {
			if m := descLeechRe.FindStringSubmatch(body); len(m) == 2 {
				if n, ok := parseNonNegInt(m[1]); ok {
					leechers = n
				}
			}
		}
	}

	key := strings.TrimSpace(cur.guid)
	if key == "" {
		if cur.infoHash != "" {
			key = strings.ToLower(cur.infoHash)
		} else {
			key = target
		}
	}

	title := strings.TrimSpace(cur.title)
	if title == "" {
		title = SanitizeURL(target)
	}

	return FeedItem{
		Title:        title,
		Target:       target,
		IsMagnet:     isMag,
		DedupeKey:    key,
		ExpectedSize: size,
		Seeders:      seeders,
		Leechers:     leechers,
	}, true
}

func resolveXMLTarget(cur *rawXMLItem, baseURL string) (string, bool) {
	// 1. Prefer explicit torrent <enclosure> (PT/NexusPHP feeds carry passkey .torrent here).
	if cur.enclosureURL != "" {
		u := resolveURL(baseURL, cur.enclosureURL)
		if strings.HasPrefix(strings.ToLower(u), "magnet:") {
			return u, true
		}
		if strings.Contains(strings.ToLower(cur.enclosureType), "bittorrent") || looksLikeTorrentDownloadURL(u) {
			return u, false
		}
	}

	// 2. Atom enclosure / torrent links.
	for _, al := range cur.atomLinks {
		u := resolveURL(baseURL, al.href)
		if strings.HasPrefix(strings.ToLower(u), "magnet:") {
			return u, true
		}
		if strings.Contains(al.typ, "bittorrent") || al.rel == "enclosure" || looksLikeTorrentDownloadURL(u) {
			return u, false
		}
	}

	// 3. Explicit magnet tags (Torznab / torrent:magnetURI / magnet).
	if cur.magnetURI != "" {
		if norm, ok := engine.NormalizeTarget(cur.magnetURI); ok {
			return norm, true
		}
	}

	// 4. Direct <link> pointing to magnet, torrent download, or Internet Archive details page.
	if cur.linkURL != "" {
		u := resolveURL(baseURL, cur.linkURL)
		if strings.HasPrefix(strings.ToLower(u), "magnet:") {
			return u, true
		}
		if looksLikeTorrentDownloadURL(u) {
			return u, false
		}
		if archURL, ok := engine.ArchiveDetailsToTorrent(u); ok {
			return archURL, false
		}
	}
	if cur.guid != "" {
		if archURL, ok := engine.ArchiveDetailsToTorrent(cur.guid); ok {
			return archURL, false
		}
	}

	// 5. Bare infoHash (Nyaa / Torznab / bt:infoHash) -> synthesize magnet URI with display name.
	if cur.infoHash != "" {
		if mag := buildMagnetFromHash(cur.infoHash, cur.title); mag != "" {
			return mag, true
		}
	}

	// 6. Fallback scan in description/content HTML.
	body := html.UnescapeString(cur.body.String())
	if m := magnetAnyRe.FindString(body); m != "" {
		return m, true
	}
	if u := torrentLinkRe.FindString(body); u != "" {
		return resolveURL(baseURL, u), false
	}

	// 7. Last resort: if enclosure URL exists with non-standard type (e.g. application/octet-stream).
	if cur.enclosureURL != "" {
		u := resolveURL(baseURL, cur.enclosureURL)
		if strings.HasPrefix(strings.ToLower(u), "http://") || strings.HasPrefix(strings.ToLower(u), "https://") {
			return u, false
		}
	}

	return "", false
}

// --- JSON Feed / BT API JSON ---

func parseJSONSource(data []byte, baseURL string) ([]FeedItem, error) {
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	var out []FeedItem
	walkJSONObjects(raw, baseURL, &out)
	return out, nil
}

func walkJSONObjects(v any, baseURL string, out *[]FeedItem) {
	switch node := v.(type) {
	case []any:
		for _, elem := range node {
			walkJSONObjects(elem, baseURL, out)
		}
	case map[string]any:
		if fi, ok := extractFromJSONMap(node, baseURL); ok {
			*out = append(*out, fi)
		}
		// Recurse into common list containers (JSON Feed "items", Jackett "Results", YTS "movies"/"torrents", Archive.org "response.docs").
		for _, key := range []string{"items", "data", "results", "Results", "torrents", "movies", "list", "entries", "response", "docs"} {
			if child, ok := node[key]; ok {
				walkJSONObjects(child, baseURL, out)
			}
		}
	}
}

func extractFromJSONMap(m map[string]any, baseURL string) (FeedItem, bool) {
	title := firstString(m, "title", "Title", "name", "Name")
	guid := firstString(m, "id", "guid", "Guid", "uid", "identifier")
	size := firstSize(m, "size", "Size", "size_bytes", "item_size", "length", "content_length")
	seeders := firstInt(m, "seeders", "Seeders", "seeds", "Seeds")
	leechers := firstInt(m, "leechers", "Leechers", "leech", "Leech")
	if leechers < 0 {
		if peers := firstInt(m, "peers", "Peers"); peers >= 0 {
			if seeders >= 0 && peers >= seeders {
				leechers = peers - seeders
			} else {
				leechers = peers
			}
		}
	}

	// Check magnet first if explicitly provided.
	if mag := firstString(m, "magnet", "magnet_uri", "magnetUri", "MagnetUri", "magnet_url", "magnetUrl"); mag != "" {
		if norm, ok := engine.NormalizeTarget(mag); ok {
			key := guid
			if key == "" {
				key = norm
			}
			return FeedItem{Title: fallbackTitle(title, norm), Target: norm, IsMagnet: true, DedupeKey: key, ExpectedSize: size, Seeders: seeders, Leechers: leechers}, true
		}
	}

	// Check explicit torrent download URL or Archive.org details URL.
	for _, k := range []string{"torrent_url", "torrentUrl", "download_url", "downloadUrl", "Link", "enclosure_url", "url", "link"} {
		u := firstString(m, k)
		if u == "" {
			continue
		}
		u = resolveURL(baseURL, u)
		if strings.HasPrefix(strings.ToLower(u), "magnet:") {
			key := guid
			if key == "" {
				key = u
			}
			return FeedItem{Title: fallbackTitle(title, u), Target: u, IsMagnet: true, DedupeKey: key, ExpectedSize: size, Seeders: seeders, Leechers: leechers}, true
		}
		if archURL, ok := engine.ArchiveDetailsToTorrent(u); ok {
			key := guid
			if key == "" {
				key = archURL
			}
			return FeedItem{Title: fallbackTitle(title, archURL), Target: archURL, IsMagnet: false, DedupeKey: key, ExpectedSize: size, Seeders: seeders, Leechers: leechers}, true
		}
		if k == "torrent_url" || k == "torrentUrl" || k == "download_url" || k == "downloadUrl" || k == "enclosure_url" || looksLikeTorrentDownloadURL(u) {
			key := guid
			if key == "" {
				key = u
			}
			return FeedItem{Title: fallbackTitle(title, u), Target: u, IsMagnet: false, DedupeKey: key, ExpectedSize: size, Seeders: seeders, Leechers: leechers}, true
		}
	}

	// Internet Archive advancedsearch JSON docs carry "identifier" (and optionally "item_size").
	if ident := firstString(m, "identifier"); ident != "" && isArchiveOrgURL(baseURL, m) {
		archURL := fmt.Sprintf("https://archive.org/download/%s/%s_archive.torrent", url.PathEscape(ident), url.PathEscape(ident))
		return FeedItem{
			Title:        fallbackTitle(title, ident),
			Target:       archURL,
			IsMagnet:     false,
			DedupeKey:    "archive:" + ident,
			ExpectedSize: size,
			Seeders:      seeders,
			Leechers:     leechers,
		}, true
	}

	// Check bare infohash (e.g. YTS API).
	if h := firstString(m, "info_hash", "infoHash", "InfoHash", "hash"); h != "" {
		if mag := buildMagnetFromHash(h, title); mag != "" {
			key := guid
			if key == "" {
				key = strings.ToLower(h)
			}
			return FeedItem{Title: fallbackTitle(title, mag), Target: mag, IsMagnet: true, DedupeKey: key, ExpectedSize: size, Seeders: seeders, Leechers: leechers}, true
		}
	}
	return FeedItem{}, false
}

// --- HTML Directory / Listing Page ---

func parseHTMLSource(doc, baseURL string) []FeedItem {
	var out []FeedItem
	seen := make(map[string]struct{})

	matches := hrefRe.FindAllStringSubmatch(doc, -1)
	for _, m := range matches {
		href := m[1]
		if href == "" {
			href = m[2]
		}
		if href == "" {
			href = m[3]
		}
		href = strings.TrimSpace(html.UnescapeString(href))
		if href == "" || strings.HasPrefix(href, "#") || strings.HasPrefix(strings.ToLower(href), "javascript:") {
			continue
		}
		linkText := strings.TrimSpace(html.UnescapeString(tagStripRe.ReplaceAllString(m[4], "")))
		resolved := resolveURL(baseURL, href)
		lower := strings.ToLower(resolved)

		if strings.HasPrefix(lower, "magnet:") {
			if _, ok := seen[resolved]; !ok {
				seen[resolved] = struct{}{}
				out = append(out, FeedItem{
					Title:     fallbackTitle(linkText, resolved),
					Target:    resolved,
					IsMagnet:  true,
					DedupeKey: resolved,
					Seeders:   -1,
					Leechers:  -1,
				})
			}
			continue
		}
		if looksLikeTorrentDownloadURL(resolved) {
			if _, ok := seen[resolved]; !ok {
				seen[resolved] = struct{}{}
				out = append(out, FeedItem{
					Title:     fallbackTitle(linkText, resolved),
					Target:    resolved,
					IsMagnet:  false,
					DedupeKey: resolved,
					Seeders:   -1,
					Leechers:  -1,
				})
			}
		}
	}

	// Also capture raw magnets embedded outside <a> tags.
	for _, m := range magnetAnyRe.FindAllString(html.UnescapeString(doc), -1) {
		if _, ok := seen[m]; !ok {
			seen[m] = struct{}{}
			out = append(out, FeedItem{
				Title:     SanitizeURL(m),
				Target:    m,
				IsMagnet:  true,
				DedupeKey: m,
				Seeders:   -1,
				Leechers:  -1,
			})
		}
	}
	return out
}

// --- Plain Text List ---

func parsePlainTextSource(text, baseURL string) []FeedItem {
	var out []FeedItem
	scanner := bufio.NewScanner(strings.NewReader(text))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			continue
		}
		if norm, isMag := engine.NormalizeTarget(line); isMag {
			out = append(out, FeedItem{
				Title:     SanitizeURL(norm),
				Target:    norm,
				IsMagnet:  true,
				DedupeKey: norm,
				Seeders:   -1,
				Leechers:  -1,
			})
			continue
		}
		u := resolveURL(baseURL, line)
		if looksLikeTorrentDownloadURL(u) {
			out = append(out, FeedItem{
				Title:     SanitizeURL(u),
				Target:    u,
				IsMagnet:  false,
				DedupeKey: u,
				Seeders:   -1,
				Leechers:  -1,
			})
		}
	}
	return out
}

// --- Encoding, URL & Size Helpers ---

func decodeToUTF8(raw []byte, contentType string) []byte {
	// Strip UTF-8 BOM if present.
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})

	cs := detectCharset(raw, contentType)
	if cs == "" || strings.EqualFold(cs, "utf-8") || strings.EqualFold(cs, "utf8") || strings.EqualFold(cs, "us-ascii") {
		if utf8.Valid(raw) {
			return raw
		}
		// Fallback to GB18030 if invalid UTF-8 bytes detected (common on legacy Chinese BT/PT sites).
		if decoded, err := decodeWithEncoding(raw, simplifiedchinese.GB18030); err == nil {
			return decoded
		}
		return raw
	}

	if enc := lookupEncoding(cs); enc != nil {
		if decoded, err := decodeWithEncoding(raw, enc); err == nil {
			return decoded
		}
	}
	return raw
}

func detectCharset(raw []byte, contentType string) string {
	if m := metaCharsetRe.FindStringSubmatch(contentType); len(m) > 1 {
		return strings.ToLower(strings.TrimSpace(m[1]))
	}
	head := raw
	if len(head) > 1024 {
		head = head[:1024]
	}
	if m := xmlEncRe.FindSubmatch(head); len(m) > 2 {
		return strings.ToLower(strings.TrimSpace(string(m[2])))
	}
	if m := metaCharsetRe.FindSubmatch(head); len(m) > 1 {
		return strings.ToLower(strings.TrimSpace(string(m[1])))
	}
	return ""
}

func lookupEncoding(name string) encoding.Encoding {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "gbk", "gb2312", "gb18030", "gb_2312", "gb_2312-80", "csgb2312", "x-gbk":
		return simplifiedchinese.GB18030
	case "big5", "big5-hkscs", "csbig5":
		return traditionalchinese.Big5
	case "iso-8859-1", "latin1", "latin-1":
		return charmap.ISO8859_1
	case "windows-1252", "cp1252":
		return charmap.Windows1252
	default:
		return nil
	}
}

func decodeWithEncoding(raw []byte, enc encoding.Encoding) ([]byte, error) {
	return io.ReadAll(transform.NewReader(bytes.NewReader(raw), enc.NewDecoder()))
}

func charsetReader(charset string, input io.Reader) (io.Reader, error) {
	if enc := lookupEncoding(charset); enc != nil {
		return transform.NewReader(input, enc.NewDecoder()), nil
	}
	return input, nil
}

func buildMagnetFromHash(hash, title string) string {
	h := strings.TrimSpace(hash)
	var base string
	switch {
	case hex40Re.MatchString(h):
		base = "magnet:?xt=urn:btih:" + strings.ToLower(h)
	case base32Re.MatchString(h):
		base = "magnet:?xt=urn:btih:" + strings.ToUpper(h)
	case hex64Re.MatchString(h):
		base = "magnet:?xt=urn:btmh:1220" + strings.ToLower(h)
	default:
		return ""
	}
	if strings.TrimSpace(title) != "" {
		base += "&dn=" + url.QueryEscape(strings.TrimSpace(title))
	}
	return base
}

func resolveURL(baseURL, ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(ref), "magnet:") {
		return ref
	}
	if baseURL == "" {
		return ref
	}
	bu, err := url.Parse(baseURL)
	if err != nil {
		return ref
	}
	ru, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	return bu.ResolveReference(ru).String()
}

func looksLikeTorrentDownloadURL(u string) bool {
	lu := strings.ToLower(strings.TrimSpace(u))
	if !strings.HasPrefix(lu, "http://") && !strings.HasPrefix(lu, "https://") {
		return false
	}
	// Explicitly skip common web detail pages rather than direct torrent downloads.
	if strings.Contains(lu, "details.php") || strings.Contains(lu, "view.php") || strings.Contains(lu, "comments.php") {
		return false
	}
	if strings.Contains(lu, ".torrent") ||
		strings.Contains(lu, "download.php") ||
		strings.Contains(lu, "download_torrent") ||
		strings.Contains(lu, "gettorrent") ||
		strings.Contains(lu, "/torrents/download") ||
		strings.Contains(lu, "/torrent/download") ||
		strings.Contains(lu, "action=download") {
		return true
	}
	// PT download links frequently include passkey/authkey query parameters.
	if strings.Contains(lu, "passkey=") || strings.Contains(lu, "torrent_pass=") || strings.Contains(lu, "authkey=") {
		return true
	}
	return false
}

func parseSize(s string) int64 {
	s = strings.TrimSpace(strings.ReplaceAll(s, ",", ""))
	if s == "" {
		return 0
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
		return n
	}
	m := humanSizeRe.FindStringSubmatch(s)
	if len(m) != 3 {
		return 0
	}
	val, err := strconv.ParseFloat(m[1], 64)
	if err != nil || val <= 0 {
		return 0
	}
	switch strings.ToLower(m[2]) {
	case "b":
		return int64(val)
	case "kb", "kib":
		return int64(val * 1024)
	case "mb", "mib":
		return int64(val * 1024 * 1024)
	case "gb", "gib":
		return int64(val * 1024 * 1024 * 1024)
	case "tb", "tib":
		return int64(val * 1024 * 1024 * 1024 * 1024)
	default:
		return 0
	}
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func firstSize(m map[string]any, keys ...string) int64 {
	for _, k := range keys {
		v, ok := m[k]
		if !ok {
			continue
		}
		switch val := v.(type) {
		case float64:
			if val > 0 {
				return int64(val)
			}
		case string:
			if sz := parseSize(val); sz > 0 {
				return sz
			}
		}
	}
	return 0
}

func fallbackTitle(title, target string) string {
	title = strings.TrimSpace(title)
	if title != "" {
		return title
	}
	return SanitizeURL(target)
}

func dedupeItems(in []FeedItem) []FeedItem {
	seen := make(map[string]struct{}, len(in))
	out := make([]FeedItem, 0, len(in))
	for _, it := range in {
		k := it.DedupeKey
		if k == "" {
			k = it.Target
		}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, it)
	}
	return out
}

// SanitizeURL redacts sensitive query parameters (passkey/token/authkey/apikey) for safe logging/UI display.
func SanitizeURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	q := u.Query()
	changed := false
	for k := range q {
		lk := strings.ToLower(k)
		if strings.Contains(lk, "passkey") ||
			strings.Contains(lk, "torrent_pass") ||
			strings.Contains(lk, "authkey") ||
			strings.Contains(lk, "apikey") ||
			strings.Contains(lk, "token") ||
			strings.Contains(lk, "secret") ||
			lk == "key" || lk == "pid" {
			q.Set(k, "***")
			changed = true
		}
	}
	if !changed {
		return raw
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func isArchiveOrgURL(baseURL string, m map[string]any) bool {
	if strings.Contains(strings.ToLower(baseURL), "archive.org") {
		return true
	}
	// Also recognize Archive.org advancedsearch JSON docs even when parsed offline without baseURL.
	if _, ok := m["item_size"]; ok {
		return true
	}
	if _, ok := m["mediatype"]; ok {
		return true
	}
	if _, ok := m["collection"]; ok {
		return true
	}
	return false
}

func parseNonNegInt(s string) (int, bool) {
	s = strings.TrimSpace(strings.ReplaceAll(s, ",", ""))
	if s == "" {
		return -1, false
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return -1, false
	}
	return n, true
}

func firstInt(m map[string]any, keys ...string) int {
	for _, k := range keys {
		v, ok := m[k]
		if !ok {
			continue
		}
		switch val := v.(type) {
		case float64:
			if val >= 0 {
				return int(val)
			}
		case string:
			if n, ok := parseNonNegInt(val); ok {
				return n
			}
		}
	}
	return -1
}

// MatchesPeerFilter checks optional seeder/leecher thresholds without penalizing sources that omit peer counts (-1).
func MatchesPeerFilter(it FeedItem, minSeeders, minLeechers, maxSeeders int) bool {
	if it.Seeders >= 0 {
		if minSeeders > 0 && it.Seeders < minSeeders {
			return false
		}
		if maxSeeders > 0 && it.Seeders > maxSeeders {
			return false
		}
	}
	if it.Leechers >= 0 {
		if minLeechers > 0 && it.Leechers < minLeechers {
			return false
		}
	}
	return true
}

// itemPriority classifies a feed item into a tier and score favoring high leechers & low (but non-zero) seeders.
// Tier 3: known active leechers with non-zero (or unknown) seeders -> ranked by leechers / seeders^0.7
// Tier 2: sources without peer stats -> preserve feed recency order
// Tier 1: known seeders > 0 with 0 (or unknown) leechers -> prefer fewer seeders
// Tier 0: known 0 seeders (dead/stalled) -> lowest priority
func itemPriority(it FeedItem) (tier int, score float64) {
	if it.Seeders == 0 {
		return 0, float64(it.Leechers)
	}
	if it.Leechers > 0 {
		if it.Seeders > 0 {
			return 3, float64(it.Leechers) / math.Pow(float64(it.Seeders), 0.7)
		}
		return 3, float64(it.Leechers) * 0.5
	}
	if it.Seeders < 0 && it.Leechers < 0 {
		return 2, 0
	}
	// Seeders > 0, Leechers == 0 (or unknown)
	if it.Seeders > 0 {
		return 1, 1.0 / float64(it.Seeders)
	}
	return 2, 0
}

// RankItems stably sorts items by high-leecher / low-seeder upload potential.
func RankItems(items []FeedItem) {
	sort.SliceStable(items, func(i, j int) bool {
		ti, si := itemPriority(items[i])
		tj, sj := itemPriority(items[j])
		if ti != tj {
			return ti > tj
		}
		if si != sj {
			return si > sj
		}
		return false
	})
}
