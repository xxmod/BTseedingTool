package transmission

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const sessionHeader = "X-Transmission-Session-Id"

// Transmission torrent status codes (RPC spec).
const (
	StatusStopped      = 0
	StatusCheckWait    = 1
	StatusCheck        = 2
	StatusDownloadWait = 3
	StatusDownload     = 4
	StatusSeedWait     = 5
	StatusSeed         = 6
)

// Client communicates with a Transmission daemon over its JSON-RPC API.
type Client struct {
	rpcURL     string
	username   string
	password   string
	httpClient *http.Client

	mu        sync.RWMutex
	sessionID string
	rpcVer    int
	version   string
}

// NewClient creates a Transmission JSON-RPC client.
func NewClient(rpcURL, username, password string) *Client {
	u := strings.TrimSpace(rpcURL)
	if u == "" {
		u = "http://127.0.0.1:9091/transmission/rpc"
	}
	if !strings.HasPrefix(strings.ToLower(u), "http://") && !strings.HasPrefix(strings.ToLower(u), "https://") {
		u = "http://" + u
	}
	if !strings.Contains(u, "/transmission/rpc") {
		u = strings.TrimRight(u, "/") + "/transmission/rpc"
	}
	return &Client{
		rpcURL:   u,
		username: username,
		password: password,
		httpClient: &http.Client{
			Timeout: 20 * time.Second,
		},
	}
}

// RPCURL returns the normalized RPC endpoint URL.
func (c *Client) RPCURL() string {
	return c.rpcURL
}

// CachedVersion returns the last observed Transmission version string.
func (c *Client) CachedVersion() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.version
}

// CachedRPCVersion returns the last observed RPC version number.
func (c *Client) CachedRPCVersion() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.rpcVer
}

type rpcRequest struct {
	Method    string `json:"method"`
	Arguments any    `json:"arguments,omitempty"`
}

type rpcResponse struct {
	Result    string          `json:"result"`
	Arguments json.RawMessage `json:"arguments"`
}

// Call invokes a Transmission JSON-RPC method, automatically handling 409 session ID negotiation.
func (c *Client) Call(ctx context.Context, method string, args any, out any) error {
	payload, err := json.Marshal(rpcRequest{
		Method:    method,
		Arguments: args,
	})
	if err != nil {
		return err
	}

	for attempt := 0; attempt < 3; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.rpcURL, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		if c.username != "" || c.password != "" {
			req.SetBasicAuth(c.username, c.password)
		}
		c.mu.RLock()
		sid := c.sessionID
		c.mu.RUnlock()
		if sid != "" {
			req.Header.Set(sessionHeader, sid)
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("transmission rpc %s: %w", method, err)
		}

		if resp.StatusCode == http.StatusConflict {
			newSID := resp.Header.Get(sessionHeader)
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if newSID == "" {
				return fmt.Errorf("transmission rpc %s: 409 without session header", method)
			}
			c.mu.Lock()
			c.sessionID = newSID
			c.mu.Unlock()
			continue
		}

		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return fmt.Errorf("transmission rpc %s read: %w", method, readErr)
		}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return fmt.Errorf("transmission rpc 认证失败 (HTTP %d)，请检查 RPC 用户名与密码", resp.StatusCode)
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("transmission rpc %s HTTP %d: %s", method, resp.StatusCode, strings.TrimSpace(string(body)))
		}

		var envelope rpcResponse
		if err := json.Unmarshal(body, &envelope); err != nil {
			return fmt.Errorf("transmission rpc %s decode: %w", method, err)
		}
		if envelope.Result != "success" {
			return fmt.Errorf("transmission rpc %s: %s", method, envelope.Result)
		}
		if out != nil && len(envelope.Arguments) > 0 {
			if err := json.Unmarshal(envelope.Arguments, out); err != nil {
				return fmt.Errorf("transmission rpc %s decode args: %w", method, err)
			}
		}
		return nil
	}

	return fmt.Errorf("transmission rpc %s: session handshake failed after retries", method)
}

// SessionInfo holds Transmission session metadata and key settings.
type SessionInfo struct {
	Version              string `json:"version"`
	RPCVersion           int    `json:"rpc-version"`
	DownloadDir          string `json:"download-dir"`
	PeerPort             int    `json:"peer-port"`
	DHTEnabled           bool   `json:"dht-enabled"`
	PEXEnabled           bool   `json:"pex-enabled"`
	LPDEnabled           bool   `json:"lpd-enabled"`
	UTPEnabled           bool   `json:"utp-enabled"`
	SpeedLimitUp         int64  `json:"speed-limit-up"`
	SpeedLimitUpEnabled  bool   `json:"speed-limit-up-enabled"`
	SpeedLimitDown       int64  `json:"speed-limit-down"`
	SpeedLimitDownEnable bool   `json:"speed-limit-down-enabled"`
	PeerLimitGlobal      int    `json:"peer-limit-global"`
	PeerLimitPerTorrent  int    `json:"peer-limit-per-torrent"`
}

