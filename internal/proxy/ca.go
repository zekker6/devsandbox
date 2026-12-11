package proxy

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"time"

	"devsandbox/internal/config"
	"devsandbox/internal/fsutil"
	"devsandbox/internal/notice"
)

const (
	caValidityDays = 3650 // 10 years
	caRSAKeyBits   = 4096
	leafRSAKeyBits = 2048
	caLockFile     = ".lock"
)

type CA struct {
	Certificate *x509.Certificate
	PrivateKey  crypto.Signer
	CertPEM     []byte
}

// LoadOrCreateCA returns the sandbox's CA, creating it on first use.
//
// Concurrent launches of one project share the CA files, so the existence check
// and the creation run under an exclusive lock. Without it, two launches that
// both find no CA each generate one: the last writer wins on disk, and the
// other launch's proxy signs with a CA its sandbox does not trust, failing
// every TLS handshake until that session restarts.
func LoadOrCreateCA(cfg *Config) (*CA, error) {
	if err := cfg.EnsureCADir(); err != nil {
		return nil, fmt.Errorf("failed to create CA directory: %w", err)
	}
	lock, err := fsutil.AcquireFileLock(filepath.Join(cfg.CADir, caLockFile))
	if err != nil {
		return nil, fmt.Errorf("failed to lock CA directory: %w", err)
	}
	defer func() { _ = lock.Release() }()

	if !cfg.CAExists() {
		return CreateCA(cfg)
	}
	ca, err := LoadCA(cfg)
	if err != nil {
		return nil, err
	}
	// Regenerating here would leave a concurrent session of this project
	// trusting a CA its proxy no longer signs with, so a configured type the
	// existing CA does not match is reported rather than applied.
	if cfg.CAKeyType != "" && keyType(ca.PrivateKey) != cfg.CAKeyType {
		notice.Warn("proxy.ca_key_type = %q is not applied: this sandbox already has a %s CA; remove %s to generate a %s CA on the next launch",
			cfg.CAKeyType, keyType(ca.PrivateKey), cfg.CADir, cfg.CAKeyType)
	}
	return ca, nil
}

func LoadCA(cfg *Config) (*CA, error) {
	certPEM, err := os.ReadFile(cfg.CACertPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read CA certificate: %w", err)
	}

	keyPEM, err := os.ReadFile(cfg.CAKeyPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read CA key: %w", err)
	}

	certBlock, _ := pem.Decode(certPEM)
	if certBlock == nil {
		return nil, fmt.Errorf("failed to decode CA certificate PEM")
	}

	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		return nil, fmt.Errorf("failed to parse CA certificate: %w", err)
	}

	keyBlock, _ := pem.Decode(keyPEM)
	if keyBlock == nil {
		return nil, fmt.Errorf("failed to decode CA key PEM")
	}

	key, err := parseCAPrivateKey(keyBlock)
	if err != nil {
		return nil, fmt.Errorf("failed to parse CA key: %w", err)
	}

	// A key that does not match the certificate signs leaf certificates no
	// client can verify, so every session would fail TLS with no clear cause.
	pub, ok := key.Public().(interface{ Equal(crypto.PublicKey) bool })
	if !ok || !pub.Equal(cert.PublicKey) {
		return nil, fmt.Errorf("CA key does not match CA certificate; remove %s to generate a new CA", cfg.CADir)
	}

	return &CA{
		Certificate: cert,
		PrivateKey:  key,
		CertPEM:     certPEM,
	}, nil
}

// parseCAPrivateKey parses ECDSA (SEC 1), legacy RSA (PKCS#1), and PKCS#8 CA
// private keys so existing sandboxes with RSA CAs continue working seamlessly
// alongside newly generated ECDSA P-256 CAs.
func parseCAPrivateKey(block *pem.Block) (crypto.Signer, error) {
	switch block.Type {
	case "EC PRIVATE KEY":
		return x509.ParseECPrivateKey(block.Bytes)
	case "RSA PRIVATE KEY":
		return x509.ParsePKCS1PrivateKey(block.Bytes)
	case "PRIVATE KEY":
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		signer, ok := parsed.(crypto.Signer)
		if !ok {
			return nil, fmt.Errorf("unsupported PKCS#8 key type %T", parsed)
		}
		return signer, nil
	default:
		if k, err := x509.ParseECPrivateKey(block.Bytes); err == nil {
			return k, nil
		}
		return x509.ParsePKCS1PrivateKey(block.Bytes)
	}
}

