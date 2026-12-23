package update

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultRepo    = "Binary-Adventure/agent-net"
	DefaultAPIBase = "https://api.github.com"
	maxDownload    = 256 << 20
)

type Asset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

type Release struct {
	TagName string  `json:"tag_name"`
	Assets  []Asset `json:"assets"`
	Draft   bool    `json:"draft"`
}

type Options struct {
	Repo           string
	CurrentVersion string
	Version        string // optional target tag; empty = latest release
	Channel        string // "stable" (default) or "beta"
	GOOS           string
	GOARCH         string
	InstallDir     string
	CheckOnly      bool
	Force          bool
	Restart        bool
	APIBaseURL     string
	HTTPClient     *http.Client
	PublicKey      string // optional base64/hex Ed25519 key for SHA256SUMS.sig
}

type Result struct {
	Current         string `json:"current"`
	Latest          string `json:"latest"`
	Channel         string `json:"channel,omitempty"`
	UpdateAvailable bool   `json:"update_available"`
	Updated         bool   `json:"updated"`
	InstallDir      string `json:"install_dir,omitempty"`
	ExePath         string `json:"exe_path,omitempty"`
	Restarted       bool   `json:"restarted"`
	Message         string `json:"message"`
}

func exeName(goos string) string {
	if goos == "windows" {
		return "agentnet.exe"
	}
	return "agentnet"
}

func assetName(goos, goarch string) (string, error) {
	switch goos {
	case "windows":
		if goarch == "amd64" {
			return "agentnet-windows-amd64.zip", nil
		}
	case "linux":
		if goarch == "amd64" || goarch == "arm64" {
			return "agentnet-linux-" + goarch + ".tar.gz", nil
		}
	case "darwin":
		if goarch == "amd64" || goarch == "arm64" {
			return "agentnet-darwin-" + goarch + ".tar.gz", nil
		}
	}
	return "", fmt.Errorf("unsupported platform %s/%s (release has windows/amd64, linux/amd64, linux/arm64, darwin/amd64, darwin/arm64)", goos, goarch)
}

func normalizeVersion(v string) string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "v")
	return v
}

func parseSemver(v string) ([3]int, bool) {
	v = normalizeVersion(v)
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return [3]int{}, false
	}
	var out [3]int
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return [3]int{}, false
		}
		out[i] = n
	}
	return out, true
}

// newer reports whether latest is newer than current. Unparseable current
// versions (dev builds) are treated as older unless equal.
func newer(current, latest string) bool {
	if normalizeVersion(current) == normalizeVersion(latest) {
		return false
	}
	cur, ok1 := parseSemver(current)
	lat, ok2 := parseSemver(latest)
	if !ok1 || !ok2 {
		return true
	}
	for i := 0; i < 3; i++ {
		if lat[i] != cur[i] {
			return lat[i] > cur[i]
		}
	}
	return false
}

func normalizeChannel(ch string) string {
	if ch == "" {
		return "stable"
	}
	return ch
}

func githubGet(ctx context.Context, client *http.Client, endpoint string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "agentnet-updater")
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch release: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("read release response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(data))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return nil, fmt.Errorf("release lookup HTTP %d: %s", resp.StatusCode, msg)
	}
	return data, nil
}

func fetchRelease(ctx context.Context, client *http.Client, apiBase, repo, version, channel string) (*Release, error) {
	base := strings.TrimRight(apiBase, "/")
	if base == "" {
		base = DefaultAPIBase
	}
	if version == "" && channel == "beta" {
		data, err := githubGet(ctx, client, base+"/repos/"+repo+"/releases?per_page=20")
		if err != nil {
			return nil, err
		}
		var list []Release
		if err := json.Unmarshal(data, &list); err != nil {
			return nil, fmt.Errorf("parse releases JSON: %w", err)
		}
		for i := range list {
			if !list[i].Draft && list[i].TagName != "" {
				return &list[i], nil
			}
		}
		return nil, errors.New("no non-draft releases found")
	}
	endpoint := base + "/repos/" + repo + "/releases/latest"
	if version != "" {
		endpoint = base + "/repos/" + repo + "/releases/tags/" + url.PathEscape(version)
	}
	data, err := githubGet(ctx, client, endpoint)
	if err != nil {
		return nil, err
	}
	var rel Release
	if err := json.Unmarshal(data, &rel); err != nil {
		return nil, fmt.Errorf("parse release JSON: %w", err)
	}
	if rel.TagName == "" {
		return nil, errors.New("release response has no tag_name")
	}
	return &rel, nil
}

