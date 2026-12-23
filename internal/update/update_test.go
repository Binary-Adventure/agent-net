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
	"runtime"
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

func TestAssetName(t *testing.T) {
	cases := []struct {
		goos, goarch string
		want         string
		wantErr      bool
	}{
		{"windows", "amd64", "agentnet-windows-amd64.zip", false},
		{"linux", "amd64", "agentnet-linux-amd64.tar.gz", false},
		{"linux", "arm64", "agentnet-linux-arm64.tar.gz", false},
		{"darwin", "arm64", "agentnet-darwin-arm64.tar.gz", false},
		{"darwin", "amd64", "agentnet-darwin-amd64.tar.gz", false},
		{"windows", "arm64", "", true},
		{"linux", "386", "", true},
		{"darwin", "386", "", true},
		{"freebsd", "amd64", "", true},
	}
	for _, tc := range cases {
		got, err := assetName(tc.goos, tc.goarch)
		if tc.wantErr {
			if err == nil {
				t.Errorf("assetName(%s, %s) = %q, want error", tc.goos, tc.goarch, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("assetName(%s, %s) = %q, %v; want %q", tc.goos, tc.goarch, got, err, tc.want)
		}
	}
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
	backups, _ := filepath.Glob(filepath.Join(dir, "agentnet.exe.old-*"))
	if len(backups) != 1 {
		t.Fatalf("backups after update = %v, want 1", backups)
	}
	if got, _ := os.ReadFile(backups[0]); string(got) != "old-exe" {
		t.Fatalf("backup content = %q", got)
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

func TestCheckBetaChannelSkipsDrafts(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/"+DefaultRepo+"/releases", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]Release{
			{TagName: "v0.7.0-beta.2", Draft: true},
			{TagName: "v0.7.0-beta.1"},
			{TagName: "v0.6.0"},
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	res, err := Check(context.Background(), Options{
		CurrentVersion: "v0.6.0",
		Channel:        "beta",
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
	})
	if err != nil {
		t.Fatalf("Check beta: %v", err)
	}
	if res.Latest != "v0.7.0-beta.1" || !res.UpdateAvailable || res.Channel != "beta" {
		t.Fatalf("beta result = %+v", res)
	}
}

func TestRollbackRestoresNewestBackup(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, exeName(runtime.GOOS))
	older := target + ".old-20200101-000000"
	newer := target + ".old-20200102-000000"
	for path, body := range map[string]string{target: "current", older: "older", newer: "newer"} {
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	name, err := Rollback(dir)
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if name != filepath.Base(newer) {
		t.Fatalf("Rollback name = %q, want %q", name, filepath.Base(newer))
	}
	if got, _ := os.ReadFile(target); string(got) != "newer" {
		t.Fatalf("target after rollback = %q", got)
	}
	if got, _ := os.ReadFile(older); string(got) != "older" {
		t.Fatalf("older backup changed: %q", got)
	}
	moved, _ := filepath.Glob(target + ".rollback-*")
	if len(moved) != 1 {
		t.Fatalf("rollback files = %v, want 1", moved)
	}
	if got, _ := os.ReadFile(moved[0]); string(got) != "current" {
		t.Fatalf("moved current = %q", got)
	}
	if _, err := Rollback(t.TempDir()); err == nil || !strings.Contains(err.Error(), "no previous version backup found") {
		t.Fatalf("Rollback with no backups err = %v", err)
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
