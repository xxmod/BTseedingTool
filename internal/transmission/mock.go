package transmission

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// MockServer provides a stateful in-memory Transmission JSON-RPC server for unit tests.
type MockServer struct {
	Server *httptest.Server

	mu        sync.Mutex
	sessionID string
	nextID    int
	session   SessionInfo
	torrents  map[int]*Torrent
	byHash    map[string]int
}

// NewMockServer starts an in-memory Transmission 4.x JSON-RPC test server.
func NewMockServer(downloadDir string) *MockServer {
	m := &MockServer{
		sessionID: "mock-session-id-12345",
		nextID:    1,
		session: SessionInfo{
			Version:             "4.0.6 (mock)",
			RPCVersion:          17,
			DownloadDir:         downloadDir,
			PeerPort:            51413,
			DHTEnabled:          true,
			PEXEnabled:          true,
			LPDEnabled:          false,
			UTPEnabled:          true,
			PeerLimitGlobal:     200,
			PeerLimitPerTorrent: 40,
		},
		torrents: make(map[int]*Torrent),
		byHash:   make(map[string]int),
	}
	m.Server = httptest.NewServer(http.HandlerFunc(m.handle))
	return m
}

// RPCURL returns the mock server's RPC endpoint URL.
func (m *MockServer) RPCURL() string {
	return m.Server.URL + "/transmission/rpc"
}

// Close shuts down the mock server.
func (m *MockServer) Close() {
	m.Server.Close()
}

// Session returns a snapshot of the mock server's current session settings.
func (m *MockServer) Session() SessionInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.session
}

// TorrentByHash returns a copy of the torrent with the given infohash.
func (m *MockServer) TorrentByHash(hash string) (Torrent, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.byHash[strings.ToLower(strings.TrimSpace(hash))]
	if !ok {
		return Torrent{}, false
	}
	cp := *m.torrents[id]
	cp.Trackers = append([]TrackerInfo(nil), cp.Trackers...)
	cp.Peers = append([]PeerInfo(nil), cp.Peers...)
	return cp, true
}

// SeedTorrent inserts or replaces a torrent directly in the mock server for testing.
func (m *MockServer) SeedTorrent(t Torrent) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h := strings.ToLower(strings.TrimSpace(t.HashString))
	t.HashString = h
	if existingID, ok := m.byHash[h]; ok {
		t.ID = existingID
		cp := t
		m.torrents[existingID] = &cp
		return
	}
	id := m.nextID
	m.nextID++
	t.ID = id
	cp := t
	m.torrents[id] = &cp
	m.byHash[h] = id
}

