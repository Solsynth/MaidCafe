package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"src.solsynth.dev/solsynth/maidcafe/internal/daemoninfo"
)

func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	original := os.Stdout
	os.Stdout = writer
	runErr := fn()
	_ = writer.Close()
	os.Stdout = original
	data, readErr := io.ReadAll(reader)
	_ = reader.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	return string(data), runErr
}

func writeMccTestConfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	body := `[daemon]
id = "mcc-test"
version = "1.4.0"
transport = "http"
listen = "127.0.0.1:8747"
socket = "` + filepath.Join(filepath.Dir(path), "daemon.sock") + `"
metricsSecret = "mcc-secret"
metricsInterval = "1m"
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestInfoJSONFallsBackToConfigFile(t *testing.T) {
	configPath := writeMccTestConfig(t)
	output, err := captureStdout(t, func() error {
		return runInfo([]string{"--config", configPath, "--socket", filepath.Join(t.TempDir(), "absent.sock"), "--json"})
	})
	if err != nil {
		t.Fatalf("runInfo --json: %v", err)
	}
	var doc daemoninfo.Document
	if err := json.Unmarshal([]byte(output), &doc); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, output)
	}
	if !doc.OK || doc.Source != "file" || doc.ID != "mcc-test" || doc.Version != "1.4.0" {
		t.Fatalf("document = %+v", doc)
	}
	if !strings.Contains(doc.ConfigText, "metricsSecret") {
		t.Fatalf("document did not carry the raw config text")
	}
	if interval, _ := doc.Loaded["metricsInterval"].(string); interval != "1m0s" {
		t.Fatalf("loaded.metricsInterval = %#v, want 1m0s", doc.Loaded["metricsInterval"])
	}
}

func TestInfoHumanOutputAndSecretRedaction(t *testing.T) {
	configPath := writeMccTestConfig(t)
	output, err := captureStdout(t, func() error {
		return runInfo([]string{"--config", configPath, "--socket", filepath.Join(t.TempDir(), "absent.sock"), "--no-color"})
	})
	if err != nil {
		t.Fatalf("runInfo human: %v", err)
	}
	for _, want := range []string{"MaidCafe daemon info", "Identity", "mcc-test", "1.4.0", "metrics secret", "set"} {
		if !strings.Contains(output, want) {
			t.Fatalf("human output missing %q:\n%s", want, output)
		}
	}
	if strings.Contains(output, "mcc-secret") {
		t.Fatalf("human output leaked the secret:\n%s", output)
	}
	if strings.Contains(output, "\x1b[") {
		t.Fatalf("--no-color output contains ANSI escapes")
	}
}

func TestPaletteColorsWhenForced(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	os.Unsetenv("NO_COLOR")
	t.Setenv("CLICOLOR_FORCE", "1")
	pal := newPalette(false)
	if !pal.enabled {
		t.Fatal("expected palette enabled with CLICOLOR_FORCE")
	}
	if !strings.Contains(pal.ok("done"), "\x1b[") {
		t.Fatalf("colored output has no ANSI escape: %q", pal.ok("done"))
	}
	if strings.Contains(pal.cyan("x"), "\n") {
		t.Fatal("unexpected newline in colored text")
	}
}

func TestNotifyRequiresTitleAndBodyBeforeDialing(t *testing.T) {
	err := runNotify([]string{"--socket", filepath.Join(t.TempDir(), "absent.sock"), "--title", "only title"})
	if err == nil || !strings.Contains(err.Error(), "required") {
		t.Fatalf("runNotify error = %v, want missing body error", err)
	}
}
