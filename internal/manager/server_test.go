package manager

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"btseeder/internal/auth"
	"btseeder/internal/config"
	"btseeder/internal/engine"
	"btseeder/internal/rss"
	"btseeder/internal/store"
	"btseeder/internal/tracker"
	"btseeder/internal/web"
)

func TestManagerMultiNodeClusterAndProxy(t *testing.T) {
	// Spin up a real remote BTSeeder node running in --api-mode.
	nodeStore, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	nodeAuth := auth.NewManager(nodeStore)
	apiKey, err := nodeAuth.EnsureAPIKey("")
	if err != nil {
		t.Fatal(err)
	}
	nodeEng, err := engine.NewWithOptions(nodeStore, engine.Options{DisableNetwork: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = nodeEng.Close() }()

	remoteWeb := web.NewServerWithOptions(nodeStore, nodeAuth, nodeEng, tracker.NewManager(nodeStore, nodeEng), rss.NewFetcher(nodeStore, nodeEng), web.ServerOptions{APIMode: true})
	remoteSrv := httptest.NewServer(remoteWeb.Handler())
	defer remoteSrv.Close()

	// Initialize manager server with loopback token.
	ns, err := OpenNodeStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr := NewServer(ns, "local-secret-token")
	h := mgr.Handler()

	// 1. Embedded UI style.css must be zero-gradient.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/style.css", nil))
	if rec.Code != http.StatusOK || strings.Contains(strings.ToLower(rec.Body.String()), "gradient") {
		t.Fatalf("manager style.css failed or contains gradient: code=%d", rec.Code)
	}

	// 2. Missing local token rejected.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/nodes", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without local token, got %d", rec.Code)
	}

	doAuth := func(method, path string, body any) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rdr)
		req.Header.Set("X-Manager-Token", "local-secret-token")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	// 3. Test node connectivity endpoint.
	rec = doAuth(http.MethodPost, "/api/nodes/test", map[string]any{
		"address": remoteSrv.URL,
		"api_key": apiKey,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("test node failed: %d %s", rec.Code, rec.Body.String())
	}

	// 4. Add online node + one unreachable node.
	rec = doAuth(http.MethodPost, "/api/nodes", map[string]any{
		"name":    "VPS-Online",
		"address": remoteSrv.URL,
		"api_key": apiKey,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("add node failed: %d %s", rec.Code, rec.Body.String())
	}
	var added NodeView
	if err := json.Unmarshal(rec.Body.Bytes(), &added); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rec.Body.String(), apiKey) {
		t.Fatal("raw API key must not be exposed in NodeView response")
	}

	// 5. Cluster overview aggregates online node cleanly.
	rec = doAuth(http.MethodGet, "/api/cluster/overview", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("cluster overview failed: %d %s", rec.Code, rec.Body.String())
	}
	var cl ClusterOverview
	if err := json.Unmarshal(rec.Body.Bytes(), &cl); err != nil {
		t.Fatal(err)
	}
	if cl.TotalNodes != 1 || cl.OnlineNodes != 1 {
		t.Fatalf("expected 1/1 online node, got %+v", cl)
	}

	// 6. Proxy GET & PUT config to remote node.
	rec = doAuth(http.MethodGet, "/api/proxy/"+added.ID+"/api/config", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("proxy GET config failed: %d %s", rec.Code, rec.Body.String())
	}
	var cfg config.Config
	if err := json.Unmarshal(rec.Body.Bytes(), &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.UploadLimitKB = 8192
	rec = doAuth(http.MethodPut, "/api/proxy/"+added.ID+"/api/config", cfg)
	if rec.Code != http.StatusOK {
		t.Fatalf("proxy PUT config failed: %d %s", rec.Code, rec.Body.String())
	}
	if nodeStore.Config().UploadLimitKB != 8192 {
		t.Fatalf("expected remote node UploadLimitKB=8192, got %d", nodeStore.Config().UploadLimitKB)
	}
}
