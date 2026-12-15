package manager

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Node represents a managed remote BTSeeder server running in --api-mode.
type Node struct {
	ID                 string    `json:"id"`
	Name               string    `json:"name"`
	Address            string    `json:"address"`
	APIKey             string    `json:"api_key"`
	InsecureSkipVerify bool      `json:"insecure_skip_verify,omitempty"`
	CreatedAt          time.Time `json:"created_at"`
}

// NodeView is the redacted representation safe to return to the UI.
type NodeView struct {
	ID                 string    `json:"id"`
	Name               string    `json:"name"`
	Address            string    `json:"address"`
	KeyHint            string    `json:"key_hint"`
	InsecureSkipVerify bool      `json:"insecure_skip_verify"`
	CreatedAt          time.Time `json:"created_at"`
}

// NodeStore manages local JSON persistence of configured remote servers.
type NodeStore struct {
	mu    sync.RWMutex
	path  string
	nodes []Node
}

func OpenNodeStore(dir string) (*NodeStore, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(absDir, 0o700); err != nil {
		return nil, err
	}
	ns := &NodeStore{
		path:  filepath.Join(absDir, "nodes.json"),
		nodes: []Node{},
	}
	if err := ns.load(); err != nil {
		return nil, err
	}
	return ns, nil
}

func (ns *NodeStore) load() error {
	raw, err := os.ReadFile(ns.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var nodes []Node
	if err := json.Unmarshal(raw, &nodes); err != nil {
		return err
	}
	if nodes == nil {
		nodes = []Node{}
	}
	ns.nodes = nodes
	return nil
}

func (ns *NodeStore) saveLocked() error {
	data, err := json.MarshalIndent(ns.nodes, "", "  ")
	if err != nil {
		return err
	}
	tmp := ns.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, ns.path)
}

func (ns *NodeStore) ListViews() []NodeView {
	ns.mu.RLock()
	defer ns.mu.RUnlock()
	out := make([]NodeView, 0, len(ns.nodes))
	for _, n := range ns.nodes {
		out = append(out, toNodeView(n))
	}
	return out
}

func (ns *NodeStore) ListAll() []Node {
	ns.mu.RLock()
	defer ns.mu.RUnlock()
	out := make([]Node, len(ns.nodes))
	copy(out, ns.nodes)
	return out
}

func (ns *NodeStore) Get(id string) (Node, bool) {
	ns.mu.RLock()
	defer ns.mu.RUnlock()
	for _, n := range ns.nodes {
		if n.ID == id {
			return n, true
		}
	}
	return Node{}, false
}

func (ns *NodeStore) Add(name, address, apiKey string, insecure bool) (NodeView, error) {
	addr, err := NormalizeAddress(address)
	if err != nil {
		return NodeView{}, err
	}
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return NodeView{}, errors.New("API 密钥不能为空")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = addr
	}

	node := Node{
		ID:                 newID(),
		Name:               name,
		Address:            addr,
		APIKey:             apiKey,
		InsecureSkipVerify: insecure,
		CreatedAt:          time.Now(),
	}

	ns.mu.Lock()
	defer ns.mu.Unlock()
	ns.nodes = append(ns.nodes, node)
	if err := ns.saveLocked(); err != nil {
		return NodeView{}, err
	}
	return toNodeView(node), nil
}

func (ns *NodeStore) Update(id, name, address, apiKey string, insecure bool) (NodeView, error) {
	addr, err := NormalizeAddress(address)
	if err != nil {
		return NodeView{}, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = addr
	}
	apiKey = strings.TrimSpace(apiKey)

	ns.mu.Lock()
	defer ns.mu.Unlock()
	for i := range ns.nodes {
		if ns.nodes[i].ID == id {
			ns.nodes[i].Name = name
			ns.nodes[i].Address = addr
			ns.nodes[i].InsecureSkipVerify = insecure
			if apiKey != "" {
				ns.nodes[i].APIKey = apiKey
			}
			if err := ns.saveLocked(); err != nil {
				return NodeView{}, err
			}
			return toNodeView(ns.nodes[i]), nil
		}
	}
	return NodeView{}, errors.New("未找到该服务器节点")
}

func (ns *NodeStore) Delete(id string) error {
	ns.mu.Lock()
	defer ns.mu.Unlock()
	for i := range ns.nodes {
		if ns.nodes[i].ID == id {
			ns.nodes = append(ns.nodes[:i], ns.nodes[i+1:]...)
			return ns.saveLocked()
		}
	}
	return errors.New("未找到该服务器节点")
}

// NormalizeAddress normalizes user input like "1.2.3.4:8080" or "https://vps.example.com/" to a clean base URL.
func NormalizeAddress(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("服务器地址不能为空")
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return "", errors.New("无效的服务器地址格式，示例: 1.2.3.4:8080 或 https://bt.example.com")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", errors.New("仅支持 http 或 https 协议")
	}
	u.Scheme = scheme
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

func toNodeView(n Node) NodeView {
	return NodeView{
		ID:                 n.ID,
		Name:               n.Name,
		Address:            n.Address,
		KeyHint:            maskKey(n.APIKey),
		InsecureSkipVerify: n.InsecureSkipVerify,
		CreatedAt:          n.CreatedAt,
	}
}

func maskKey(k string) string {
	if len(k) <= 8 {
		return "****"
	}
	return k[:4] + "****" + k[len(k)-4:]
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
