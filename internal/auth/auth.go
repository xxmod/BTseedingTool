package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"btseeder/internal/store"
)

const (
	CookieName      = "btseeder_session"
	sessionDuration = 7 * 24 * time.Hour
	maxFailures     = 8
	lockWindow      = 10 * time.Minute
)

var (
	ErrInvalidPassword = errors.New("密码错误")
	ErrInvalidAPIKey   = errors.New("API 密钥无效")
	ErrTooManyAttempts = errors.New("登录尝试过于频繁，请稍后再试")
	ErrWeakPassword    = errors.New("新密码长度至少需要 6 个字符")
)

type failRecord struct {
	count     int
	firstFail time.Time
	lockedTil time.Time
}

// Manager handles single-password authentication, signed cookies and IP brute-force protection.
type Manager struct {
	store *store.Store

	mu       sync.Mutex
	failures map[string]*failRecord
}

func NewManager(st *store.Store) *Manager {
	return &Manager{
		store:    st,
		failures: make(map[string]*failRecord),
	}
}

// EnsurePassword initializes the password hash from override (CLI/env) or generates a one-time random password on first boot.
func (m *Manager) EnsurePassword(override string) (generated string, err error) {
	override = strings.TrimSpace(override)
	if override != "" {
		if err := m.setPasswordHash(override); err != nil {
			return "", err
		}
		return "", nil
	}

	var hasHash bool
	m.store.ReadState(func(st *store.State) {
		hasHash = st.PasswordHash != ""
	})
	if hasHash {
		return "", nil
	}

	generated, err = generateReadablePassword(16)
	if err != nil {
		return "", err
	}
	if err := m.setPasswordHash(generated); err != nil {
		return "", err
	}
	return generated, nil
}

// EnsureAPIKey initializes the API key hash from override (CLI/env) or generates a random key on first boot.
func (m *Manager) EnsureAPIKey(override string) (generated string, err error) {
	override = strings.TrimSpace(override)
	if override != "" {
		if err := m.setAPIKeyHash(override); err != nil {
			return "", err
		}
		return "", nil
	}

	var hasHash bool
	m.store.ReadState(func(st *store.State) {
		hasHash = st.APIKeyHash != ""
	})
	if hasHash {
		return "", nil
	}

	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	generated = "bts_" + hex.EncodeToString(buf)
	if err := m.setAPIKeyHash(generated); err != nil {
		return "", err
	}
	return generated, nil
}

func (m *Manager) setAPIKeyHash(plain string) error {
	sum := sha256Hex(plain)
	return m.store.UpdateState(true, func(st *store.State) {
		st.APIKeyHash = sum
	})
}

// VerifyAPIKey validates an API key using constant-time SHA-256 comparison with per-IP brute-force limiting.
func (m *Manager) VerifyAPIKey(ip, key string) error {
	if err := m.checkRateLimit(ip); err != nil {
		return err
	}
	var expected string
	m.store.ReadState(func(st *store.State) {
		expected = st.APIKeyHash
	})
	key = strings.TrimSpace(key)
	if expected == "" || key == "" {
		m.recordFailure(ip)
		return ErrInvalidAPIKey
	}
	actual := sha256Hex(key)
	if subtle.ConstantTimeCompare([]byte(actual), []byte(expected)) != 1 {
		m.recordFailure(ip)
		return ErrInvalidAPIKey
	}
	m.clearFailure(ip)
	return nil
}

