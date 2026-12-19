package daemon

import (
	"archive/tar"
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
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"src.solsynth.dev/solsynth/maidcafe/internal/config"
)

// Daemon self-update.
//
// The daemon polls DistributionCenter's public update endpoint for its release
// channel, downloads the platform archive, verifies its SHA-256, extracts the
// `maidcafe-daemon` binary and installs it:
//
//   - When the running executable's directory is writable, the binary is
//     replaced atomically through a temporary file in that directory and the
//     process re-execs the path, so systemd sees the same main PID.
//   - When the executable is root-owned (the standard /usr/local/bin install),
//     the new binary is staged under a daemon-writable path and the installed
//     executable becomes a small launcher that execs it. Writing that launcher
//     goes through the existing maidkit-priv `fs write` profile, and only the
//     installed executable's directory needs to be granted. From then on the
//     running binary is the staged file, whose directory the daemon owns, so
//     later updates no longer need the helper.
//
// The applied version and binary digest live in a daemon-writable state file:
// after the restart the daemon checks the digest against its own executable and
// reports the applied version even when config.toml itself is not writable.

const (
	// selfUpdateStartupDelay keeps a restart loop from hammering the
	// distribution service before the daemon has finished starting.
	selfUpdateStartupDelay = 30 * time.Second
	// selfUpdateCheckTimeout bounds one update lookup.
	selfUpdateCheckTimeout = 30 * time.Second
	// selfUpdateDownloadTimeout bounds the artifact download.
	selfUpdateDownloadTimeout = 5 * time.Minute
	// selfUpdateMaxArchiveBytes bounds the compressed archive download.
	selfUpdateMaxArchiveBytes = 256 << 20
	// selfUpdateMaxBinaryBytes bounds the extracted daemon binary.
	selfUpdateMaxBinaryBytes = 512 << 20
	// selfUpdateMaxJSONBytes bounds the update response body.
	selfUpdateMaxJSONBytes = 4 << 20
	// selfUpdateMaxStateBytes bounds the persisted state file.
	selfUpdateMaxStateBytes = 64 << 10
)

// ErrSelfUpdateRestart is returned if the restart hook returns instead of
// replacing the process (tests use a stub hook).
var ErrSelfUpdateRestart = errors.New("self-update restart requested")

type selfUpdateArtifact struct {
	Platform      string `json:"platform"`
	Architecture  string `json:"architecture"`
	FileName      string `json:"file_name"`
	MimeType      string `json:"mime_type"`
	DownloadURL   string `json:"download_url"`
	Size          int64  `json:"size"`
	SHA256        string `json:"sha256"`
	Expired       bool   `json:"expired"`
	DownloadCount int64  `json:"download_count"`
}

type selfUpdateRelease struct {
	Version      string               `json:"version"`
	Title        string               `json:"title"`
	ReleaseNotes string               `json:"release_notes"`
	ForceUpdate  bool                 `json:"force_update"`
	Artifacts    []selfUpdateArtifact `json:"artifacts"`
}

type selfUpdateResponse struct {
	UpdateAvailable bool               `json:"update_available"`
	CurrentVersion  string             `json:"current_version"`
	Release         *selfUpdateRelease `json:"release"`
}

// selfUpdateState is persisted beside the daemon's other state. SHA256 names
// the binary the state describes, so a manual reinstall (a different binary at
// the same path) does not inherit a stale version.
type selfUpdateState struct {
	Version     string    `json:"version"`
	SHA256      string    `json:"sha256"`
	BinaryPath  string    `json:"binary_path,omitempty"`
	InstalledAt time.Time `json:"installed_at"`
}

// selfUpdateStatus is the shape served by GET /api/v1/self-update.
type selfUpdateStatus struct {
	Enabled         bool       `json:"enabled"`
	CurrentVersion  string     `json:"current_version"`
	Channel         string     `json:"channel"`
	IntervalSeconds int64      `json:"interval_seconds"`
	DistributionAPI string     `json:"distribution_api"`
	ProductID       string     `json:"product_id"`
	LastCheckedAt   *time.Time `json:"last_checked_at,omitempty"`
	LatestVersion   string     `json:"latest_version,omitempty"`
	UpdateAvailable bool       `json:"update_available"`
	RestartPending  bool       `json:"restart_pending"`
	LastError       string     `json:"last_error,omitempty"`
}

