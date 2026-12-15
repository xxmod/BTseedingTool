package tracker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"btseeder/internal/config"
	"btseeder/internal/store"
)

type mockInjector struct {
	got []string
}

func (m *mockInjector) InjectTrackers(trackers []string) {
	m.got = append([]string(nil), trackers...)
}

func TestTrackerSyncWithFallbackAndPriority(t *testing.T) {
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer failSrv.Close()

	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`
# comment line
udp://tracker.opentrackr.org:1337/announce
https://tracker.example.com/announce
invalid://bad-scheme
udp://tracker.opentrackr.org:1337/announce
`))
	}))
	defer okSrv.Close()

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := st.Config()
	cfg.ManualTrackers = []string{"udp://manual.tracker:6969/announce"}
	cfg.TrackerPresets = []config.TrackerPreset{
		{
			ID:      "test-preset",
			Name:    "Test",
			URLs:    []string{failSrv.URL, okSrv.URL},
			Enabled: true,
		},
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}

	inj := &mockInjector{}
	mgr := NewManager(st, inj)
	res, err := mgr.SyncNow(context.Background())
	if err != nil {
		t.Fatalf("SyncNow failed: %v", err)
	}
	if res.TotalCount != 3 || len(inj.got) != 3 {
		t.Fatalf("expected 3 unique trackers injected, got res=%+v inj=%v", res, inj.got)
	}
	if inj.got[0] != "udp://manual.tracker:6969/announce" {
		t.Fatalf("expected manual tracker first, got %s", inj.got[0])
	}
}