func assetURL(rel *Release, name, repo string) string {
	for _, a := range rel.Assets {
		if a.Name == name && a.BrowserDownloadURL != "" {
			return a.BrowserDownloadURL
		}
	}
	return "https://github.com/" + repo + "/releases/download/" + url.PathEscape(rel.TagName) + "/" + name
}

func download(ctx context.Context, client *http.Client, url, path string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "agentnet-updater")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("download %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("download %s: HTTP %d %s", url, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	n, err := io.Copy(f, io.LimitReader(resp.Body, maxDownload+1))
	if err != nil {
		return err
	}
	if n > maxDownload {
		return fmt.Errorf("download %s exceeds %d bytes limit", url, maxDownload)
	}
	return f.Close()
}

func verifySHA256(filePath, sumsPath, assetName string) error {
	sums, err := os.ReadFile(sumsPath)
	if err != nil {
		return err
	}
	expected := ""
	for _, line := range strings.Split(string(sums), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && strings.TrimPrefix(fields[1], "*") == assetName {
			expected = strings.ToLower(fields[0])
			break
		}
	}
	if expected == "" {
		return fmt.Errorf("SHA256SUMS has no entry for %s", assetName)
	}
	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	actual := hex.EncodeToString(h.Sum(nil))
	if actual != expected {
		return fmt.Errorf("sha256 mismatch for %s: expected %s, got %s", assetName, expected, actual)
	}
	return nil
}

func safeExtractName(name string) (string, error) {
	if name == "" || strings.ContainsAny(name, "\\\x00") || strings.Contains(name, ":") {
		return "", fmt.Errorf("unsafe archive entry %q", name)
	}
	clean := filepath.Clean(filepath.FromSlash(name))
	if filepath.IsAbs(clean) || clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) || !filepath.IsLocal(clean) {
		return "", fmt.Errorf("unsafe archive entry %q", name)
	}
	return clean, nil
}

func extractArchive(archivePath, destDir, asset string) error {
	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return err
	}
	switch {
	case strings.HasSuffix(asset, ".zip"):
		zr, err := zip.OpenReader(archivePath)
		if err != nil {
			return fmt.Errorf("open zip: %w", err)
		}
		defer zr.Close()
		for _, f := range zr.File {
			if f.FileInfo().IsDir() {
				continue
			}
			clean, err := safeExtractName(f.Name)
			if err != nil {
				return err
			}
			if err := extractZipFile(f, filepath.Join(destDir, clean)); err != nil {
				return err
			}
		}
		return nil
	case strings.HasSuffix(asset, ".tar.gz"):
		f, err := os.Open(archivePath)
		if err != nil {
			return err
		}
		defer f.Close()
		gz, err := gzip.NewReader(f)
		if err != nil {
			return fmt.Errorf("open gzip: %w", err)
		}
		defer gz.Close()
		tr := tar.NewReader(gz)
		for {
			hdr, err := tr.Next()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("read tar: %w", err)
			}
			if hdr.Typeflag == tar.TypeDir {
				continue
			}
			if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
				return fmt.Errorf("unsupported tar entry %q", hdr.Name)
			}
			clean, err := safeExtractName(hdr.Name)
			if err != nil {
				return err
			}
			target := filepath.Join(destDir, clean)
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			w, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(w, io.LimitReader(tr, maxDownload))
			closeErr := w.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
		}
	default:
		return fmt.Errorf("unsupported archive type: %s", asset)
	}
}