type selfUpdater struct {
	app *App

	// restartCh receives one signal after a new binary is installed and the
	// config version has been recorded. App.Run shuts down and execs it.
	restartCh chan struct{}

	// Test seams. Production defaults are os.Executable, runtime.GOOS/GOARCH
	// and the platform execSelf.
	exec         func(string) error
	executable   func() (string, error)
	goos         string
	goarch       string
	startupDelay time.Duration
	now          func() time.Time
	client       *http.Client

	runMu sync.Mutex
	mu    sync.Mutex

	lastCheckedAt  time.Time
	latestVersion  string
	lastError      string
	appliedVersion string
	restartPath    string
	restartPending bool
}

func newSelfUpdater(app *App) *selfUpdater {
	return &selfUpdater{
		app:          app,
		restartCh:    make(chan struct{}, 1),
		exec:         execSelf,
		executable:   os.Executable,
		goos:         runtime.GOOS,
		goarch:       runtime.GOARCH,
		startupDelay: selfUpdateStartupDelay,
		now:          time.Now,
		client: &http.Client{
			Timeout:       selfUpdateDownloadTimeout,
			CheckRedirect: checkSelfUpdateRedirect,
		},
	}
}

// resolveSelfUpdateStateFile returns the configured state file or derives the
// default beside the daemon's metrics history directory.
func resolveSelfUpdateStateFile(autoUpdate config.AutoUpdateConfig, metricsHistoryPath string) string {
	if p := strings.TrimSpace(autoUpdate.StateFile); p != "" {
		return p
	}
	history := strings.TrimSpace(metricsHistoryPath)
	if history != "" {
		base := filepath.Clean(strings.TrimSuffix(history, ".jsonl"))
		if dir := filepath.Dir(base); dir != "." && dir != string(filepath.Separator) && dir != "" {
			return filepath.Join(dir, "self-update.json")
		}
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".maidcafe", "self-update.json")
	}
	return ""
}

// resolveSelfUpdateBinaryPath returns the configured staging binary or
// derives <home>/bin/maidcafe-daemon for a root-owned installation.
func resolveSelfUpdateBinaryPath(cfg config.AutoUpdateConfig) (string, error) {
	if p := strings.TrimSpace(cfg.BinaryPath); p != "" {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", fmt.Errorf("daemon.autoUpdate.binaryPath is empty and the daemon account has no home directory")
	}
	name := "maidcafe-daemon"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(home, "bin", name), nil
}

// resolveAppliedVersion reports the version recorded for the currently
// running executable. A state file whose digest does not match the running
// binary (for example after an operator reinstalled it) is ignored.
func resolveAppliedVersion(daemonCfg config.DaemonConfig) (string, bool) {
	stateFile := resolveSelfUpdateStateFile(daemonCfg.AutoUpdate, daemonCfg.MetricsHistoryPath)
	if stateFile == "" {
		return "", false
	}
	state, ok := readSelfUpdateState(stateFile)
	if !ok || !validReleaseVersion(state.Version) {
		return "", false
	}
	exe, err := os.Executable()
	if err != nil {
		return "", false
	}
	sum, err := fileSHA256(exe)
	if err != nil {
		return "", false
	}
	if !strings.EqualFold(sum, state.SHA256) {
		return "", false
	}
	return state.Version, true
}

func readSelfUpdateState(path string) (selfUpdateState, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > selfUpdateMaxStateBytes {
		return selfUpdateState{}, false
	}
	file, err := os.Open(path)
	if err != nil {
		return selfUpdateState{}, false
	}
	defer file.Close()
	var state selfUpdateState
	if err := json.NewDecoder(io.LimitReader(file, selfUpdateMaxStateBytes)).Decode(&state); err != nil {
		return selfUpdateState{}, false
	}
	if len(state.SHA256) != sha256.Size*2 {
		return selfUpdateState{}, false
	}
	if _, err := hex.DecodeString(state.SHA256); err != nil {
		return selfUpdateState{}, false
	}
	return state, true
}

