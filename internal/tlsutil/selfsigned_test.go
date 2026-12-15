package tlsutil

import (
	"crypto/tls"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestEnsureSelfSigned100Years(t *testing.T) {
	dir := t.TempDir()
	certPath := filepath.Join(dir, "certs", "selfsigned.crt")
	keyPath := filepath.Join(dir, "certs", "selfsigned.key")

	info, err := EnsureSelfSigned(certPath, keyPath, []string{"1.2.3.4", "bt.example.com"}, false)
	if err != nil {
		t.Fatalf("EnsureSelfSigned failed: %v", err)
	}
	if !info.Generated || !info.SelfSigned {
		t.Fatalf("expected Generated=true SelfSigned=true, got %+v", info)
	}

	// Verify ~100-year validity.
	years := info.NotAfter.Sub(info.NotBefore).Hours() / (24 * 365.2425)
	if years < 99.5 || years > 100.5 {
		t.Fatalf("expected ~100 year validity, got %.2f years (%v -> %v)", years, info.NotBefore, info.NotAfter)
	}

	// Verify custom SANs included.
	hasIP, hasDNS := false, false
	for _, s := range info.SANs {
		if s == "1.2.3.4" {
			hasIP = true
		}
		if s == "bt.example.com" {
			hasDNS = true
		}
	}
	if !hasIP || !hasDNS {
		t.Fatalf("missing custom SANs: %v", info.SANs)
	}

	// Verify key pair loads cleanly for TLS server use.
	if _, err := tls.LoadX509KeyPair(certPath, keyPath); err != nil {
		t.Fatalf("LoadX509KeyPair failed: %v", err)
	}

	// Calling again without forceRegenerate must reuse the same cert.
	info2, err := EnsureSelfSigned(certPath, keyPath, nil, false)
	if err != nil {
		t.Fatalf("second EnsureSelfSigned failed: %v", err)
	}
	if info2.Generated {
		t.Fatal("expected existing certificate to be reused")
	}
	if info2.Fingerprint != info.Fingerprint {
		t.Fatalf("fingerprint changed unexpectedly: %s != %s", info2.Fingerprint, info.Fingerprint)
	}

	// Force regenerate creates a brand-new cert with a new fingerprint.
	time.Sleep(10 * time.Millisecond)
	info3, err := EnsureSelfSigned(certPath, keyPath, []string{"new.example.com"}, true)
	if err != nil {
		t.Fatalf("force regenerate failed: %v", err)
	}
	if !info3.Generated || info3.Fingerprint == info.Fingerprint {
		t.Fatalf("expected newly generated cert with different fingerprint")
	}

	if _, err := os.Stat(certPath); err != nil {
		t.Fatalf("cert file missing: %v", err)
	}
}
