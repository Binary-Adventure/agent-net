package update

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func startSignedRelease(t *testing.T, tag, asset string, archive []byte, priv ed25519.PrivateKey, tamperSig, wrongSum bool) *httptest.Server {
	t.Helper()
	sums := fmt.Sprintf("%s  %s\n", shaBytes(archive), asset)
	if wrongSum {
		sums = strings.Repeat("0", 64) + "  " + asset + "\n"
	}
	sig := ed25519.Sign(priv, []byte(sums))
	if tamperSig {
		sig[0] ^= 0xff
	}
	sigText := base64.StdEncoding.EncodeToString(sig) + "\n"
	var srv *httptest.Server
	mux := http.NewServeMux()
	releaseJSON := func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(Release{
			TagName: tag,
			Assets: []Asset{
				{Name: asset, BrowserDownloadURL: srv.URL + "/download/" + asset},
				{Name: "SHA256SUMS", BrowserDownloadURL: srv.URL + "/download/SHA256SUMS"},
				{Name: "SHA256SUMS.sig", BrowserDownloadURL: srv.URL + "/download/SHA256SUMS.sig"},
			},
		})
	}
	mux.HandleFunc("/repos/"+DefaultRepo+"/releases/latest", releaseJSON)
	mux.HandleFunc("/repos/"+DefaultRepo+"/releases/tags/"+tag, releaseJSON)
	mux.HandleFunc("/download/SHA256SUMS", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, sums)
	})
	mux.HandleFunc("/download/SHA256SUMS.sig", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, sigText)
	})
	mux.HandleFunc("/download/"+asset, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archive)
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestParsePublicKey(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range []string{
		base64.StdEncoding.EncodeToString(pub),
		" " + base64.StdEncoding.EncodeToString(pub) + "\n",
		hex.EncodeToString(pub),
	} {
		got, err := ParsePublicKey(in)
		if err != nil || !got.Equal(pub) {
			t.Errorf("ParsePublicKey(%q) = %v, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "not-a-key", base64.StdEncoding.EncodeToString([]byte("short")), hex.EncodeToString(pub)[:62]} {
		if _, err := ParsePublicKey(bad); err == nil {
			t.Errorf("ParsePublicKey(%q) succeeded", bad)
		}
	}
}

func TestVerifySums(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	sums := []byte("abc  agentnet-windows-amd64.zip\n")
	sig := ed25519.Sign(priv, sums)
	if err := VerifySums(pub, sums, sig); err != nil {
		t.Fatalf("raw signature rejected: %v", err)
	}
	b64 := []byte(base64.StdEncoding.EncodeToString(sig) + "\n")
	if err := VerifySums(pub, sums, b64); err != nil {
		t.Fatalf("base64 signature rejected: %v", err)
	}
	if err := VerifySums(pub, append(sums, 'x'), sig); err == nil {
		t.Fatal("modified sums accepted")
	}
	bad := append([]byte(nil), sig...)
	bad[0] ^= 0xff
	if err := VerifySums(pub, sums, bad); err == nil {
		t.Fatal("bad signature accepted")
	}
}

func TestUpdateVerifiesSignature(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	pubKey := base64.StdEncoding.EncodeToString(pub)
	asset := "agentnet-windows-amd64.zip"
	archive := makeZip(map[string]string{"agentnet.exe": "signed-exe"})

	srv := startSignedRelease(t, "v0.6.0", asset, archive, priv, false, false)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "agentnet.exe"), []byte("old-exe"), 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := Update(context.Background(), Options{
		CurrentVersion: "v0.5.0",
		GOOS:           "windows",
		GOARCH:         "amd64",
		InstallDir:     dir,
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
		PublicKey:      pubKey,
	})
	if err != nil || !res.Updated {
		t.Fatalf("signed Update = %+v, %v", res, err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "agentnet.exe")); string(got) != "signed-exe" {
		t.Fatalf("agentnet.exe = %q", got)
	}

	// Tampered signature: rejected before replacing anything.
	srvBad := startSignedRelease(t, "v0.6.0", asset, archive, priv, true, false)
	dir2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir2, "agentnet.exe"), []byte("old-exe"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = Update(context.Background(), Options{
		CurrentVersion: "v0.5.0",
		GOOS:           "windows",
		GOARCH:         "amd64",
		InstallDir:     dir2,
		APIBaseURL:     srvBad.URL,
		HTTPClient:     srvBad.Client(),
		PublicKey:      pubKey,
	})
	if err == nil || !strings.Contains(err.Error(), "signature") {
		t.Fatalf("tampered signature err = %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir2, "agentnet.exe")); string(got) != "old-exe" {
		t.Fatalf("old exe replaced despite bad signature: %q", got)
	}

	// Valid signature but wrong checksum: archive check still rejects.
	srvWrong := startSignedRelease(t, "v0.6.0", asset, archive, priv, false, true)
	dir3 := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir3, "agentnet.exe"), []byte("old-exe"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = Update(context.Background(), Options{
		CurrentVersion: "v0.5.0",
		GOOS:           "windows",
		GOARCH:         "amd64",
		InstallDir:     dir3,
		APIBaseURL:     srvWrong.URL,
		HTTPClient:     srvWrong.Client(),
		PublicKey:      pubKey,
	})
	if err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("wrong checksum err = %v", err)
	}
}