func (m *MockServer) handle(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	sid := m.sessionID
	m.mu.Unlock()

	if r.Header.Get(sessionHeader) != sid {
		w.Header().Set(sessionHeader, sid)
		w.WriteHeader(http.StatusConflict)
		return
	}

	var req struct {
		Method    string         `json:"method"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	var respArgs any
	result := "success"

	switch req.Method {
	case "session-get":
		respArgs = m.session

	case "session-set":
		if v, ok := req.Arguments["dht-enabled"].(bool); ok {
			m.session.DHTEnabled = v
		}
		if v, ok := req.Arguments["pex-enabled"].(bool); ok {
			m.session.PEXEnabled = v
		}
		if v, ok := req.Arguments["lpd-enabled"].(bool); ok {
			m.session.LPDEnabled = v
		}
		if v, ok := req.Arguments["utp-enabled"].(bool); ok {
			m.session.UTPEnabled = v
		}
		if v, ok := req.Arguments["peer-port"].(float64); ok {
			m.session.PeerPort = int(v)
		}
		if v, ok := req.Arguments["speed-limit-up"].(float64); ok {
			m.session.SpeedLimitUp = int64(v)
		}
		if v, ok := req.Arguments["speed-limit-up-enabled"].(bool); ok {
			m.session.SpeedLimitUpEnabled = v
		}
		if v, ok := req.Arguments["speed-limit-down"].(float64); ok {
			m.session.SpeedLimitDown = int64(v)
		}
		if v, ok := req.Arguments["speed-limit-down-enabled"].(bool); ok {
			m.session.SpeedLimitDownEnable = v
		}
		if v, ok := req.Arguments["peer-limit-per-torrent"].(float64); ok {
			m.session.PeerLimitPerTorrent = int(v)
		}
		if v, ok := req.Arguments["peer-limit-global"].(float64); ok {
			m.session.PeerLimitGlobal = int(v)
		}
		if v, ok := req.Arguments["download-dir"].(string); ok && v != "" {
			m.session.DownloadDir = v
		}

	case "torrent-get":
		ids := m.resolveIDs(req.Arguments["ids"])
		list := make([]Torrent, 0, len(ids))
		for _, id := range ids {
			if t, ok := m.torrents[id]; ok {
				list = append(list, *t)
			}
		}
		respArgs = map[string]any{"torrents": list}

	case "torrent-add":
		var hash, name string
		var size int64
		var isPriv bool
		var trackers []TrackerInfo
		if b64, ok := req.Arguments["metainfo"].(string); ok && b64 != "" {
			raw, err := base64.StdEncoding.DecodeString(b64)
			if err != nil {
				result = "invalid metainfo"
				break
			}
			meta, err := ParseTorrentMeta(raw)
			if err != nil {
				result = err.Error()
				break
			}
			hash = meta.InfoHash
			name = meta.Name
			size = meta.TotalSize
			isPriv = meta.Private
			trackers = extractAnnounceFromRaw(raw)
		} else if fn, ok := req.Arguments["filename"].(string); ok && fn != "" {
			hash, name = extractMagnetBasic(fn)
			if hash == "" {
				result = "invalid magnet"
				break
			}
		} else {
			result = "missing metainfo or filename"
			break
		}

		if existingID, dup := m.byHash[hash]; dup {
			t := m.torrents[existingID]
			respArgs = map[string]any{
				"torrent-duplicate": map[string]any{
					"id":         t.ID,
					"hashString": t.HashString,
					"name":       t.Name,
				},
			}
			break
		}

		paused, _ := req.Arguments["paused"].(bool)
		status := StatusDownload
		if paused {
			status = StatusStopped
		}
		id := m.nextID
		m.nextID++
		t := &Torrent{
			ID:                      id,
			HashString:              hash,
			Name:                    name,
			Status:                  status,
			TotalSize:               size,
			SizeWhenDone:            size,
			LeftUntilDone:           size,
			MetadataPercentComplete: 1,
			AddedDate:               time.Now().Unix(),
			IsPrivate:               isPriv,
			Trackers:                trackers,
		}
		if size == 0 {
			t.MetadataPercentComplete = 0
		}
		m.torrents[id] = t
		m.byHash[hash] = id
		respArgs = map[string]any{
			"torrent-added": map[string]any{
				"id":         t.ID,
				"hashString": t.HashString,
				"name":       t.Name,
			},
		}

	case "torrent-start":
		for _, id := range m.resolveIDs(req.Arguments["ids"]) {
			if t, ok := m.torrents[id]; ok {
				if t.PercentDone >= 1 {
					t.Status = StatusSeed
				} else {
					t.Status = StatusDownload
				}
			}
		}

	case "torrent-stop":
		for _, id := range m.resolveIDs(req.Arguments["ids"]) {
			if t, ok := m.torrents[id]; ok {
				t.Status = StatusStopped
				t.RateUpload = 0
				t.RateDownload = 0
			}
		}

	case "torrent-remove":
		delData, _ := req.Arguments["delete-local-data"].(bool)
		for _, id := range m.resolveIDs(req.Arguments["ids"]) {
			if t, ok := m.torrents[id]; ok {
				delete(m.byHash, t.HashString)
				delete(m.torrents, id)
				if delData && m.session.DownloadDir != "" {
					_ = os.RemoveAll(filepath.Join(m.session.DownloadDir, t.HashString))
					if t.Name != "" {
						_ = os.RemoveAll(filepath.Join(m.session.DownloadDir, t.Name))
					}
				}
			}
		}

	case "torrent-set":
		ids := m.resolveIDs(req.Arguments["ids"])
		if tl, ok := req.Arguments["trackerList"].(string); ok {
			var parsed []TrackerInfo
			tier := 0
			tid := 1
			for _, block := range strings.Split(strings.ReplaceAll(tl, "\r\n", "\n"), "\n\n") {
				addedInTier := false
				for _, line := range strings.Split(block, "\n") {
					u := strings.TrimSpace(line)
					if u == "" {
						continue
					}
					parsed = append(parsed, TrackerInfo{ID: tid, Tier: tier, Announce: u})
					tid++
					addedInTier = true
				}
				if addedInTier {
					tier++
				}
			}
			for _, id := range ids {
				if t, ok := m.torrents[id]; ok {
					t.Trackers = append([]TrackerInfo(nil), parsed...)
				}
			}
		}
		if ta, ok := req.Arguments["trackerAdd"].([]any); ok {
			for _, id := range ids {
				t, ok := m.torrents[id]
				if !ok {
					continue
				}
				for _, item := range ta {
					if u, ok := item.(string); ok && strings.TrimSpace(u) != "" {
						t.Trackers = append(t.Trackers, TrackerInfo{
							ID:       len(t.Trackers) + 1,
							Tier:     len(t.Trackers),
							Announce: strings.TrimSpace(u),
						})
					}
				}
			}
		}

	default:
		result = "unknown method"
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"result":    result,
		"arguments": respArgs,
	})
}

func (m *MockServer) resolveIDs(raw any) []int {
	if raw == nil {
		out := make([]int, 0, len(m.torrents))
		for id := range m.torrents {
			out = append(out, id)
		}
		return out
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	var out []int
	for _, item := range arr {
		switch v := item.(type) {
		case float64:
			out = append(out, int(v))
		case string:
			if id, ok := m.byHash[strings.ToLower(strings.TrimSpace(v))]; ok {
				out = append(out, id)
			}
		}
	}
	return out
}

func extractAnnounceFromRaw(raw []byte) []TrackerInfo {
	p := &bencodeParser{data: raw}
	top, err := p.parseDict()
	if err != nil {
		return nil
	}
	var out []TrackerInfo
	if al, ok := top["announce-list"]; ok && al.kind == bList {
		for tier, tItem := range al.list {
			if tItem.kind != bList {
				continue
			}
			for _, u := range tItem.list {
				if u.kind == bBytes && len(u.bytesVal) > 0 {
					out = append(out, TrackerInfo{ID: len(out) + 1, Tier: tier, Announce: string(u.bytesVal)})
				}
			}
		}
	}
	if len(out) == 0 {
		if a, ok := top["announce"]; ok && a.kind == bBytes && len(a.bytesVal) > 0 {
			out = append(out, TrackerInfo{ID: 1, Tier: 0, Announce: string(a.bytesVal)})
		}
	}
	return out
}

func extractMagnetBasic(mag string) (hash, name string) {
	u, err := url.Parse(mag)
	if err != nil {
		return "", ""
	}
	q := u.Query()
	name = q.Get("dn")
	for _, xt := range q["xt"] {
		low := strings.ToLower(xt)
		if strings.HasPrefix(low, "urn:btih:") {
			hash = strings.TrimPrefix(low, "urn:btih:")
			break
		}
		if strings.HasPrefix(low, "urn:btmh:1220") {
			full := strings.TrimPrefix(low, "urn:btmh:1220")
			if len(full) >= 40 {
				hash = full[:40]
				break
			}
		}
	}
	if name == "" && hash != "" {
		name = hash
	}
	return hash, name
}
