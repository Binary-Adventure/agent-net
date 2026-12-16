package identity

import (
	"crypto/tls"
	"crypto/x509"
	"os"
	"path/filepath"
	"testing"
)

func TestGenerateAndReload(t *testing.T) {
	dir := t.TempDir()
	if id, err := Load(dir); err != nil || id != nil {
		t.Fatalf("Load empty dir = %v, %v; want nil, nil", id, err)
	}
	id, err := Init(dir)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	if !ValidID(id.ID) {
		t.Fatalf("ID %q is not 26 lowercase base32 chars", id.ID)
	}
	if id.ID != IDFromCert(id.Cert) {
		t.Fatalf("ID mismatch with cert-derived ID")
	}
	loaded, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded == nil || loaded.ID != id.ID {
		t.Fatalf("Load = %+v, want ID %s", loaded, id.ID)
	}
	if _, err := Init(dir); err == nil {
		t.Fatalf("second Init succeeded, want refusal to overwrite")
	}
	if _, err := os.Stat(filepath.Join(dir, KeyFile)); err != nil {
		t.Fatalf("key file missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, CertFile)); err != nil {
		t.Fatalf("cert file missing: %v", err)
	}
}

func TestRegeneratedKeyChangesID(t *testing.T) {
	a, err := Init(filepath.Join(t.TempDir(), "a"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := Init(filepath.Join(t.TempDir(), "b"))
	if err != nil {
		t.Fatal(err)
	}
	if a.ID == b.ID {
		t.Fatalf("two fresh identities share ID %s", a.ID)
	}
}

func TestSelfSignedCert(t *testing.T) {
	id, err := Init(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(id.Cert)
	if _, err := id.Cert.Verify(x509.VerifyOptions{Roots: roots}); err != nil {
		t.Fatalf("cert does not verify against itself: %v", err)
	}
}

func TestTLSConfigsMutual(t *testing.T) {
	a, err := Init(filepath.Join(t.TempDir(), "a"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := Init(filepath.Join(t.TempDir(), "b"))
	if err != nil {
		t.Fatal(err)
	}
	srvCfg := ServerTLS(b, map[string]struct{}{a.ID: {}})
	if srvCfg.MinVersion != tls.VersionTLS13 {
		t.Fatalf("server min version = %x, want TLS 1.3", srvCfg.MinVersion)
	}
	cliCfg := ClientTLS(a, b.ID)
	if cliCfg.MinVersion != tls.VersionTLS13 {
		t.Fatalf("client min version = %x, want TLS 1.3", cliCfg.MinVersion)
	}
	// Direct callback checks.
	if err := srvCfg.VerifyPeerCertificate([][]byte{a.Cert.Raw}, nil); err != nil {
		t.Fatalf("trusted client rejected: %v", err)
	}
	if err := srvCfg.VerifyPeerCertificate([][]byte{a.Cert.Raw}, nil); err != nil {
		t.Fatalf("trusted client rejected: %v", err)
	}
	if err := cliCfg.VerifyPeerCertificate([][]byte{b.Cert.Raw}, nil); err != nil {
		t.Fatalf("expected server rejected: %v", err)
	}
	if err := cliCfg.VerifyPeerCertificate([][]byte{a.Cert.Raw}, nil); err == nil {
		t.Fatalf("wrong server ID accepted")
	}
}
