package daemon

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"src.solsynth.dev/solsynth/maidcafe/internal/config"
)

func selfUpdateTestArchive(t *testing.T, binary []byte) ([]byte, string) {
	t.Helper()
	var buffer bytes.Buffer
	gz := gzip.NewWriter(&buffer)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "maidcafe-daemon", Mode: 0o755, Size: int64(len(binary)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(binary); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(binary)
	return buffer.Bytes(), hex.EncodeToString(sum[:])
}

func selfUpdateTestConfig(t *testing.T, apiURL, productID string) config.DaemonConfig {
	t.Helper()
	dir := t.TempDir()
	return config.DaemonConfig{
		ID:                 "self-update-host",
		Version:            "1.0.0",
		Transport:          "http",
		Listen:             "127.0.0.1:0",
		MetricsSecret:      "metrics-secret",
		MetricsInterval:    time.Hour,
		StreamInterval:     time.Second,
		Runtimes:           []string{"java"},
		ProcessesLimit:     50,
		RequestTimeout:     time.Second,
		ScriptTimeout:      time.Second,
		MaxBodyBytes:       1024,
		MaxConcurrentRuns:  1,
		MetricsHistoryPath: filepath.Join(dir, "metrics"),
		AutoUpdate: config.AutoUpdateConfig{
			Enabled:         true,
			Channel:         "stable",
			Interval:        time.Hour,
			DistributionAPI: apiURL,
			ProductID:       productID,
			Profile:         config.AutoUpdateDefaultProfile,
			BinaryPath:      filepath.Join(dir, "stage", "maidcafe-daemon"),
			StateFile:       filepath.Join(dir, "self-update.json"),
		},
	}
}

func TestSelfUpdateInstallsDirectAndSignalsRestart(t *testing.T) {
	newBinary := []byte("#!/bin/sh\necho new-build\n")
	archive, binarySum := selfUpdateTestArchive(t, newBinary)
	archiveSum := sha256.Sum256(archive)
	var gotQuery url.Values
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/products/self-update-product/update":
			gotQuery = r.URL.Query()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"update_available": true,
				"current_version":  "1.0.0",
				"release": map[string]any{
					"version": "1.0.1",
					"artifacts": []map[string]any{{
						"platform":     "linux",
						"architecture": "amd64",
						"file_name":    "maidcafe-daemon-linux-amd64.tar.gz",
						"download_url": server.URL + "/download",
						"size":         len(archive),
						"sha256":       hex.EncodeToString(archiveSum[:]),
					}},
				},
			})
		case "/download":
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg := selfUpdateTestConfig(t, server.URL+"/api", "self-update-product")
	execDir := t.TempDir()
	execPath := filepath.Join(execDir, "maidcafe-daemon")
	if err := os.WriteFile(execPath, []byte("old-build"), 0o755); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(configPath, []byte("[daemon]\nversion = \"1.0.0\"\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	app, err := NewApp(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	app.SetConfigPath(configPath)
	app.selfUpdate.executable = func() (string, error) { return execPath, nil }
	app.selfUpdate.goos = "linux"
	app.selfUpdate.goarch = "amd64"
	execCalls := 0
	var execTarget string
	app.selfUpdate.exec = func(path string) error {
		execCalls++
		execTarget = path
		return nil
	}

	if err := app.selfUpdate.checkAndUpdate(context.Background(), cfg.AutoUpdate, "1.0.0"); err != nil {
		t.Fatal(err)
	}
	if gotQuery.Get("current_version") != "1.0.0" || gotQuery.Get("channel") != "stable" ||
		gotQuery.Get("os") != "linux" || gotQuery.Get("architecture") != "amd64" {
		t.Fatalf("update query = %#v", gotQuery)
	}
	installed, err := os.ReadFile(execPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(installed) != string(newBinary) {
		t.Fatalf("installed binary = %q, want %q", installed, newBinary)
	}
	info, err := os.Stat(execPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("installed mode = %o, want 0755", info.Mode().Perm())
	}
	state, ok := readSelfUpdateState(cfg.AutoUpdate.StateFile)
	if !ok || state.Version != "1.0.1" || state.SHA256 != binarySum {
		t.Fatalf("state = %#v (ok=%v)", state, ok)
	}
	configRaw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(configRaw), `version = "1.0.1"`) {
		t.Fatalf("config version not updated:\n%s", configRaw)
	}
	if len(app.selfUpdate.restartCh) != 1 {
		t.Fatal("no restart signal after install")
	}
	status := app.selfUpdate.currentStatus(app.rt.Load())
	if status.LatestVersion != "1.0.1" || !status.RestartPending || !status.UpdateAvailable {
		t.Fatalf("status = %#v", status)
	}
	if status.LastCheckedAt == nil || status.LastError != "" {
		t.Fatalf("status timing/error = %#v", status)
	}

	// App.Run consumes the restart signal, shuts down and invokes the exec hook.
	err = app.Run(context.Background())
	if !errors.Is(err, ErrSelfUpdateRestart) {
		t.Fatalf("App.Run = %v, want ErrSelfUpdateRestart", err)
	}
	if execCalls != 1 || execTarget != execPath {
		t.Fatalf("exec calls = %d target %q, want %q", execCalls, execTarget, execPath)
	}
	if status := app.selfUpdate.currentStatus(app.rt.Load()); !status.RestartPending {
		t.Fatalf("status after restart = %#v", status)
	}
}

func TestSelfUpdateBackgroundLoopChecksAndRestarts(t *testing.T) {
	newBinary := []byte("background-new-build")
	archive, _ := selfUpdateTestArchive(t, newBinary)
	archiveSum := sha256.Sum256(archive)
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/products/self-update-product/update":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"update_available": true,
				"release": map[string]any{
					"version": "1.0.1",
					"artifacts": []map[string]any{{
						"platform":     "linux",
						"architecture": "amd64",
						"download_url": server.URL + "/download",
						"size":         len(archive),
						"sha256":       hex.EncodeToString(archiveSum[:]),
					}},
				},
			})
		case "/download":
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg := selfUpdateTestConfig(t, server.URL+"/api", "self-update-product")
	cfg.AutoUpdate.Interval = 50 * time.Millisecond
	execDir := t.TempDir()
	execPath := filepath.Join(execDir, "maidcafe-daemon")
	if err := os.WriteFile(execPath, []byte("old-build"), 0o755); err != nil {
		t.Fatal(err)
	}
	app, err := NewApp(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	app.selfUpdate.executable = func() (string, error) { return execPath, nil }
	app.selfUpdate.goos = "linux"
	app.selfUpdate.goarch = "amd64"
	app.selfUpdate.startupDelay = 0
	executed := make(chan string, 1)
	app.selfUpdate.exec = func(path string) error {
		executed <- path
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	runErr := make(chan error, 1)
	go func() { runErr <- app.Run(ctx) }()
	select {
	case err := <-runErr:
		if !errors.Is(err, ErrSelfUpdateRestart) {
			t.Fatalf("App.Run = %v, want ErrSelfUpdateRestart", err)
		}
	case <-ctx.Done():
		t.Fatal("background self-update did not restart the daemon")
	}
	select {
	case got := <-executed:
		if got != execPath {
			t.Fatalf("exec path = %q, want %q", got, execPath)
		}
	default:
		t.Fatal("background self-update did not execute the replaced binary")
	}
	installed, err := os.ReadFile(execPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(installed) != string(newBinary) {
		t.Fatalf("installed binary = %q, want %q", installed, newBinary)
	}
}

func TestSelfUpdateRollingFallbackUsesReleaseListing(t *testing.T) {
	newBinary := []byte("rolling-new-build")
	archive, _ := selfUpdateTestArchive(t, newBinary)
	archiveSum := sha256.Sum256(archive)
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/products/self-update-product/update":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"update_available": false,
				"current_version":  "ffffff",
				"release":          nil,
			})
		case "/api/products/self-update-product/releases":
			if r.URL.Query().Get("channel") != "rolling" || r.URL.Query().Get("platform") != "linux" ||
				r.URL.Query().Get("architecture") != "amd64" || r.URL.Query().Get("limit") != "1" {
				http.Error(w, "bad query", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{
				"version": "aaaaaa",
				"artifacts": []map[string]any{{
					"platform":     "linux",
					"architecture": "amd64",
					"download_url": server.URL + "/download",
					"size":         len(archive),
					"sha256":       hex.EncodeToString(archiveSum[:]),
				}},
			}}})
		case "/download":
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cfg := selfUpdateTestConfig(t, server.URL+"/api", "self-update-product")
	cfg.Version = "ffffff"
	cfg.AutoUpdate.Channel = ""
	execDir := t.TempDir()
	execPath := filepath.Join(execDir, "maidcafe-daemon")
	if err := os.WriteFile(execPath, []byte("old-rolling-build"), 0o755); err != nil {
		t.Fatal(err)
	}
	app, err := NewApp(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	app.selfUpdate.executable = func() (string, error) { return execPath, nil }
	app.selfUpdate.goos = "linux"
	app.selfUpdate.goarch = "amd64"
	app.selfUpdate.exec = func(string) error { return nil }
	if err := app.selfUpdate.checkAndUpdate(context.Background(), cfg.AutoUpdate, "ffffff"); err != nil {
		t.Fatal(err)
	}
	installed, err := os.ReadFile(execPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(installed) != string(newBinary) {
		t.Fatalf("installed binary = %q, want %q", installed, newBinary)
	}
	state, ok := readSelfUpdateState(cfg.AutoUpdate.StateFile)
	if !ok || state.Version != "aaaaaa" {
		t.Fatalf("state = %#v (ok=%v), want version aaaaaa", state, ok)
	}
}

func TestSelfUpdateRejectsChecksumMismatch(t *testing.T) {
	newBinary := []byte("new-build")
	archive, _ := selfUpdateTestArchive(t, newBinary)
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/products/self-update-product/update":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"update_available": true,
				"release": map[string]any{
					"version": "1.0.1",
					"artifacts": []map[string]any{{
						"platform":     "linux",
						"architecture": "amd64",
						"download_url": server.URL + "/download",
						"size":         len(archive),
						"sha256":       strings.Repeat("0", 64),
					}},
				},
			})
		case "/download":
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cfg := selfUpdateTestConfig(t, server.URL+"/api", "self-update-product")
	execDir := t.TempDir()
	execPath := filepath.Join(execDir, "maidcafe-daemon")
	if err := os.WriteFile(execPath, []byte("old-build"), 0o755); err != nil {
		t.Fatal(err)
	}
	app, err := NewApp(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	app.selfUpdate.executable = func() (string, error) { return execPath, nil }
	app.selfUpdate.goos = "linux"
	app.selfUpdate.goarch = "amd64"
	err = app.selfUpdate.checkAndUpdate(context.Background(), cfg.AutoUpdate, "1.0.0")
	if err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("checkAndUpdate error = %v, want sha256 mismatch", err)
	}
	installed, readErr := os.ReadFile(execPath)
	if readErr != nil || string(installed) != "old-build" {
		t.Fatalf("executable changed after bad checksum: %q (%v)", installed, readErr)
	}
	if _, statErr := os.Stat(cfg.AutoUpdate.StateFile); !os.IsNotExist(statErr) {
		t.Fatalf("state file written after bad checksum: %v", statErr)
	}
	select {
	case <-app.selfUpdate.restartCh:
		t.Fatal("restart signalled after bad checksum")
	default:
	}
	status := app.selfUpdate.currentStatus(app.rt.Load())
	if !strings.Contains(status.LastError, "sha256") {
		t.Fatalf("status last error = %q", status.LastError)
	}
}