// SessionGet retrieves Transmission session metadata and caches version info.
func (c *Client) SessionGet(ctx context.Context) (SessionInfo, error) {
	var info SessionInfo
	if err := c.Call(ctx, "session-get", nil, &info); err != nil {
		return SessionInfo{}, err
	}
	c.mu.Lock()
	c.version = info.Version
	c.rpcVer = info.RPCVersion
	c.mu.Unlock()
	return info, nil
}

// SessionSet updates Transmission session settings dynamically.
func (c *Client) SessionSet(ctx context.Context, args map[string]any) error {
	if len(args) == 0 {
		return nil
	}
	return c.Call(ctx, "session-set", args, nil)
}

// TrackerInfo describes a single tracker entry reported by Transmission.
type TrackerInfo struct {
	ID       int    `json:"id"`
	Tier     int    `json:"tier"`
	Announce string `json:"announce"`
}

// PeerInfo describes a single connected peer reported by Transmission.
type PeerInfo struct {
	Address      string  `json:"address"`
	Port         int     `json:"port"`
	ClientName   string  `json:"clientName"`
	FlagStr      string  `json:"flagStr"`
	Progress     float64 `json:"progress"`
	RateToPeer   int64   `json:"rateToPeer"`
	RateToClient int64   `json:"rateToClient"`
	IsUTP        bool    `json:"isUTP"`
	IsEncrypted  bool    `json:"isEncrypted"`
	IsIncoming   bool    `json:"isIncoming"`
}

// Torrent describes a single torrent entry returned by torrent-get.
type Torrent struct {
	ID                      int           `json:"id"`
	HashString              string        `json:"hashString"`
	Name                    string        `json:"name"`
	Status                  int           `json:"status"`
	TotalSize               int64         `json:"totalSize"`
	SizeWhenDone            int64         `json:"sizeWhenDone"`
	LeftUntilDone           int64         `json:"leftUntilDone"`
	HaveValid               int64         `json:"haveValid"`
	HaveUnchecked           int64         `json:"haveUnchecked"`
	PercentDone             float64       `json:"percentDone"`
	MetadataPercentComplete float64       `json:"metadataPercentComplete"`
	RateUpload              int64         `json:"rateUpload"`
	RateDownload            int64         `json:"rateDownload"`
	UploadedEver            int64         `json:"uploadedEver"`
	DownloadedEver          int64         `json:"downloadedEver"`
	UploadRatio             float64       `json:"uploadRatio"`
	PeersConnected          int           `json:"peersConnected"`
	PeersSendingToUs        int           `json:"peersSendingToUs"`
	PeersGettingFromUs      int           `json:"peersGettingFromUs"`
	AddedDate               int64         `json:"addedDate"`
	DoneDate                int64         `json:"doneDate"`
	ActivityDate            int64         `json:"activityDate"`
	IsPrivate               bool          `json:"isPrivate"`
	IsFinished              bool          `json:"isFinished"`
	Error                   int           `json:"error"`
	ErrorString             string        `json:"errorString"`
	Trackers                []TrackerInfo `json:"trackers"`
	Peers                   []PeerInfo    `json:"peers"`
}

var defaultTorrentFields = []string{
	"id",
	"hashString",
	"name",
	"status",
	"totalSize",
	"sizeWhenDone",
	"leftUntilDone",
	"haveValid",
	"haveUnchecked",
	"percentDone",
	"metadataPercentComplete",
	"rateUpload",
	"rateDownload",
	"uploadedEver",
	"downloadedEver",
	"uploadRatio",
	"peersConnected",
	"peersSendingToUs",
	"peersGettingFromUs",
	"addedDate",
	"doneDate",
	"activityDate",
	"isPrivate",
	"isFinished",
	"error",
	"errorString",
	"trackers",
	"peers",
}

// TorrentGet fetches torrents from Transmission. If ids is empty, returns all torrents.
func (c *Client) TorrentGet(ctx context.Context, ids []any, fields []string) ([]Torrent, error) {
	if len(fields) == 0 {
		fields = defaultTorrentFields
	}
	args := map[string]any{
		"fields": fields,
	}
	if len(ids) > 0 {
		args["ids"] = ids
	}
	var res struct {
		Torrents []Torrent `json:"torrents"`
	}
	if err := c.Call(ctx, "torrent-get", args, &res); err != nil {
		return nil, err
	}
	for i := range res.Torrents {
		res.Torrents[i].HashString = strings.ToLower(strings.TrimSpace(res.Torrents[i].HashString))
	}
	return res.Torrents, nil
}

