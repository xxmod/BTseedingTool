package tlsutil

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const SelfSignedYears = 100

// CertInfo describes an active or generated TLS certificate (never includes private key material).
type CertInfo struct {
	CertPath    string    `json:"cert_path"`
	KeyPath     string    `json:"key_path"`
	SelfSigned  bool      `json:"self_signed"`
	NotBefore   time.Time `json:"not_before"`
	NotAfter    time.Time `json:"not_after"`
	Fingerprint string    `json:"fingerprint"`
	SANs        []string  `json:"sans"`
	Generated   bool      `json:"generated"`
}

// ResolveCert returns the certificate & key file paths for HTTPS, generating a 100-year
// self-signed certificate when autoSelfSigned is enabled or custom paths are empty.
func ResolveCert(dataDir string, autoSelfSigned bool, certFile, keyFile string, extraHosts []string) (CertInfo, error) {
	certFile = strings.TrimSpace(certFile)
	keyFile = strings.TrimSpace(keyFile)

	if !autoSelfSigned && (certFile != "" || keyFile != "") {
		if certFile == "" || keyFile == "" {
			return CertInfo{}, errors.New("自定义 HTTPS 证书必须同时提供证书路径和私钥路径")
		}
		info, err := InspectCertPair(certFile, keyFile, false)
		if err != nil {
			return CertInfo{}, fmt.Errorf("加载自定义 HTTPS 证书失败: %w", err)
		}
		return info, nil
	}

	certDir := filepath.Join(dataDir, "certs")
	defaultCert := filepath.Join(certDir, "selfsigned.crt")
	defaultKey := filepath.Join(certDir, "selfsigned.key")
	return EnsureSelfSigned(defaultCert, defaultKey, extraHosts, false)
}

// EnsureSelfSigned loads an existing valid self-signed pair or generates a fresh 100-year ECDSA P-256 certificate.
func EnsureSelfSigned(certPath, keyPath string, extraHosts []string, forceRegenerate bool) (CertInfo, error) {
	if !forceRegenerate {
		if info, err := InspectCertPair(certPath, keyPath, true); err == nil {
			if time.Now().Add(24 * time.Hour).Before(info.NotAfter) {
				return info, nil
			}
		}
	}

	if err := os.MkdirAll(filepath.Dir(certPath), 0o700); err != nil {
		return CertInfo{}, fmt.Errorf("创建证书目录失败: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
		return CertInfo{}, fmt.Errorf("创建私钥目录失败: %w", err)
	}

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return CertInfo{}, fmt.Errorf("生成 ECDSA 私钥失败: %w", err)
	}

	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return CertInfo{}, fmt.Errorf("生成证书序列号失败: %w", err)
	}

	now := time.Now()
	notBefore := now.Add(-1 * time.Hour)
	notAfter := now.AddDate(SelfSignedYears, 0, 0)

	dnsNames, ipAddrs := collectSANs(extraHosts)

	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   "BTSeeder Self-Signed",
			Organization: []string{"BTSeeder"},
		},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dnsNames,
		IPAddresses:           ipAddrs,
	}

	derBytes, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		return CertInfo{}, fmt.Errorf("签发自签名证书失败: %w", err)
	}

	keyBytes, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		return CertInfo{}, fmt.Errorf("编码私钥失败: %w", err)
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derBytes})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes})

	if err := writeFileAtomic(certPath, certPEM, 0o644); err != nil {
		return CertInfo{}, fmt.Errorf("写入证书文件失败: %w", err)
	}
	if err := writeFileAtomic(keyPath, keyPEM, 0o600); err != nil {
		return CertInfo{}, fmt.Errorf("写入私钥文件失败: %w", err)
	}

	info, err := InspectCertPair(certPath, keyPath, true)
	if err != nil {
		return CertInfo{}, err
	}
	info.Generated = true
	return info, nil
}

// InspectCertPair validates a PEM cert/key pair and extracts public metadata.
func InspectCertPair(certPath, keyPath string, selfSigned bool) (CertInfo, error) {
	pair, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return CertInfo{}, err
	}
	if len(pair.Certificate) == 0 {
		return CertInfo{}, errors.New("证书链为空")
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return CertInfo{}, err
	}

	sum := sha256.Sum256(leaf.Raw)
	sans := make([]string, 0, len(leaf.DNSNames)+len(leaf.IPAddresses))
	sans = append(sans, leaf.DNSNames...)
	for _, ip := range leaf.IPAddresses {
		sans = append(sans, ip.String())
	}

	return CertInfo{
		CertPath:    certPath,
		KeyPath:     keyPath,
		SelfSigned:  selfSigned,
		NotBefore:   leaf.NotBefore,
		NotAfter:    leaf.NotAfter,
		Fingerprint: formatFingerprint(sum[:]),
		SANs:        sans,
	}, nil
}

func collectSANs(extraHosts []string) (dnsNames []string, ipAddrs []net.IP) {
	dnsSeen := make(map[string]struct{})
	ipSeen := make(map[string]struct{})

	addHost := func(h string) {
		h = strings.TrimSpace(h)
		if h == "" {
			return
		}
		if ip := net.ParseIP(h); ip != nil {
			key := ip.String()
			if _, ok := ipSeen[key]; !ok {
				ipSeen[key] = struct{}{}
				ipAddrs = append(ipAddrs, ip)
			}
			return
		}
		h = strings.ToLower(h)
		if _, ok := dnsSeen[h]; !ok {
			dnsSeen[h] = struct{}{}
			dnsNames = append(dnsNames, h)
		}
	}

	addHost("localhost")
	addHost("127.0.0.1")
	addHost("::1")

	if hn, err := os.Hostname(); err == nil && hn != "" {
		addHost(hn)
	}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if ipNet, ok := a.(*net.IPNet); ok && ipNet.IP != nil {
				if ipNet.IP.IsLinkLocalUnicast() || ipNet.IP.IsLinkLocalMulticast() {
					continue
				}
				addHost(ipNet.IP.String())
			}
		}
	}
	for _, h := range extraHosts {
		addHost(h)
	}
	return dnsNames, ipAddrs
}

func formatFingerprint(raw []byte) string {
	hx := strings.ToUpper(hex.EncodeToString(raw))
	parts := make([]string, 0, len(raw))
	for i := 0; i < len(hx); i += 2 {
		parts = append(parts, hx[i:i+2])
	}
	return strings.Join(parts, ":")
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