func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hasher := sha256.New()
	if _, err := io.Copy(hasher, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func prepareSelfUpdateState(stateFile string, state selfUpdateState) (string, error) {
	dir := filepath.Dir(stateFile)
	if dir == "." || dir == "" {
		return "", fmt.Errorf("state file %q has no directory", stateFile)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create state directory: %w", err)
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return "", err
	}
	data = append(data, '\n')
	file, err := os.CreateTemp(dir, ".self-update-*.tmp")
	if err != nil {
		return "", fmt.Errorf("state file directory %s is not writable: %w", dir, err)
	}
	name := file.Name()
	if _, err := file.Write(data); err != nil {
		file.Close()
		os.Remove(name)
		return "", err
	}
	if err := file.Chmod(0o644); err != nil {
		file.Close()
		os.Remove(name)
		return "", err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		os.Remove(name)
		return "", err
	}
	if err := file.Close(); err != nil {
		os.Remove(name)
		return "", err
	}
	return name, nil
}

// validReleaseVersion mirrors DistributionCenter's opaque version grammar.
func validReleaseVersion(version string) bool {
	if version == "" || version != strings.TrimSpace(version) || len(version) > 128 {
		return false
	}
	for i, r := range version {
		valid := r >= 'a' && r <= 'z' ||
			r >= 'A' && r <= 'Z' ||
			r >= '0' && r <= '9' ||
			r == '-' || r == '_' || r == '.' || r == '+'
		if !valid {
			return false
		}
		if (i == 0 || i == len(version)-1) && (r == '-' || r == '_' || r == '.' || r == '+') {
			return false
		}
	}
	return true
}

func validSelfUpdateSHA256(raw string) bool {
	value := strings.TrimSpace(raw)
	if len(value) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// validateSelfUpdateURL requires HTTPS, except for HTTP to a loopback host so
// tests and local development distributions work without TLS.
func validateSelfUpdateURL(raw string) error {
	value := strings.TrimSpace(raw)
	u, err := url.Parse(value)
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid URL %q", value)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		host := strings.ToLower(u.Hostname())
		if host == "127.0.0.1" || host == "localhost" || host == "::1" {
			return nil
		}
	}
	return fmt.Errorf("must be HTTPS, or HTTP to localhost")
}

func checkSelfUpdateRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return fmt.Errorf("too many redirects")
	}
	return validateSelfUpdateURL(req.URL.String())
}

func selfUpdateDaemonBinaryName(goos string) string {
	if strings.EqualFold(goos, "windows") {
		return "maidcafe-daemon.exe"
	}
	return "maidcafe-daemon"
}

// buildSelfUpdateURL renders the public update query:
// GET /products/{product_id}/update?current_version=&channel=&os=&architecture=
func buildSelfUpdateURL(baseURL, productID, currentVersion, channel, goos, goarch, installationID string) (string, error) {
	base, err := url.Parse(strings.TrimRight(strings.TrimSpace(baseURL), "/"))
	if err != nil || base.Host == "" {
		return "", fmt.Errorf("invalid distribution API URL %q", baseURL)
	}
	base.Path = strings.TrimRight(base.Path, "/") + "/products/" + url.PathEscape(strings.TrimSpace(productID)) + "/update"
	query := base.Query()
	query.Set("current_version", currentVersion)
	query.Set("channel", channel)
	query.Set("os", goos)
	query.Set("architecture", goarch)
	if id := strings.TrimSpace(installationID); id != "" {
		query.Set("installation_id", id)
	}
	base.RawQuery = query.Encode()
	return base.String(), nil
}

func (u *selfUpdater) distributionBaseAndProduct(cfg config.AutoUpdateConfig) (string, string) {
	baseURL := strings.TrimSpace(cfg.DistributionAPI)
	if baseURL == "" {
		baseURL = config.AutoUpdateDefaultDistributionAPI
	}
	productID := strings.TrimSpace(cfg.ProductID)
	if productID == "" {
		productID = config.AutoUpdateDefaultProductID
	}
	return baseURL, productID
}

