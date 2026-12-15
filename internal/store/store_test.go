package store

import (
	"testing"
	"time"
)

func TestCycleStartAndNextReset(t *testing.T) {
	loc := time.UTC

	// Day after reset day -> current month.
	t1 := time.Date(2026, 3, 20, 15, 30, 0, 0, loc)
	if got := CycleStart(t1, 15); !got.Equal(time.Date(2026, 3, 15, 0, 0, 0, 0, loc)) {
		t.Fatalf("got %v", got)
	}
	if got := NextReset(t1, 15); !got.Equal(time.Date(2026, 4, 15, 0, 0, 0, 0, loc)) {
		t.Fatalf("got %v", got)
	}

	// Day before reset day in January -> previous year December.
	t2 := time.Date(2026, 1, 10, 8, 0, 0, 0, loc)
	if got := CycleStart(t2, 15); !got.Equal(time.Date(2025, 12, 15, 0, 0, 0, 0, loc)) {
		t.Fatalf("got %v", got)
	}
	if got := NextReset(t2, 15); !got.Equal(time.Date(2026, 1, 15, 0, 0, 0, 0, loc)) {
		t.Fatalf("got %v", got)
	}
}

func TestStorePersistence(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	cfg := st.Config()
	cfg.UploadLimitKB = 2048
	cfg.MonthlyTotalLimitGB = 500
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig failed: %v", err)
	}
	if err := st.UpdateState(true, func(s *State) {
		s.TotalUploaded = 123456
	}); err != nil {
		t.Fatalf("UpdateState failed: %v", err)
	}

	// Re-open and verify persistence.
	st2, err := Open(dir)
	if err != nil {
		t.Fatalf("re-open failed: %v", err)
	}
	if st2.Config().UploadLimitKB != 2048 || st2.Config().MonthlyTotalLimitGB != 500 {
		t.Fatalf("config did not persist: %+v", st2.Config())
	}
	var up int64
	st2.ReadState(func(s *State) { up = s.TotalUploaded })
	if up != 123456 {
		t.Fatalf("expected TotalUploaded=123456, got %d", up)
	}
}