// ExtractAPIKey reads the API key from Authorization: Bearer <key> or X-API-Key header.
func ExtractAPIKey(r *http.Request) string {
	if authz := strings.TrimSpace(r.Header.Get("Authorization")); authz != "" {
		if len(authz) > 7 && strings.EqualFold(authz[:7], "Bearer ") {
			return strings.TrimSpace(authz[7:])
		}
	}
	return strings.TrimSpace(r.Header.Get("X-API-Key"))
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func (m *Manager) setPasswordHash(plain string) error {
	hash, err := bcrypt.GenerateFromPassword([]byte(plain), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	return m.store.UpdateState(true, func(st *store.State) {
		st.PasswordHash = string(hash)
	})
}

// Login verifies the password with per-IP rate limiting and returns a signed cookie value.
func (m *Manager) Login(ip, password string) (string, error) {
	if err := m.checkRateLimit(ip); err != nil {
		return "", err
	}

	var hash string
	m.store.ReadState(func(st *store.State) {
		hash = st.PasswordHash
	})
	if hash == "" || bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
		m.recordFailure(ip)
		return "", ErrInvalidPassword
	}

	m.clearFailure(ip)
	return m.IssueToken(), nil
}

// ChangePassword validates the current password, updates the hash, rotates session secret, and returns a fresh token.
func (m *Manager) ChangePassword(currentPass, newPass string) (string, error) {
	newPass = strings.TrimSpace(newPass)
	if len(newPass) < 6 {
		return "", ErrWeakPassword
	}
	var hash string
	m.store.ReadState(func(st *store.State) {
		hash = st.PasswordHash
	})
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(currentPass)) != nil {
		return "", ErrInvalidPassword
	}
	newHash, err := bcrypt.GenerateFromPassword([]byte(newPass), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	if err := m.store.UpdateState(true, func(st *store.State) {
		st.PasswordHash = string(newHash)
	}); err != nil {
		return "", err
	}
	if err := m.store.RotateSessionSecret(); err != nil {
		return "", err
	}
	return m.IssueToken(), nil
}

// IssueToken creates an HMAC-signed session token valid for sessionDuration.
func (m *Manager) IssueToken() string {
	exp := time.Now().Add(sessionDuration).Unix()
	payload := strconv.FormatInt(exp, 10)
	sig := m.sign(payload)
	return payload + "." + sig
}

// VerifyToken checks whether a session token is valid and unexpired.
func (m *Manager) VerifyToken(token string) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return false
	}
	exp, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return false
	}
	expected := m.sign(parts[0])
	return hmac.Equal([]byte(parts[1]), []byte(expected))
}

// SetSessionCookie writes the signed HttpOnly cookie onto the response.
func (m *Manager) SetSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	secure := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(sessionDuration.Seconds()),
	})
}

// ClearSessionCookie removes the session cookie.
func (m *Manager) ClearSessionCookie(w http.ResponseWriter, r *http.Request) {
	secure := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
}

// IsAuthenticated checks the request's session cookie.
func (m *Manager) IsAuthenticated(r *http.Request) bool {
	c, err := r.Cookie(CookieName)
	if err != nil {
		return false
	}
	return m.VerifyToken(c.Value)
}

func (m *Manager) sign(payload string) string {
	var secret string
	m.store.ReadState(func(st *store.State) {
		secret = st.SessionSecret
	})
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payload))
	return hex.EncodeToString(mac.Sum(nil))
}

func (m *Manager) checkRateLimit(ip string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	rec, ok := m.failures[ip]
	if !ok {
		return nil
	}
	if now.Before(rec.lockedTil) {
		wait := int(time.Until(rec.lockedTil).Seconds()) + 1
		return fmt.Errorf("%w（约 %d 秒后重试）", ErrTooManyAttempts, wait)
	}
	if now.Sub(rec.firstFail) > lockWindow {
		delete(m.failures, ip)
	}
	return nil
}

func (m *Manager) recordFailure(ip string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	rec, ok := m.failures[ip]
	if !ok || now.Sub(rec.firstFail) > lockWindow {
		rec = &failRecord{firstFail: now}
		m.failures[ip] = rec
	}
	rec.count++
	if rec.count >= maxFailures {
		rec.lockedTil = now.Add(lockWindow)
	}
	// Opportunistic cleanup so map never grows unbounded.
	if len(m.failures) > 1000 {
		for k, v := range m.failures {
			if now.Sub(v.firstFail) > lockWindow && now.After(v.lockedTil) {
				delete(m.failures, k)
			}
		}
	}
}

func (m *Manager) clearFailure(ip string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.failures, ip)
}

// ClientIP extracts the remote IP for rate-limiting.
func ClientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if idx := strings.IndexByte(xff, ','); idx > 0 {
			return strings.TrimSpace(xff[:idx])
		}
		return strings.TrimSpace(xff)
	}
	if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
		return xri
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func generateReadablePassword(length int) (string, error) {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789"
	out := make([]byte, length)
	max := big.NewInt(int64(len(alphabet)))
	for i := range out {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		out[i] = alphabet[n.Int64()]
	}
	return string(out), nil
}