func (u *selfUpdater) getJSON(ctx context.Context, endpoint, userAgent string, dst any) error {
	if err := validateSelfUpdateURL(endpoint); err != nil {
		return fmt.Errorf("distribution API %w", err)
	}
	requestCtx, cancel := context.WithTimeout(ctx, selfUpdateCheckTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if userAgent != "" {
		req.Header.Set("User-Agent", "maidcafe-daemon/"+userAgent)
	} else {
		req.Header.Set("User-Agent", "maidcafe-daemon")
	}
	resp, err := u.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, selfUpdateMaxJSONBytes+1))
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	if len(body) > selfUpdateMaxJSONBytes {
		return fmt.Errorf("response is too large")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail := strings.TrimSpace(string(body))
		if len(detail) > 512 {
			detail = detail[:512]
		}
		if detail != "" {
			return fmt.Errorf("distribution returned %s: %s", resp.Status, detail)
		}
		return fmt.Errorf("distribution returned %s", resp.Status)
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

func (u *selfUpdater) fetchUpdate(ctx context.Context, cfg config.AutoUpdateConfig, currentVersion, channel string) (*selfUpdateResponse, error) {
	baseURL, productID := u.distributionBaseAndProduct(cfg)
	installationID := ""
	if u.app != nil {
		installationID = u.app.cfg.HostID
	}
	endpoint, err := buildSelfUpdateURL(baseURL, productID, currentVersion, channel, u.goos, u.goarch, installationID)
	if err != nil {
		return nil, err
	}
	var out selfUpdateResponse
	if err := u.getJSON(ctx, endpoint, currentVersion, &out); err != nil {
		return nil, fmt.Errorf("check for updates: %w", err)
	}
	return &out, nil
}

// fetchLatestRelease asks the public release listing for the newest published
// build on [channel]. It backs the fallback for opaque rolling build ids:
// DistributionCenter orders commit build ids lexicographically, so a newer
// commit with a smaller id is not reported by the update endpoint; the listing
// is ordered by creation time instead.
func (u *selfUpdater) fetchLatestRelease(ctx context.Context, cfg config.AutoUpdateConfig, channel string) (*selfUpdateRelease, error) {
	baseURL, productID := u.distributionBaseAndProduct(cfg)
	base, err := url.Parse(strings.TrimRight(baseURL, "/"))
	if err != nil || base.Host == "" {
		return nil, fmt.Errorf("invalid distribution API URL %q", baseURL)
	}
	base.Path = strings.TrimRight(base.Path, "/") + "/products/" + url.PathEscape(productID) + "/releases"
	query := base.Query()
	query.Set("channel", channel)
	query.Set("platform", u.goos)
	query.Set("architecture", u.goarch)
	query.Set("limit", "1")
	query.Set("offset", "0")
	base.RawQuery = query.Encode()
	var out struct {
		Data []selfUpdateRelease `json:"data"`
	}
	if err := u.getJSON(ctx, base.String(), "", &out); err != nil {
		return nil, fmt.Errorf("list releases: %w", err)
	}
	if len(out.Data) == 0 {
		return nil, nil
	}
	return &out.Data[0], nil
}

func pickSelfUpdateArtifact(release *selfUpdateRelease, goos, goarch string) (*selfUpdateArtifact, error) {
	if release == nil {
		return nil, fmt.Errorf("update response has no release")
	}
	for i := range release.Artifacts {
		artifact := &release.Artifacts[i]
		if artifact.Expired {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(artifact.Platform), goos) ||
			!strings.EqualFold(strings.TrimSpace(artifact.Architecture), goarch) {
			continue
		}
		return artifact, nil
	}
	return nil, fmt.Errorf("release %s has no %s/%s artifact", release.Version, goos, goarch)
}

// downloadSelfUpdateArtifact downloads [artifact] to [dest] while verifying
// its declared size and SHA-256.
func downloadSelfUpdateArtifact(ctx context.Context, client *http.Client, artifact *selfUpdateArtifact, dest string) error {
	if err := validateSelfUpdateURL(artifact.DownloadURL); err != nil {
		return fmt.Errorf("artifact download_url %w", err)
	}
	if !validSelfUpdateSHA256(artifact.SHA256) {
		return fmt.Errorf("artifact has no valid sha256; refusing an unverified binary")
	}
	if artifact.Size < 0 || artifact.Size > selfUpdateMaxArchiveBytes {
		return fmt.Errorf("artifact size %d is out of range", artifact.Size)
	}
	downloadCtx, cancel := context.WithTimeout(ctx, selfUpdateDownloadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(downloadCtx, http.MethodGet, artifact.DownloadURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "maidcafe-daemon")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("download artifact: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("download artifact: server returned %s", resp.Status)
	}
	file, err := os.Create(dest)
	if err != nil {
		return fmt.Errorf("create artifact file: %w", err)
	}
	limit := int64(selfUpdateMaxArchiveBytes)
	if artifact.Size > 0 {
		limit = artifact.Size
	}
	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(file, hasher), io.LimitReader(resp.Body, limit+1))
	closeErr := file.Close()
	if copyErr != nil {
		return fmt.Errorf("download artifact: %w", copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("write artifact: %w", closeErr)
	}
	if written > limit {
		return fmt.Errorf("artifact is larger than the declared size")
	}
	if artifact.Size > 0 && written != artifact.Size {
		return fmt.Errorf("artifact size %d does not match declared %d", written, artifact.Size)
	}
	sum := hex.EncodeToString(hasher.Sum(nil))
	if !strings.EqualFold(sum, strings.TrimSpace(artifact.SHA256)) {
		return fmt.Errorf("artifact sha256 %s does not match declared %s", sum, artifact.SHA256)
	}
	return nil
}

// extractSelfUpdateBinary extracts the daemon binary from the gzip tar archive
// into a 0755 temporary file inside destDir, returning its path, size and
// SHA-256. The caller renames or removes the returned file.
func extractSelfUpdateBinary(archivePath, destDir, binaryName string) (string, int64, string, error) {
	archive, err := os.Open(archivePath)
	if err != nil {
		return "", 0, "", fmt.Errorf("open archive: %w", err)
	}
	defer archive.Close()
	gz, err := gzip.NewReader(archive)
	if err != nil {
		return "", 0, "", fmt.Errorf("open archive gzip stream: %w", err)
	}
	defer gz.Close()
	// Bound the decompressed stream too, so a small gzip bomb cannot make the
	// tar walk read gigabytes while skipping unrelated entries.
	decompressed := io.LimitReader(gz, selfUpdateMaxArchiveBytes+selfUpdateMaxBinaryBytes+1)
	reader := tar.NewReader(decompressed)
	entries := 0
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", 0, "", fmt.Errorf("read archive: %w", err)
		}
		entries++
		if entries > 10000 {
			return "", 0, "", fmt.Errorf("archive has too many entries")
		}
		if header.Typeflag != tar.TypeReg && header.Typeflag != tar.TypeRegA {
			continue
		}
		name := path.Base(strings.TrimSuffix(header.Name, "/"))
		if name != binaryName {
			continue
		}
		if header.Size < 0 || header.Size > selfUpdateMaxBinaryBytes {
			return "", 0, "", fmt.Errorf("archive binary %s has invalid size %d", binaryName, header.Size)
		}
		temp, err := os.CreateTemp(destDir, ".maidcafe-daemon-*")
		if err != nil {
			return "", 0, "", fmt.Errorf("create staged binary in %s: %w", destDir, err)
		}
		tempName := temp.Name()
		cleanup := func() {
			temp.Close()
			os.Remove(tempName)
		}
		hasher := sha256.New()
		written, copyErr := io.Copy(io.MultiWriter(temp, hasher), io.LimitReader(reader, selfUpdateMaxBinaryBytes+1))
		if copyErr != nil {
			cleanup()
			return "", 0, "", fmt.Errorf("extract %s: %w", binaryName, copyErr)
		}
		if written != header.Size {
			cleanup()
			return "", 0, "", fmt.Errorf("extract %s: wrote %d bytes, expected %d", binaryName, written, header.Size)
		}
		if err := temp.Chmod(0o755); err != nil {
			cleanup()
			return "", 0, "", fmt.Errorf("chmod staged binary: %w", err)
		}
		if err := temp.Sync(); err != nil {
			cleanup()
			return "", 0, "", fmt.Errorf("sync staged binary: %w", err)
		}
		if err := temp.Close(); err != nil {
			os.Remove(tempName)
			return "", 0, "", fmt.Errorf("close staged binary: %w", err)
		}
		return tempName, written, hex.EncodeToString(hasher.Sum(nil)), nil
	}
	return "", 0, "", fmt.Errorf("archive does not contain %s", binaryName)
}