func TestSelfUpdateStagesRootOwnedExecutableWithLauncher(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission-based read-only directory check does not apply to root")
	}
	newBinary := []byte("staged-new-build")
	archive, binarySum := selfUpdateTestArchive(t, newBinary)
	archiveSum := sha256.Sum256(archive)
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/products/self-update-product/update":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"update_available": true,
				"release": map[string]any{
					"version": "1.0.1",
					"artifacts": []map[string]any{{
						"platform":     "linux",
						"architecture": "amd64",
						"download_url": server.URL + "/download",
						"size":         len(archive),
						"sha256":       hex.EncodeToString(archiveSum[:]),
					}},
				},
			})
		case "/download":
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	helperOut := filepath.Join(t.TempDir(), "launcher.out")
	helperLog := filepath.Join(t.TempDir(), "helper.log")
	helper := filepath.Join(t.TempDir(), "maidkit-priv")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" >> \"" + helperLog + "\"\ncat > \"" + helperOut + "\"\n"
	if err := os.WriteFile(helper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := selfUpdateTestConfig(t, server.URL+"/api", "self-update-product")
	cfg.Priv.Helper = helper
	execDir := t.TempDir()
	execPath := filepath.Join(execDir, "maidcafe-daemon")
	if err := os.WriteFile(execPath, []byte("old-root-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(execDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(execDir, 0o755) })

	app, err := NewApp(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	app.priv = &privRunner{}
	app.selfUpdate.executable = func() (string, error) { return execPath, nil }
	app.selfUpdate.goos = "linux"
	app.selfUpdate.goarch = "amd64"
	app.selfUpdate.exec = func(string) error { return nil }

	if err := app.selfUpdate.checkAndUpdate(context.Background(), cfg.AutoUpdate, "1.0.0"); err != nil {
		t.Fatal(err)
	}
	staged, err := os.ReadFile(cfg.AutoUpdate.BinaryPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(staged) != string(newBinary) {
		t.Fatalf("staged binary = %q, want %q", staged, newBinary)
	}
	state, ok := readSelfUpdateState(cfg.AutoUpdate.StateFile)
	if !ok || state.Version != "1.0.1" || state.SHA256 != binarySum || state.BinaryPath != cfg.AutoUpdate.BinaryPath {
		t.Fatalf("state = %#v (ok=%v)", state, ok)
	}
	launcher, err := os.ReadFile(helperOut)
	if err != nil {
		t.Fatal(err)
	}
	if string(launcher) != selfUpdateLauncherScript(cfg.AutoUpdate.BinaryPath) {
		t.Fatalf("launcher = %q, want %q", launcher, selfUpdateLauncherScript(cfg.AutoUpdate.BinaryPath))
	}
	args, err := os.ReadFile(helperLog)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"fs", "write", config.AutoUpdateDefaultProfile, "maidcafe-daemon", "0755"} {
		if !strings.Contains(string(args), want) {
			t.Fatalf("helper args missing %q:\n%s", want, args)
		}
	}
	if got := app.selfUpdate.restartExecPath(); got != execPath {
		t.Fatalf("restart path = %q, want %q", got, execPath)
	}
}

func TestResolveAppliedVersionRequiresMatchingDigest(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	sum, err := fileSHA256(exe)
	if err != nil {
		t.Fatal(err)
	}
	stateFile := filepath.Join(t.TempDir(), "self-update.json")
	writeState := func(value selfUpdateState) {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(stateFile, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.DaemonConfig{AutoUpdate: config.AutoUpdateConfig{StateFile: stateFile}}
	writeState(selfUpdateState{Version: "2.3.4", SHA256: sum})
	if version, ok := resolveAppliedVersion(cfg); !ok || version != "2.3.4" {
		t.Fatalf("resolveAppliedVersion = %q (%v), want 2.3.4", version, ok)
	}
	writeState(selfUpdateState{Version: "2.3.4", SHA256: strings.Repeat("0", 64)})
	if version, ok := resolveAppliedVersion(cfg); ok {
		t.Fatalf("stale digest accepted as version %q", version)
	}
	writeState(selfUpdateState{Version: "bad version", SHA256: sum})
	if version, ok := resolveAppliedVersion(cfg); ok {
		t.Fatalf("invalid version accepted as %q", version)
	}
}
