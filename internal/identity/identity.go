package identity

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base32"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	KeyFile  = "node.key"
	CertFile = "node.crt"
	idLen    = 26
)

type Identity struct {
	ID   string
	Key  ed25519.PrivateKey
	Cert *x509.Certificate
}

// IDFromCert derives the node ID: base32 lowercase without padding of the
// first 16 bytes of SHA-256 over the certificate's public key.
func IDFromCert(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	var b [16]byte
	copy(b[:], sum[:16])
	enc := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b[:])
	return strings.ToLower(enc)
}

func ValidID(id string) bool {
	if len(id) != idLen {
		return false
	}
	for _, c := range id {
		if (c >= 'a' && c <= 'z') || (c >= '2' && c <= '7') {
			continue
		}
		return false
	}
	return true
}

func Generate() (*Identity, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "agentnet"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &Identity{ID: IDFromCert(cert), Key: priv, Cert: cert}, nil
}

// Init creates a new identity in dir. It refuses to overwrite existing files.
func Init(dir string) (*Identity, error) {
	keyPath := filepath.Join(dir, KeyFile)
	certPath := filepath.Join(dir, CertFile)
	if _, err := os.Stat(keyPath); err == nil {
		return nil, fmt.Errorf("identity already exists at %s", keyPath)
	}
	if _, err := os.Stat(certPath); err == nil {
		return nil, fmt.Errorf("identity already exists at %s", certPath)
	}
	id, err := Generate()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(id.Key)
	if err != nil {
		return nil, err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: id.Cert.Raw})
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		return nil, err
	}
	return id, nil
}

// Load reads the identity from dir. Missing files return (nil, nil).
func Load(dir string) (*Identity, error) {
	keyPath := filepath.Join(dir, KeyFile)
	certPath := filepath.Join(dir, CertFile)
	keyPEM, keyErr := os.ReadFile(keyPath)
	certPEM, certErr := os.ReadFile(certPath)
	if os.IsNotExist(keyErr) && os.IsNotExist(certErr) {
		return nil, nil
	}
	if keyErr != nil {
		return nil, fmt.Errorf("read %s: %w", keyPath, keyErr)
	}
	if certErr != nil {
		return nil, fmt.Errorf("read %s: %w", certPath, certErr)
	}
	kb, _ := pem.Decode(keyPEM)
	if kb == nil || kb.Type != "PRIVATE KEY" {
		return nil, fmt.Errorf("invalid private key PEM in %s", keyPath)
	}
	keyAny, err := x509.ParsePKCS8PrivateKey(kb.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse private key: %w", err)
	}
	priv, ok := keyAny.(ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("private key is not Ed25519")
	}
	cb, _ := pem.Decode(certPEM)
	if cb == nil || cb.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("invalid certificate PEM in %s", certPath)
	}
	cert, err := x509.ParseCertificate(cb.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse certificate: %w", err)
	}
	pub, ok := cert.PublicKey.(ed25519.PublicKey)
	if !ok || !pub.Equal(priv.Public()) {
		return nil, fmt.Errorf("private key does not match certificate")
	}
	return &Identity{ID: IDFromCert(cert), Key: priv, Cert: cert}, nil
}

func (id *Identity) tlsCertificate() tls.Certificate {
	return tls.Certificate{
		Certificate: [][]byte{id.Cert.Raw},
		PrivateKey:  id.Key,
		Leaf:        id.Cert,
	}
}

// ServerTLS builds the server config: clients must present a cert whose ID is
// in trustedIDs.
func ServerTLS(id *Identity, trustedIDs map[string]struct{}) *tls.Config {
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{id.tlsCertificate()},
		ClientAuth:   tls.RequireAnyClientCert,
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) == 0 {
				return fmt.Errorf("agentnet: client certificate required")
			}
			cert, err := x509.ParseCertificate(rawCerts[0])
			if err != nil {
				return fmt.Errorf("agentnet: parse client certificate: %w", err)
			}
			peerID := IDFromCert(cert)
			if _, ok := trustedIDs[peerID]; !ok {
				return fmt.Errorf("agentnet: untrusted peer %s", peerID)
			}
			return nil
		},
	}
}

// ClientTLS builds the client config: the server cert must have exactly the
// expected peer ID. Chain verification is off because peers are self-signed.
func ClientTLS(id *Identity, expectedPeerID string) *tls.Config {
	return &tls.Config{
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true, // trust comes from the pinned peer ID below
		Certificates:       []tls.Certificate{id.tlsCertificate()},
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) == 0 {
				return fmt.Errorf("agentnet: server certificate missing")
			}
			cert, err := x509.ParseCertificate(rawCerts[0])
			if err != nil {
				return fmt.Errorf("agentnet: parse server certificate: %w", err)
			}
			got := IDFromCert(cert)
			if got != expectedPeerID {
				return fmt.Errorf("agentnet: unexpected peer id %s (want %s)", got, expectedPeerID)
			}
			return nil
		},
	}
}

// PeerIDFromTLS returns the node ID of the TLS-authenticated remote cert.
func PeerIDFromTLS(state *tls.ConnectionState) (string, bool) {
	if state == nil || len(state.PeerCertificates) == 0 {
		return "", false
	}
	return IDFromCert(state.PeerCertificates[0]), true
}