func selfUpdateDirWritable(dir string) bool {
	probe, err := os.CreateTemp(dir, ".maidcafe-write-probe-*")
	if err != nil {
		return false
	}
	name := probe.Name()
	_ = probe.Close()
	_ = os.Remove(name)
	return true
}

func selfUpdateLauncherScript(binaryPath string) string {
	return "#!/bin/sh\n" +
		"# Managed by MaidCafe self-update: exec the staged daemon binary.\n" +
		"exec " + shellSingleQuote(binaryPath) + " \"$@\"\n"
}

func shellSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func (u *selfUpdater) installLauncher(ctx context.Context, profile, execPath string, script []byte) error {
	if u.app == nil || u.app.priv == nil {
		return fmt.Errorf("cannot replace root-owned %s: no privileged helper is available (install maidkit-priv and its sudoers rule, or install the daemon in a writable directory)", execPath)
	}
	_, _, actionErr := u.app.priv.run(ctx, u.app.helperPath(), "write", profile, filepath.Base(execPath), "0755", script)
	if actionErr != nil {
		return fmt.Errorf("install launcher %s through maidkit-priv profile %q (grant the directory containing %s in /etc/maidkit/priv.toml): %s", execPath, profile, execPath, actionErr.message)
	}
	return nil
}

// checkAndUpdate performs one update check and, when a newer release exists,
// downloads, verifies and installs it before signalling App.Run to restart.
func (u *selfUpdater) checkAndUpdate(ctx context.Context, cfg config.AutoUpdateConfig, currentVersion string) error {
	if u == nil {
		return nil
	}
	u.runMu.Lock()
	defer u.runMu.Unlock()

	u.mu.Lock()
	if u.restartPending {
		u.mu.Unlock()
		return nil
	}
	u.mu.Unlock()

	if !cfg.Enabled {
		return nil
	}
	now := u.now()
	current := strings.TrimSpace(currentVersion)
	compareVersion := current
	if compareVersion == "" {
		compareVersion = "0.0.0"
	}
	channel := cfg.ResolveChannel(current)
	u.mu.Lock()
	u.lastCheckedAt = now
	u.lastError = ""
	u.latestVersion = ""
	u.mu.Unlock()

	fail := func(err error) error {
		u.mu.Lock()
		u.lastError = err.Error()
		u.mu.Unlock()
		return err
	}
	if strings.EqualFold(u.goos, "windows") {
		return fail(fmt.Errorf("automatic daemon updates are not supported on Windows"))
	}

	response, err := u.fetchUpdate(ctx, cfg, compareVersion, channel)
	if err != nil {
		return fail(err)
	}
	release := response.Release
	if !response.UpdateAvailable || release == nil {
		// Rolling build ids are commit hashes, not ordered versions; a newer
		// commit can sort lower than the running one. Fall back to the
		// creation-ordered release listing for those builds.
		if !config.IsRollingVersion(compareVersion) {
			return nil
		}
		latest, listErr := u.fetchLatestRelease(ctx, cfg, channel)
		if listErr != nil {
			return fail(listErr)
		}
		if latest == nil || strings.TrimSpace(latest.Version) == compareVersion {
			return nil
		}
		release = latest
	}
	version := strings.TrimSpace(release.Version)
	if !validReleaseVersion(version) {
		return fail(fmt.Errorf("release version %q is invalid", version))
	}
	u.mu.Lock()
	u.latestVersion = version
	u.mu.Unlock()
	if version == current || version == compareVersion {
		return nil
	}
	artifact, err := pickSelfUpdateArtifact(release, u.goos, u.goarch)
	if err != nil {
		return fail(err)
	}
	if artifact.Size > 0 && artifact.Size > selfUpdateMaxArchiveBytes {
		return fail(fmt.Errorf("artifact size %d is too large", artifact.Size))
	}
	if !validSelfUpdateSHA256(artifact.SHA256) {
		return fail(fmt.Errorf("release %s artifact for %s/%s has no valid sha256", version, u.goos, u.goarch))
	}

	execPath, err := u.executable()
	if err != nil {
		return fail(fmt.Errorf("resolve executable path: %w", err))
	}
	if resolved, resolveErr := filepath.EvalSymlinks(execPath); resolveErr == nil {
		execPath = resolved
	}
	if !filepath.IsAbs(execPath) {
		abs, absErr := filepath.Abs(execPath)
		if absErr != nil {
			return fail(fmt.Errorf("resolve executable path: %w", absErr))
		}
		execPath = abs
	}

	workDir, err := os.MkdirTemp("", "maidcafe-update-*")
	if err != nil {
		return fail(fmt.Errorf("create update workspace: %w", err))
	}
	defer os.RemoveAll(workDir)
	archivePath := filepath.Join(workDir, "artifact.tar.gz")

	u.app.logger.Info("self-update found a new release", "current", compareVersion, "available", version, "channel", channel)
	if err := downloadSelfUpdateArtifact(ctx, u.client, artifact, archivePath); err != nil {
		return fail(err)
	}

	direct := selfUpdateDirWritable(filepath.Dir(execPath))
	targetPath := execPath
	needLauncher := false
	if !direct {
		staged, err := resolveSelfUpdateBinaryPath(cfg)
		if err != nil {
			return fail(err)
		}
		if staged == execPath {
			return fail(fmt.Errorf("daemon.autoUpdate.binaryPath %s is the installed executable, which is not writable", staged))
		}
		targetDir := filepath.Dir(staged)
		if err := os.MkdirAll(targetDir, 0o755); err != nil {
			return fail(fmt.Errorf("create staging directory %s: %w", targetDir, err))
		}
		if !selfUpdateDirWritable(targetDir) {
			return fail(fmt.Errorf("staging directory %s is not writable by the daemon account", targetDir))
		}
		targetPath = staged
		needLauncher = true
	}
	targetDir := filepath.Dir(targetPath)

	newBinary, binarySize, binarySum, err := extractSelfUpdateBinary(archivePath, targetDir, selfUpdateDaemonBinaryName(u.goos))
	if err != nil {
		return fail(err)
	}
	renamed := false
	defer func() {
		if !renamed {
			os.Remove(newBinary)
		}
	}()

	stateFile := resolveSelfUpdateStateFile(cfg, u.app.cfg.MetricsHistoryPath)
	if stateFile == "" {
		return fail(fmt.Errorf("no self-update state file is available"))
	}
	stateTemp, err := prepareSelfUpdateState(stateFile, selfUpdateState{
		Version:     version,
		SHA256:      binarySum,
		BinaryPath:  targetPath,
		InstalledAt: now.UTC(),
	})
	if err != nil {
		return fail(err)
	}
	stateCommitted := false
	defer func() {
		if !stateCommitted {
			os.Remove(stateTemp)
		}
	}()

	if err := os.Rename(newBinary, targetPath); err != nil {
		return fail(fmt.Errorf("install binary at %s: %w", targetPath, err))
	}
	renamed = true
	if err := os.Rename(stateTemp, stateFile); err != nil {
		return fail(fmt.Errorf("write self-update state at %s: %w", stateFile, err))
	}
	stateCommitted = true

	if needLauncher {
		script := []byte(selfUpdateLauncherScript(targetPath))
		if err := u.installLauncher(ctx, cfg.ResolvedProfile(), execPath, script); err != nil {
			return fail(err)
		}
	}

	// Best-effort config version update: installations with a writable config
	// directory see the new version in config.toml too; the state file remains
	// authoritative for the running binary.
	if u.app.configPath != "" {
		if err := updateConfigVersion(u.app.configPath, version); err != nil {
			u.app.logger.Info("self-update left config version unchanged; the state file tracks the installed build", "error", err)
		}
	}

	u.mu.Lock()
	u.appliedVersion = version
	u.restartPath = execPath
	u.restartPending = true
	u.mu.Unlock()
	u.app.logger.Info("self-update installed; restarting daemon",
		"version", version, "binary", targetPath, "size", binarySize, "launcher", needLauncher)
	select {
	case u.restartCh <- struct{}{}:
	default:
	}
	return nil
}

