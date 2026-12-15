package web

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
)

func TestWebServerAuthAndAPIFlow(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Use ephemeral BT port to avoid port conflicts in tests.
	cfg := st.Config()
	cfg.BTListenPort = 0
	cfg.RSSEnabled = false
	_ = st.SaveConfig(cfg)

	authMgr := auth.NewManager(st)
	if _, err := authMgr.EnsurePassword("testpass123"); err != nil {
		t.Fatal(err)
	}

	eng, err := engine.NewWithOptions(st, engine.Options{DisableNetwork: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	trk := tracker.NewManager(st, eng)
	rf := rss.NewFetcher(st, eng)
	srv := NewServer(st, authMgr, eng, trk, rf)
	h := srv.Handler()

	// 1. Embedded index.html serves cleanly.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "BTSeeder") {
		t.Fatalf("expected index.html 200, got code=%d", rec.Code)
	}

	// 2. Embedded style.css contains zero gradients.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/style.css", nil))
	if rec.Code != http.StatusOK || strings.Contains(strings.ToLower(rec.Body.String()), "gradient") {
		t.Fatalf("style.css failed or contains gradient: code=%d", rec.Code)
	}

	// 3. Unauthenticated API call returns 401.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/overview", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 before login, got %d", rec.Code)
	}

	// 4. Login sets HttpOnly session cookie.
	rec = httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"password":"testpass123"}`))
	h.ServeHTTP(rec, loginReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("login failed: %d %s", rec.Code, rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("expected session cookie")
	}

	// 5. Authenticated overview & peers & config update.
	req := httptest.NewRequest(http.MethodGet, "/api/overview", nil)
	req.AddCookie(cookies[0])
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("overview failed: %d %s", rec.Code, rec.Body.String())
	}

	// Update config with speed limit & monthly cap.
	newCfg := st.Config()
	newCfg.UploadLimitKB = 4096
	newCfg.MonthlyTotalLimitGB = 1000
	newCfg.MonthlyResetDay = 15
	body, _ := json.Marshal(newCfg)
	putReq := httptest.NewRequest(http.MethodPut, "/api/config", bytes.NewReader(body))
	putReq.AddCookie(cookies[0])
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, putReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/config failed: %d %s", rec.Code, rec.Body.String())
	}

	var saved config.Config
	if err := json.Unmarshal(rec.Body.Bytes(), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.UploadLimitKB != 4096 || saved.MonthlyTotalLimitGB != 1000 || saved.MonthlyResetDay != 15 {
		t.Fatalf("unexpected saved config: %+v", saved)
	}
}

func TestAPIModeAuthAndDisabledWebUI(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	authMgr := auth.NewManager(st)
	apiKey, err := authMgr.EnsureAPIKey("")
	if err != nil || !strings.HasPrefix(apiKey, "bts_") {
		t.Fatalf("expected generated api key, got %q err=%v", apiKey, err)
	}

	eng, err := engine.NewWithOptions(st, engine.Options{DisableNetwork: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	srv := NewServerWithOptions(st, authMgr, eng, tracker.NewManager(st, eng), rss.NewFetcher(st, eng), ServerOptions{APIMode: true})
	h := srv.Handler()

	// Root should return JSON info rather than HTML console.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"mode":"api"`) {
		t.Fatalf("expected api mode JSON at /, got %d %s", rec.Code, rec.Body.String())
	}

	// Password login endpoint must be disabled.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"password":"x"}`)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on login in api-mode, got %d", rec.Code)
	}

	// Unauthenticated API request rejected.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/ping", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without api key, got %d", rec.Code)
	}

	// Bearer token succeeds.
	req := httptest.NewRequest(http.MethodGet, "/api/ping", nil)
	req.Header.Set("Authorization", "Bearer "+apiKey)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("expected 200 on /api/ping with Bearer key, got %d %s", rec.Code, rec.Body.String())
	}

	// X-API-Key header also succeeds on /api/overview.
	req2 := httptest.NewRequest(http.MethodGet, "/api/overview", nil)
	req2.Header.Set("X-API-Key", apiKey)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req2)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /api/overview with X-API-Key, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestTLSPrepareAndStatusEndpoints(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := st.Config()
	cfg.TLSEnabled = true
	cfg.TLSAutoSelfSigned = true
	cfg.TLSHosts = []string{"203.0.113.10"}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}

	authMgr := auth.NewManager(st)
	apiKey, err := authMgr.EnsureAPIKey("")
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.NewWithOptions(st, engine.Options{DisableNetwork: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close() }()

	srv := NewServerWithOptions(st, authMgr, eng, tracker.NewManager(st, eng), rss.NewFetcher(st, eng), ServerOptions{APIMode: true})
	info, err := srv.PrepareTLS()
	if err != nil || info == nil || !info.SelfSigned {
		t.Fatalf("PrepareTLS failed: info=%+v err=%v", info, err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/tls/status", nil)
	req.Header.Set("Authorization", "Bearer "+apiKey)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"active":true`) {
		t.Fatalf("expected active TLS status, got %d %s", rec.Code, rec.Body.String())
	}

	reqRegen := httptest.NewRequest(http.MethodPost, "/api/tls/regenerate", nil)
	reqRegen.Header.Set("Authorization", "Bearer "+apiKey)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, reqRegen)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"generated":true`) {
		t.Fatalf("regenerate failed: %d %s", rec.Code, rec.Body.String())
	}
}