func CreateCA(cfg *Config) (*CA, error) {
	if err := cfg.EnsureCADir(); err != nil {
		return nil, fmt.Errorf("failed to create CA directory: %w", err)
	}

	// ECDSA P-256 generates in <0.1ms (vs 300ms-1.5s for RSA-4096), and
	// goproxy's signer picks the leaf key type from the CA key, so it also
	// makes every first request to a new host faster.
	privateKey, keyBlock, err := generateKey(cfg.CAKeyType, caRSAKeyBits)
	if err != nil {
		return nil, fmt.Errorf("failed to generate CA key: %w", err)
	}

	serialNumber, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, fmt.Errorf("failed to generate serial number: %w", err)
	}

	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: serialNumber,
		Subject: pkix.Name{
			Organization:       []string{"DevSandbox"},
			OrganizationalUnit: []string{"Proxy CA"},
			CommonName:         "DevSandbox Proxy CA",
		},
		NotBefore:             now,
		NotAfter:              now.AddDate(0, 0, caValidityDays),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            1,
	}

	certDER, err := x509.CreateCertificate(rand.Reader, template, template, privateKey.Public(), privateKey)
	if err != nil {
		return nil, fmt.Errorf("failed to create CA certificate: %w", err)
	}

	cert, err := x509.ParseCertificate(certDER)
	if err != nil {
		return nil, fmt.Errorf("failed to parse created certificate: %w", err)
	}

	certPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: certDER,
	})

	keyPEM := pem.EncodeToMemory(keyBlock)

	// Key first, certificate last: CAExists needs both files, so a reader never
	// sees a complete-looking pair before the certificate is in place, and each
	// rename leaves a file either absent or whole.
	if err := fsutil.WriteFileAtomic(cfg.CAKeyPath, keyPEM, 0o600); err != nil {
		return nil, fmt.Errorf("failed to write CA key: %w", err)
	}

	if err := fsutil.WriteFileAtomic(cfg.CACertPath, certPEM, 0o644); err != nil {
		return nil, fmt.Errorf("failed to write CA certificate: %w", err)
	}

	return &CA{
		Certificate: cert,
		PrivateKey:  privateKey,
		CertPEM:     certPEM,
	}, nil
}

// keyType names the algorithm of a CA key in proxy.ca_key_type terms.
func keyType(key crypto.Signer) string {
	if _, ok := key.(*rsa.PrivateKey); ok {
		return config.CAKeyTypeRSA
	}
	return config.CAKeyTypeECDSA
}

// generateKey creates an RSA key of rsaBits for config.CAKeyTypeRSA and an
// ECDSA P-256 key otherwise, with its PEM block.
func generateKey(kind string, rsaBits int) (crypto.Signer, *pem.Block, error) {
	if kind == config.CAKeyTypeRSA {
		key, err := rsa.GenerateKey(rand.Reader, rsaBits)
		if err != nil {
			return nil, nil, err
		}
		return key, &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return key, &pem.Block{Type: "EC PRIVATE KEY", Bytes: der}, nil
}

// SignCertificate issues a leaf certificate for host whose key type matches
// the CA key, as goproxy's own signer does.
func (ca *CA) SignCertificate(host string) ([]byte, []byte, error) {
	privateKey, keyBlock, err := generateKey(keyType(ca.PrivateKey), leafRSAKeyBits)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to generate server key: %w", err)
	}

	serialNumber, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, nil, fmt.Errorf("failed to generate serial number: %w", err)
	}

	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: serialNumber,
		Subject: pkix.Name{
			Organization: []string{"DevSandbox"},
			CommonName:   host,
		},
		NotBefore:             now,
		NotAfter:              now.AddDate(0, 0, 365),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{host},
	}

	certDER, err := x509.CreateCertificate(rand.Reader, template, ca.Certificate, privateKey.Public(), ca.PrivateKey)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to sign certificate: %w", err)
	}

	certPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: certDER,
	})

	return certPEM, pem.EncodeToMemory(keyBlock), nil
}