func updateConfigVersion(path, version string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	patched := patchDaemonSection(string(raw), map[string]string{"version": tomlString(version)})
	if patched == string(raw) {
		return nil
	}
	return writeFileAtomic(path, []byte(patched))
}

// restartExecPath returns the executable path to re-exec after an update.
// With the launcher layout this is the installed path, whose script execs the
// staged binary; with a writable install it is the replaced binary itself.
func (u *selfUpdater) restartExecPath() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.restartPath
}

func (u *selfUpdater) currentStatus(rt *reloadableConfig) selfUpdateStatus {
	if rt == nil {
		rt = newReloadableConfig(config.DaemonConfig{})
	}
	cfg := rt.autoUpdate
	baseURL := strings.TrimSpace(cfg.DistributionAPI)
	if baseURL == "" {
		baseURL = config.AutoUpdateDefaultDistributionAPI
	}
	productID := strings.TrimSpace(cfg.ProductID)
	if productID == "" {
		productID = config.AutoUpdateDefaultProductID
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	status := selfUpdateStatus{
		Enabled:         cfg.Enabled,
		CurrentVersion:  rt.version,
		Channel:         cfg.ResolveChannel(rt.version),
		IntervalSeconds: int64((cfg.Interval / time.Second)),
		DistributionAPI: baseURL,
		ProductID:       productID,
		LatestVersion:   u.latestVersion,
		UpdateAvailable: u.latestVersion != "" && u.latestVersion != rt.version,
		RestartPending:  u.restartPending,
		LastError:       u.lastError,
	}
	if !u.lastCheckedAt.IsZero() {
		checked := u.lastCheckedAt.UTC()
		status.LastCheckedAt = &checked
	}
	return status
}

func (a *App) handleSelfUpdateStatus(c *gin.Context) {
	if a.selfUpdate == nil {
		c.JSON(http.StatusOK, gin.H{"enabled": false})
		return
	}
	c.JSON(http.StatusOK, a.selfUpdate.currentStatus(a.rt.Load()))
}

// startSelfUpdater runs the background self-update loop in the http transport.
// It reads the reloadable config each tick, so enabling/disabling or changing
// the interval/channel applies without a restart.
func (a *App) startSelfUpdater(ctx context.Context) {
	if a.selfUpdate == nil {
		return
	}
	delay := a.selfUpdate.startupDelay
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		next := time.Now().Add(delay)
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				rt := a.rt.Load()
				if rt == nil {
					continue
				}
				cfg := rt.autoUpdate
				if !cfg.Enabled {
					next = now.Add(delay)
					continue
				}
				if now.Before(next) {
					continue
				}
				interval := cfg.Interval
				if interval <= 0 {
					interval = config.AutoUpdateDefaultInterval
				}
				next = now.Add(interval)
				if err := a.selfUpdate.checkAndUpdate(ctx, cfg, rt.version); err != nil {
					if ctx.Err() != nil {
						return
					}
					a.logger.Warn("self-update failed", "error", err)
				}
			}
		}
	}()
}