// AddResult describes the outcome of torrent-add.
type AddResult struct {
	ID         int    `json:"id"`
	HashString string `json:"hashString"`
	Name       string `json:"name"`
	Duplicate  bool   `json:"-"`
}

// TorrentAdd adds a torrent by raw .torrent bytes (metainfo) or magnet/URL (filename).
func (c *Client) TorrentAdd(ctx context.Context, metainfoRaw []byte, filename, downloadDir string, paused bool) (AddResult, error) {
	args := map[string]any{
		"paused": paused,
	}
	if len(metainfoRaw) > 0 {
		args["metainfo"] = base64.StdEncoding.EncodeToString(metainfoRaw)
	} else if strings.TrimSpace(filename) != "" {
		args["filename"] = strings.TrimSpace(filename)
	} else {
		return AddResult{}, errors.New("缺少种子数据或磁力链接")
	}
	if strings.TrimSpace(downloadDir) != "" {
		args["download-dir"] = downloadDir
	}

	var raw struct {
		Added     *AddResult `json:"torrent-added"`
		Duplicate *AddResult `json:"torrent-duplicate"`
	}
	if err := c.Call(ctx, "torrent-add", args, &raw); err != nil {
		return AddResult{}, err
	}
	if raw.Added != nil {
		res := *raw.Added
		res.HashString = strings.ToLower(strings.TrimSpace(res.HashString))
		return res, nil
	}
	if raw.Duplicate != nil {
		res := *raw.Duplicate
		res.HashString = strings.ToLower(strings.TrimSpace(res.HashString))
		res.Duplicate = true
		return res, nil
	}
	return AddResult{}, errors.New("transmission torrent-add 返回空结果")
}

// TorrentStart starts the given torrent IDs/hashes (or all if ids is empty).
func (c *Client) TorrentStart(ctx context.Context, ids []any) error {
	args := map[string]any{}
	if len(ids) > 0 {
		args["ids"] = ids
	}
	return c.Call(ctx, "torrent-start", args, nil)
}

// TorrentStop stops the given torrent IDs/hashes (or all if ids is empty).
func (c *Client) TorrentStop(ctx context.Context, ids []any) error {
	args := map[string]any{}
	if len(ids) > 0 {
		args["ids"] = ids
	}
	return c.Call(ctx, "torrent-stop", args, nil)
}

// TorrentRemove removes torrents from Transmission, optionally deleting local downloaded data.
func (c *Client) TorrentRemove(ctx context.Context, ids []any, deleteLocalData bool) error {
	if len(ids) == 0 {
		return nil
	}
	return c.Call(ctx, "torrent-remove", map[string]any{
		"ids":               ids,
		"delete-local-data": deleteLocalData,
	}, nil)
}

// TorrentAddTrackers appends public trackers to a non-private torrent,
// supporting both Transmission 4.x (RPC >= 17 trackerList) and 3.x (trackerAdd).
func (c *Client) TorrentAddTrackers(ctx context.Context, id any, existing []TrackerInfo, extra []string) error {
	if len(extra) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(existing)+len(extra))
	for _, tr := range existing {
		u := strings.TrimSpace(tr.Announce)
		if u != "" {
			seen[u] = struct{}{}
		}
	}
	toAdd := make([]string, 0, len(extra))
	for _, raw := range extra {
		u := strings.TrimSpace(raw)
		if u == "" {
			continue
		}
		if _, dup := seen[u]; dup {
			continue
		}
		seen[u] = struct{}{}
		toAdd = append(toAdd, u)
	}
	if len(toAdd) == 0 {
		return nil
	}

	rpcVer := c.CachedRPCVersion()
	if rpcVer >= 17 {
		// Transmission 4.0+: trackerList uses blank-line-separated tiers.
		var sb strings.Builder
		lastTier := -1
		for _, tr := range existing {
			u := strings.TrimSpace(tr.Announce)
			if u == "" {
				continue
			}
			if sb.Len() > 0 {
				if tr.Tier != lastTier {
					sb.WriteString("\n\n")
				} else {
					sb.WriteString("\n")
				}
			}
			sb.WriteString(u)
			lastTier = tr.Tier
		}
		for _, u := range toAdd {
			if sb.Len() > 0 {
				sb.WriteString("\n\n")
			}
			sb.WriteString(u)
		}
		return c.Call(ctx, "torrent-set", map[string]any{
			"ids":         []any{id},
			"trackerList": sb.String(),
		}, nil)
	}

	// Transmission 3.x / older RPC: trackerAdd array.
	return c.Call(ctx, "torrent-set", map[string]any{
		"ids":        []any{id},
		"trackerAdd": toAdd,
	}, nil)
}
