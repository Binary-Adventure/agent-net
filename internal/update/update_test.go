package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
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

func makeZip(files map[string]string) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, _ := zw.Create(name)
		_, _ = w.Write([]byte(body))
	}
	_ = zw.Close()
	return buf.Bytes()
}

func makeTarGz(files map[string]string) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte(body))
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

func shaBytes(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func startFakeRelease(t *testing.T, tag string, asset string, archive []byte, breakSum bool) *httptest.Server {
	t.Helper()
	sums := fmt.Sprintf("%s  %s\n", shaBytes(archive), asset)
	if breakSum {
		sums = strings.Repeat("0", 64) + "  " + asset + "\n"
	}
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/"+DefaultRepo+"/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(Release{
			TagName: tag,
			Assets: []Asset{
				{Name: asset, BrowserDownloadURL: srv.URL + "/download/" + asset},
				{Name: "SHA256SUMS", BrowserDownloadURL: srv.URL + "/download/SHA256SUMS"},
			},
		})
	})
	mux.HandleFunc("/repos/"+DefaultRepo+"/releases/tags/"+tag, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(Release{
			TagName: tag,
			Assets: []Asset{
				{Name: asset, BrowserDownloadURL: srv.URL + "/download/" + asset},
				{Name: "SHA256SUMS", BrowserDownloadURL: srv.URL + "/download/SHA256SUMS"},
			},
		})
	})
	mux.HandleFunc("/download/SHA256SUMS", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, sums)
	})
	mux.HandleFunc("/download/"+asset, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archive)
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestVersionCompare(t *testing.T) {
	if !newer("v0.5.0", "v0.6.0") {
		t.Fatal("0.6.0 should be newer than 0.5.0")
	}
	if newer("v0.6.0", "v0.6.0") {
		t.Fatal("equal versions not newer")
	}
	if newer("v0.7.0", "v0.6.0") {
		t.Fatal("older latest not newer")
	}
	if !newer("0.1.0-dev", "v0.6.0") {
		t.Fatal("dev build should update to release")
	}
	if newer("v0.6.0", "v0.6.0-rc1") {
		t.Fatal("prerelease tag with same core should not override release")
	}
}

func TestUpdateWindowsZipAndVerify(t *testing.T) {
	asset := "agentnet-windows-amd64.zip"
	archive := makeZip(map[string]string{
		"agentnet.exe":           "new-exe-bytes",
		"agentnet.bat":           "@echo off\r\n",
		"agentnet-autostart.ps1": "ps1",
		"LICENSE":                "MIT",
		"GO-LICENSE":             "BSD",
	})
	srv := startFakeRelease(t, "v0.6.0", asset, archive, false)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "agentnet.exe"), []byte("old-exe"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "agentnet-autoupdate.ps1"), []byte("old-ps1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte("user-config"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := Update(context.Background(), Options{
		CurrentVersion: "v0.5.0",
		GOOS:           "windows",
		GOARCH:         "amd64",
		InstallDir:     dir,
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if !res.Updated || !res.UpdateAvailable || res.Latest != "v0.6.0" || res.Restarted {
		t.Fatalf("result = %+v", res)
	}
	for name, want := range map[string]string{"agentnet.exe": "new-exe-bytes", "LICENSE": "MIT", "GO-LICENSE": "BSD"} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q, %v; want %q", name, got, err, want)
		}
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "config.json")); string(got) != "user-config" {
		t.Fatalf("config.json was modified: %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "agentnet-autoupdate.ps1")); string(got) != "old-ps1" {
		t.Fatalf("unrelated file modified: %q", got)
	}
	// Up to date check makes no change.
	res, err = Update(context.Background(), Options{
		CurrentVersion: "v0.6.0",
		GOOS:           "windows",
		GOARCH:         "amd64",
		InstallDir:     dir,
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
	})
	if err != nil || res.Updated || res.UpdateAvailable || res.Message != "already up to date" {
		t.Fatalf("up-to-date result = %+v, %v", res, err)
	}
	// CheckOnly reports availability without touching files.
	res, err = Update(context.Background(), Options{
		CurrentVersion: "v0.5.0",
		GOOS:           "windows",
		GOARCH:         "amd64",
		InstallDir:     dir,
		CheckOnly:      true,
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
	})
	if err != nil || !res.UpdateAvailable || res.Updated {
		t.Fatalf("check result = %+v, %v", res, err)
	}
	// Explicit target version path.
	res, err = Update(context.Background(), Options{
		CurrentVersion: "v0.5.0",
		Version:        "v0.6.0",
		Force:          true,
		GOOS:           "windows",
		GOARCH:         "amd64",
		InstallDir:     dir,
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
	})
	if err != nil || !res.Updated {
		t.Fatalf("forced explicit version result = %+v, %v", res, err)
	}
}

func TestUpdateChecksumMismatchLeavesOldExe(t *testing.T) {
	asset := "agentnet-windows-amd64.zip"
	archive := makeZip(map[string]string{"agentnet.exe": "evil"})
	srv := startFakeRelease(t, "v0.6.0", asset, archive, true)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "agentnet.exe"), []byte("old-exe"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := Update(context.Background(), Options{
		CurrentVersion: "v0.5.0",
		GOOS:           "windows",
		GOARCH:         "amd64",
		InstallDir:     dir,
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
	})
	if err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("Update err = %v, want sha256 mismatch", err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "agentnet.exe")); string(got) != "old-exe" {
		t.Fatalf("old exe replaced despite checksum mismatch: %q", got)
	}
}

func TestUpdateLinuxTarGz(t *testing.T) {
	asset := "agentnet-linux-amd64.tar.gz"
	archive := makeTarGz(map[string]string{"agentnet": "linux-exe", "LICENSE": "MIT", "GO-LICENSE": "BSD"})
	srv := startFakeRelease(t, "v0.6.0", asset, archive, false)
	dir := t.TempDir()
	res, err := Update(context.Background(), Options{
		CurrentVersion: "v0.5.0",
		GOOS:           "linux",
		GOARCH:         "amd64",
		InstallDir:     dir,
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
	})
	if err != nil || !res.Updated {
		t.Fatalf("linux Update = %+v, %v", res, err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "agentnet")); string(got) != "linux-exe" {
		t.Fatalf("agentnet = %q", got)
	}
}

func TestExtractRejectsUnsafeArchiveEntries(t *testing.T) {
	archive := makeZip(map[string]string{"../evil.txt": "x"})
	path := filepath.Join(t.TempDir(), "bad.zip")
	if err := os.WriteFile(path, archive, 0o600); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "out")
	if err := extractArchive(path, dest, "bad.zip"); err == nil {
		t.Fatalf("extractArchive accepted ../evil.txt")
	}
}
