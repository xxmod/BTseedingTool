package auth

import (
	"errors"
	"testing"

	"btseeder/internal/store"
)

func TestAuthLifecycleAndRateLimit(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(st)

	gen, err := mgr.EnsurePassword("")
	if err != nil || len(gen) < 12 {
		t.Fatalf("expected generated password, got len=%d err=%v", len(gen), err)
	}

	tok, err := mgr.Login("127.0.0.1", gen)
	if err != nil || !mgr.VerifyToken(tok) {
		t.Fatalf("login failed: %v", err)
	}

	// Change password must invalidate old token.
	newTok, err := mgr.ChangePassword(gen, "newStrongPass99")
	if err != nil {
		t.Fatalf("change password failed: %v", err)
	}
	if mgr.VerifyToken(tok) {
		t.Fatal("old token must be invalidated after password change")
	}
	if !mgr.VerifyToken(newTok) {
		t.Fatal("new token must be valid")
	}

	// Brute-force lockout on another IP.
	for i := 0; i < maxFailures; i++ {
		if _, err := mgr.Login("10.0.0.5", "wrong"); !errors.Is(err, ErrInvalidPassword) {
			t.Fatalf("attempt %d: expected ErrInvalidPassword, got %v", i, err)
		}
	}
	if _, err := mgr.Login("10.0.0.5", "newStrongPass99"); !errors.Is(err, ErrTooManyAttempts) {
		t.Fatalf("expected ErrTooManyAttempts after lockout, got %v", err)
	}
}
