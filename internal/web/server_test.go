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