func extractZipFile(f *zip.File, target string) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	w, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(w, io.LimitReader(rc, maxDownload))
	closeErr := w.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func atomicWrite(target string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(target)
	tmp, err := os.CreateTemp(dir, filepath.Base(target)+".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	_ = os.Chmod(name, mode)
	_ = os.Remove(target)
	if err := os.Rename(name, target); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}

func replaceInstalledFiles(extractDir, installDir, exeName string) error {
	if err := os.MkdirAll(installDir, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(extractDir)
	if err != nil {
		return err
	}
	foundExe := false
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		src := filepath.Join(extractDir, ent.Name())
		data, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		target := filepath.Join(installDir, ent.Name())
		if ent.Name() == exeName {
			foundExe = true
			tmp, err := os.CreateTemp(installDir, exeName+".new-*")
			if err != nil {
				return err
			}
			tmpName := tmp.Name()
			if _, err := tmp.Write(data); err != nil {
				tmp.Close()
				os.Remove(tmpName)
				return err
			}
			if err := tmp.Close(); err != nil {
				os.Remove(tmpName)
				return err
			}
			_ = os.Chmod(tmpName, 0o755)
			oldPath := ""
			if _, statErr := os.Stat(target); statErr == nil {
				stamp := time.Now().UTC().Format("20060102-150405")
				oldPath = target + ".old-" + stamp
				for i := 1; ; i++ {
					if _, err := os.Stat(oldPath); os.IsNotExist(err) {
						break
					}
					oldPath = target + ".old-" + stamp + "-" + strconv.Itoa(i)
				}
				if err := os.Rename(target, oldPath); err != nil {
					os.Remove(tmpName)
					return fmt.Errorf("replace running %s: %w", exeName, err)
				}
			}
			if err := os.Rename(tmpName, target); err != nil {
				if oldPath != "" {
					_ = os.Rename(oldPath, target)
				}
				os.Remove(tmpName)
				return err
			}
			if matches, _ := filepath.Glob(target + ".old-*"); len(matches) > 0 {
				sort.Sort(sort.Reverse(sort.StringSlice(matches)))
				for _, old := range matches[1:] {
					_ = os.Remove(old) // may stay locked by a running MCP proxy
				}
			}
			continue
		}
		mode := os.FileMode(0o644)
		if strings.HasSuffix(strings.ToLower(ent.Name()), ".bat") || strings.HasSuffix(strings.ToLower(ent.Name()), ".ps1") {
			mode = 0o755
		}
		if err := atomicWrite(target, data, mode); err != nil {
			return err
		}
	}
	if !foundExe {
		return fmt.Errorf("archive does not contain %s", exeName)
	}
	return nil
}

func restartDaemon() (bool, error) {
	if runtime.GOOS != "windows" {
		return false, nil
	}
	ps := fmt.Sprintf(`$me=%d; Get-CimInstance Win32_Process -Filter "Name='agentnet.exe'" | Where-Object { $_.ProcessId -ne $me -and $_.CommandLine -match ' run ' } | ForEach-Object { Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue }`, os.Getpid())
	_ = exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", ps).Run()
	time.Sleep(500 * time.Millisecond)
	if err := exec.Command("schtasks", "/Query", "/TN", "agentnet").Run(); err != nil {
		return false, nil
	}
	if err := exec.Command("schtasks", "/Run", "/TN", "agentnet").Run(); err != nil {
		return false, err
	}
	return true, nil
}

// RestartDaemon restarts the running Windows agentnet task, if present.
func RestartDaemon() (bool, error) {
	return restartDaemon()
}

// Rollback restores the newest *.old-* backup of the installed executable and
// moves the current executable aside. It returns the restored backup name.
func Rollback(installDir string) (string, error) {
	name := exeName(runtime.GOOS)
	target := filepath.Join(installDir, name)
	matches, err := filepath.Glob(target + ".old-*")
	if err != nil {
		return "", err
	}
	if len(matches) == 0 {
		return "", errors.New("no previous version backup found")
	}
	sort.Sort(sort.Reverse(sort.StringSlice(matches)))
	newest := matches[0]
	if _, err := os.Stat(target); err == nil {
		stamp := time.Now().UTC().Format("20060102-150405")
		if err := os.Rename(target, target+".rollback-"+stamp); err != nil {
			return "", fmt.Errorf("move current %s aside: %w", name, err)
		}
	} else if !os.IsNotExist(err) {
		return "", err
	}
	if err := os.Rename(newest, target); err != nil {
		return "", fmt.Errorf("restore %s: %w", filepath.Base(newest), err)
	}
	return filepath.Base(newest), nil
}

// Check looks up the latest GitHub release and reports whether an update is
// available without downloading anything.
func Check(ctx context.Context, opts Options) (Result, error) {
	repo := opts.Repo
	if repo == "" {
		repo = DefaultRepo
	}
	apiBase := opts.APIBaseURL
	if apiBase == "" {
		apiBase = DefaultAPIBase
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	channel := normalizeChannel(opts.Channel)
	rel, err := fetchRelease(ctx, client, apiBase, repo, "", channel)
	if err != nil {
		return Result{}, err
	}
	available := opts.Force || newer(opts.CurrentVersion, rel.TagName)
	msg := "already up to date"
	if available {
		msg = "update available"
	}
	return Result{
		Current:         opts.CurrentVersion,
		Latest:          rel.TagName,
		Channel:         channel,
		UpdateAvailable: available,
		Message:         msg,
	}, nil
}

// Update checks GitHub Releases and optionally replaces an installed binary.
func Update(ctx context.Context, opts Options) (Result, error) {
	repo := opts.Repo
	if repo == "" {
		repo = DefaultRepo
	}
	goos := opts.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := opts.GOARCH
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{Timeout: 10 * time.Minute}
	}
	channel := normalizeChannel(opts.Channel)
	rel, err := fetchRelease(ctx, opts.HTTPClient, opts.APIBaseURL, repo, opts.Version, channel)
	if err != nil {
		return Result{}, err
	}
	latest := rel.TagName
	res := Result{Current: opts.CurrentVersion, Latest: latest, Channel: channel}
	available := opts.Force || newer(opts.CurrentVersion, latest)
	res.UpdateAvailable = available
	if !available {
		res.Message = "already up to date"
		return res, nil
	}
	if opts.CheckOnly {
		res.Message = "update available"
		return res, nil
	}
	asset, err := assetName(goos, goarch)
	if err != nil {
		return res, err
	}
	if opts.InstallDir == "" {
		return res, errors.New("install directory is required")
	}
	tmpDir, err := os.MkdirTemp("", "agentnet-update-*")
	if err != nil {
		return res, err
	}
	defer os.RemoveAll(tmpDir)
	archivePath := filepath.Join(tmpDir, asset)
	sumsPath := filepath.Join(tmpDir, "SHA256SUMS")
	if err := download(ctx, opts.HTTPClient, assetURL(rel, "SHA256SUMS", repo), sumsPath); err != nil {
		return res, err
	}
	if opts.PublicKey != "" {
		pub, err := ParsePublicKey(opts.PublicKey)
		if err != nil {
			return res, err
		}
		sigPath := filepath.Join(tmpDir, "SHA256SUMS.sig")
		if err := download(ctx, opts.HTTPClient, assetURL(rel, "SHA256SUMS.sig", repo), sigPath); err != nil {
			return res, fmt.Errorf("download SHA256SUMS.sig: %w", err)
		}
		sumsData, err := os.ReadFile(sumsPath)
		if err != nil {
			return res, err
		}
		sigData, err := os.ReadFile(sigPath)
		if err != nil {
			return res, err
		}
		if err := VerifySums(pub, sumsData, sigData); err != nil {
			return res, err
		}
	}
	if err := download(ctx, opts.HTTPClient, assetURL(rel, asset, repo), archivePath); err != nil {
		return res, err
	}
	if err := verifySHA256(archivePath, sumsPath, asset); err != nil {
		return res, err
	}
	extractDir := filepath.Join(tmpDir, "extract")
	if err := extractArchive(archivePath, extractDir, asset); err != nil {
		return res, err
	}
	name := exeName(goos)
	if err := replaceInstalledFiles(extractDir, opts.InstallDir, name); err != nil {
		return res, err
	}
	res.Updated = true
	res.InstallDir = opts.InstallDir
	res.ExePath = filepath.Join(opts.InstallDir, name)
	if opts.Restart {
		if goos == runtime.GOOS {
			restarted, err := restartDaemon()
			if err != nil {
				res.Message = "updated, but daemon restart failed: " + err.Error()
			} else if restarted {
				res.Restarted = true
				res.Message = "updated and daemon restarted"
			} else {
				res.Message = "updated; restart the daemon manually"
			}
		} else {
			res.Message = "updated; restart the daemon manually"
		}
	} else {
		res.Message = "updated; restart the daemon manually"
	}
	return res, nil
}
