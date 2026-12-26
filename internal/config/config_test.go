package config

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadDefaultsAndDaemonValidation(t *testing.T) {
	path := writeConfig(t, `
[daemon]
id = "host-1"
metricsSecret = "metrics-secret"
[[daemon.webhooks]]
name = "backup"
secret = "secret"
command = "/bin/cat"
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Daemon.Listen != "127.0.0.1:8747" ||
		cfg.Daemon.CloudURL != "https://mk.solsynth.dev" ||
		cfg.Daemon.CloudSecret != "" ||
		cfg.Cloud.DaemonDisconnectAfter != 5*time.Minute ||
		cfg.Cloud.DaemonDisconnectNotificationCooldown != 30*time.Minute ||
		cfg.Cloud.AlarmCheckInterval != time.Minute ||
		cfg.Daemon.AuditPath != "/var/lib/maidcafe/audit.jsonl" ||
		cfg.Daemon.MetricsRetentionDays != 7 ||
		cfg.Daemon.MaxBodyBytes != 65536 ||
		cfg.Daemon.StreamInterval != time.Second ||
		cfg.Daemon.ContainersInterval != 5*time.Second ||
		cfg.Daemon.ImagesInterval != time.Minute ||
		cfg.Daemon.ProcessesInterval != 10*time.Second ||
		cfg.Daemon.SystemdInterval != 30*time.Second ||
		cfg.Daemon.RuntimesInterval != 10*time.Second ||
		cfg.Daemon.LogsInterval != 30*time.Second ||
		cfg.Daemon.UpdateCheckInterval != 6*time.Hour ||
		len(cfg.Daemon.Runtimes) != 8 ||
		cfg.Daemon.Runtimes[0] != "java" ||
		cfg.Daemon.Runtimes[7] != "php" ||
		len(cfg.Daemon.WatchedProcesses) != 0 ||
		cfg.Daemon.WatchedProcessesFile != "/var/lib/maidcafe/watched-processes.json" ||
		cfg.Daemon.Terminal.Enabled ||
		cfg.Daemon.Terminal.Secret != "" ||
		len(cfg.Daemon.Terminal.Shells) != 0 ||
		len(cfg.Daemon.Terminal.AllowedOrigins) != 0 ||
		cfg.Daemon.Terminal.AllowRemote ||
		cfg.Daemon.Terminal.MaxSessions != TerminalDefaultMaxSessions ||
		cfg.Daemon.Terminal.IdleTimeout != 15*time.Minute ||
		cfg.Daemon.Terminal.MaxLifetime != 8*time.Hour ||
		cfg.Daemon.Terminal.Relay.Enabled ||
		len(cfg.Daemon.Terminal.Relay.Users) != 0 ||
		cfg.Daemon.Terminal.Relay.PollWait != TerminalRelayDefaultPollWait ||
		len(cfg.HTTP.AllowedOrigins) != 0 ||
		cfg.Daemon.ProcessesLimit != 50 {
		t.Fatalf("unexpected daemon defaults: %#v", cfg.Daemon)
	}
	if err := cfg.ValidateDaemon(); err != nil {
		t.Fatal(err)
	}
}

func TestAutoUpdateConfigDefaultsParsingAndChannel(t *testing.T) {
	path := writeConfig(t, `
[daemon]
id = "host-1"
metricsSecret = "metrics-secret"
[daemon.autoUpdate]
channel = ""
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	au := cfg.Daemon.AutoUpdate
	if au.Enabled ||
		au.Interval != AutoUpdateDefaultInterval ||
		au.DistributionAPI != AutoUpdateDefaultDistributionAPI ||
		au.ProductID != AutoUpdateDefaultProductID ||
		au.Profile != AutoUpdateDefaultProfile ||
		au.BinaryPath != "" ||
		au.StateFile != "" {
		t.Fatalf("unexpected autoUpdate defaults: %#v", au)
	}
	if got := au.ResolveChannel("3498b6"); got != "rolling" {
		t.Fatalf("rolling derivation = %q", got)
	}
	if got := au.ResolveChannel("1.2.3"); got != "stable" {
		t.Fatalf("stable derivation = %q", got)
	}
	explicit := AutoUpdateConfig{Channel: "Beta"}
	if got := explicit.ResolveChannel("3498b6"); got != "beta" {
		t.Fatalf("explicit channel = %q", got)
	}
	if err := cfg.ValidateDaemon(); err != nil {
		t.Fatal(err)
	}
}

func TestAutoUpdateValidation(t *testing.T) {
	base := DaemonConfig{
		ID:                "host-1",
		Transport:         "http",
		Listen:            "127.0.0.1:8747",
		MetricsSecret:     "metrics-secret",
		MetricsInterval:   time.Minute,
		StreamInterval:    time.Second,
		Runtimes:          []string{"java"},
		ProcessesLimit:    50,
		RequestTimeout:    time.Second,
		ScriptTimeout:     time.Second,
		MaxBodyBytes:      1024,
		MaxConcurrentRuns: 1,
		AutoUpdate: AutoUpdateConfig{
			Enabled:         true,
			Channel:         "rolling",
			Interval:        time.Hour,
			DistributionAPI: AutoUpdateDefaultDistributionAPI,
			ProductID:       AutoUpdateDefaultProductID,
			Profile:         AutoUpdateDefaultProfile,
		},
	}
	if err := (&Config{Daemon: base}).ValidateDaemon(); err != nil {
		t.Fatalf("valid autoUpdate rejected: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*DaemonConfig)
		want   string
	}{
		{"stdio transport", func(c *DaemonConfig) { c.Transport = "stdio" }, "http transport"},
		{"zero interval", func(c *DaemonConfig) { c.AutoUpdate.Interval = 0 }, "must be positive"},
		{"negative interval", func(c *DaemonConfig) { c.AutoUpdate.Interval = -time.Second }, "must not be negative"},
		{"bad channel", func(c *DaemonConfig) { c.AutoUpdate.Channel = "bad channel" }, "channel"},
		{"bad profile", func(c *DaemonConfig) { c.AutoUpdate.Profile = "Bad Profile" }, "profile"},
		{"http remote distribution", func(c *DaemonConfig) { c.AutoUpdate.DistributionAPI = "http://example.com/api" }, "distributionApi"},
		{"bad product", func(c *DaemonConfig) { c.AutoUpdate.ProductID = "a/b" }, "productId"},
		{"relative binary", func(c *DaemonConfig) { c.AutoUpdate.BinaryPath = "bin/daemon" }, "binaryPath"},
		{"unclean state", func(c *DaemonConfig) { c.AutoUpdate.StateFile = "/tmp/../state.json" }, "stateFile"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.mutate(&cfg)
			err := (&Config{Daemon: cfg}).ValidateDaemon()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ValidateDaemon error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestDaemonTerminalConfigParsesFromTOML(t *testing.T) {
	path := writeConfig(t, `
[daemon]
id = "host-1"
metricsSecret = "metrics-secret"
cloudUrl = "https://mk.solsynth.dev"
cloudSecret = "cloud-secret"
[daemon.terminal]
enabled = true
secret = "terminal-secret"
shells = ["/bin/sh", "/bin/bash"]
users = ["root"]
cwd = "/srv/app"
env = ["LANG=C.UTF-8"]
allowedOrigins = ["maidkit.solsynth.dev"]
allowRemote = true
maxSessions = 5
idleTimeout = "3m"
maxLifetime = "2h"
[daemon.terminal.relay]
enabled = true
users = ["alice@solsynth.dev"]
pollWait = "10s"
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	terminal := cfg.Daemon.Terminal
	if !terminal.Enabled ||
		terminal.Secret != "terminal-secret" ||
		len(terminal.Shells) != 2 || terminal.Shells[1] != "/bin/bash" ||
		len(terminal.Users) != 1 || terminal.Users[0] != "root" ||
		terminal.Cwd != "/srv/app" ||
		len(terminal.Env) != 1 || terminal.Env[0] != "LANG=C.UTF-8" ||
		len(terminal.AllowedOrigins) != 1 || terminal.AllowedOrigins[0] != "maidkit.solsynth.dev" ||
		!terminal.AllowRemote ||
		terminal.MaxSessions != 5 ||
		terminal.IdleTimeout != 3*time.Minute ||
		terminal.MaxLifetime != 2*time.Hour ||
		!terminal.Relay.Enabled ||
		len(terminal.Relay.Users) != 1 || terminal.Relay.Users[0] != "alice@solsynth.dev" ||
		terminal.Relay.PollWait != 10*time.Second {
		t.Fatalf("unexpected terminal config: %#v", terminal)
	}
	if err := cfg.ValidateDaemon(); err != nil {
		t.Fatal(err)
	}
}
func TestHTTPDaemonRequiresMetricsSecret(t *testing.T) {
	cfg := Config{Daemon: DaemonConfig{
		ID:                "host-1",
		Transport:         "http",
		Listen:            "127.0.0.1:8747",
		MetricsInterval:   time.Minute,
		StreamInterval:    time.Second,
		Runtimes:          []string{"java", "dotnet", "python"},
		ProcessesLimit:    50,
		RequestTimeout:    time.Second,
		ScriptTimeout:     time.Second,
		MaxBodyBytes:      1,
		MaxConcurrentRuns: 1,
	}}
	if err := cfg.ValidateDaemon(); err == nil {
		t.Fatal("expected HTTP daemon without metrics secret to be rejected")
	}
	cfg.Daemon.MetricsSecret = "metrics-secret"
	if err := cfg.ValidateDaemon(); err != nil {
		t.Fatalf("HTTP daemon with metrics secret rejected: %v", err)
	}
}

func TestDaemonRejectsRetentionOverThirtyDays(t *testing.T) {
	cfg := Config{Daemon: DaemonConfig{
		ID:                   "host-1",
		Transport:            "stdio",
		MetricsRetentionDays: 31,
		MetricsInterval:      time.Minute,
		StreamInterval:       time.Second,
		Runtimes:             []string{"java", "dotnet", "python"},
		ProcessesLimit:       50,
		RequestTimeout:       time.Second,
		ScriptTimeout:        time.Second,
		MaxBodyBytes:         1,
		MaxConcurrentRuns:    1,
	}}
	if err := cfg.ValidateDaemon(); err == nil {
		t.Fatal("expected retention limit validation error")
	}
}

func TestConfigRejectsBadWebhooksAndCloudRequirements(t *testing.T) {
	path := writeConfig(t, `
[daemon]
id = "host-1"
[[daemon.webhooks]]
name = "same"
secret = "one"
command = "relative"
[[daemon.webhooks]]
name = "same"
secret = "two"
command = "/bin/cat"
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ValidateDaemon(); err == nil {
		t.Fatal("expected invalid webhook")
	}
	cloud, err := Load(writeConfig(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	if err := cloud.ValidateCloud(); err == nil {
		t.Fatal("expected cloud requirements error")
	}
}

func TestDaemonCloudURLValidation(t *testing.T) {
	base := DaemonConfig{ID: "host-1", Listen: "127.0.0.1:8747", MetricsSecret: "metrics-secret", MetricsInterval: time.Minute, StreamInterval: time.Second, Runtimes: []string{"java", "dotnet", "python"}, ProcessesLimit: 50, RequestTimeout: time.Second, ScriptTimeout: time.Second, MaxBodyBytes: 1, MaxConcurrentRuns: 1}
	for _, tc := range []struct {
		name string
		url  string
		ok   bool
	}{
		{name: "canonical HTTPS", url: "https://mk.solsynth.dev", ok: true},
		{name: "localhost HTTP", url: "http://localhost:8080", ok: true},
		{name: "loopback HTTP", url: "http://127.0.0.1:8747", ok: true},
		{name: "empty optional URL", url: "", ok: true},
		{name: "plain HTTP host", url: "http://maidcafe.example.com", ok: false},
		{name: "hostless URL", url: "https:///missing-host", ok: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{Daemon: base}
			cfg.Daemon.CloudURL = tc.url
			if err := cfg.ValidateDaemon(); (err == nil) != tc.ok {
				t.Fatalf("ValidateDaemon(%q) error = %v, want success %v", tc.url, err, tc.ok)
			}
		})
	}
}
func TestDaemonStreamValidation(t *testing.T) {
	base := DaemonConfig{
		ID:                 "host-1",
		Transport:          "stdio",
		MetricsInterval:    time.Minute,
		StreamInterval:     time.Second,
		ContainersInterval: 5 * time.Second,
		ImagesInterval:     time.Minute,
		ProcessesInterval:  10 * time.Second,
		SystemdInterval:    30 * time.Second,
		Runtimes:           []string{"java", "dotnet", "python"},
		ProcessesLimit:     50,
		RequestTimeout:     time.Second,
		ScriptTimeout:      time.Second,
		MaxBodyBytes:       1,
		MaxConcurrentRuns:  1,
	}
	if err := (&Config{Daemon: base}).ValidateDaemon(); err != nil {
		t.Fatalf("valid stream config rejected: %v", err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*DaemonConfig)
	}{
		{name: "zero stream interval", mutate: func(d *DaemonConfig) { d.StreamInterval = 0 }},
		{name: "negative containers interval", mutate: func(d *DaemonConfig) { d.ContainersInterval = -time.Second }},
		{name: "negative images interval", mutate: func(d *DaemonConfig) { d.ImagesInterval = -time.Second }},
		{name: "negative processes interval", mutate: func(d *DaemonConfig) { d.ProcessesInterval = -time.Second }},
		{name: "negative systemd interval", mutate: func(d *DaemonConfig) { d.SystemdInterval = -time.Second }},
		{name: "negative runtimes interval", mutate: func(d *DaemonConfig) { d.RuntimesInterval = -time.Second }},
		{name: "empty runtimes list", mutate: func(d *DaemonConfig) { d.Runtimes = []string{} }},
		{name: "bad runtime name", mutate: func(d *DaemonConfig) { d.Runtimes = []string{"Java"} }},
		{name: "duplicate runtime name", mutate: func(d *DaemonConfig) { d.Runtimes = []string{"java", "java"} }},
		{name: "bad watched name", mutate: func(d *DaemonConfig) { d.WatchedProcesses = []string{"bad name"} }},
		{name: "duplicate watched name", mutate: func(d *DaemonConfig) { d.WatchedProcesses = []string{"nginx", "nginx"} }},
		{name: "zero processes limit", mutate: func(d *DaemonConfig) { d.ProcessesLimit = 0 }},
		{name: "oversized processes limit", mutate: func(d *DaemonConfig) { d.ProcessesLimit = 501 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{Daemon: base}
			tc.mutate(&cfg.Daemon)
			if err := cfg.ValidateDaemon(); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestDaemonValidatesHookExecutionSettings(t *testing.T) {
	base := DaemonConfig{
		ID:                "host-1",
		Transport:         "stdio",
		MetricsInterval:   time.Minute,
		StreamInterval:    time.Second,
		Runtimes:          []string{"java", "dotnet", "python"},
		ProcessesLimit:    50,
		RequestTimeout:    time.Second,
		ScriptTimeout:     time.Second,
		MaxBodyBytes:      1,
		MaxConcurrentRuns: 1,
	}
	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(file, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(dir, "maidkit-priv")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*DaemonConfig)
		ok     bool
	}{
		{
			name: "plain action accepted",
			mutate: func(d *DaemonConfig) {
				d.Actions = []WebhookConfig{{Name: "a", Command: "/bin/true", Enabled: true}}
			},
			ok: true,
		},
		{
			name: "absolute cwd and env accepted",
			mutate: func(d *DaemonConfig) {
				d.Actions = []WebhookConfig{{
					Name: "a", Command: "/bin/true", Enabled: true,
					Cwd: "/srv/app", Env: []string{"KEY=value", "_X=1"},
				}}
			},
			ok: true,
		},
		{
			name: "existing user accepted",
			mutate: func(d *DaemonConfig) {
				d.Actions = []WebhookConfig{{
					Name: "a", Command: "/bin/true", Enabled: true,
					User: current.Username,
				}}
			},
			ok: true,
		},
		{
			name: "relative cwd rejected",
			mutate: func(d *DaemonConfig) {
				d.Actions = []WebhookConfig{{
					Name: "a", Command: "/bin/true", Enabled: true,
					Cwd: "srv/app",
				}}
			},
		},
		{
			name: "malformed env entry rejected",
			mutate: func(d *DaemonConfig) {
				d.Actions = []WebhookConfig{{
					Name: "a", Command: "/bin/true", Enabled: true,
					Env: []string{"1BAD=value"},
				}}
			},
		},
		{
			name: "env without equals rejected",
			mutate: func(d *DaemonConfig) {
				d.Actions = []WebhookConfig{{
					Name: "a", Command: "/bin/true", Enabled: true,
					Env: []string{"NOPE"},
				}}
			},
		},
		{
			name: "missing user rejected",
			mutate: func(d *DaemonConfig) {
				d.Actions = []WebhookConfig{{
					Name: "a", Command: "/bin/true", Enabled: true,
					User: "definitely-not-a-real-user-xyz",
				}}
			},
		},
		{
			name: "negative timeout rejected",
			mutate: func(d *DaemonConfig) {
				d.Actions = []WebhookConfig{{
					Name: "a", Command: "/bin/true", Enabled: true,
					Timeout: -time.Second,
				}}
			},
		},
		{
			name: "zero scriptTimeout disables deadline",
			mutate: func(d *DaemonConfig) {
				d.ScriptTimeout = 0
			},
			ok: true,
		},
		{
			name: "negative scriptTimeout rejected",
			mutate: func(d *DaemonConfig) {
				d.ScriptTimeout = -time.Second
			},
		},
		{
			name: "webhooks validated the same way",
			mutate: func(d *DaemonConfig) {
				d.Webhooks = []WebhookConfig{{
					Name: "w", Secret: "s", Command: "/bin/true", Enabled: true,
					Cwd: "relative",
				}}
			},
		},
		{
			name: "zero maxSessions uses the default",
			mutate: func(d *DaemonConfig) {
				d.Terminal = TerminalConfig{Enabled: true, Shells: []string{"/bin/sh"}}
			},
			ok: true,
		},
		{
			name: "fully populated terminal accepted",
			mutate: func(d *DaemonConfig) {
				d.Terminal = TerminalConfig{
					Enabled:        true,
					Secret:         "terminal-secret",
					Shells:         []string{"/bin/sh", "/bin/bash"},
					Users:          []string{current.Username},
					Cwd:            "/srv/app",
					Env:            []string{"LANG=C.UTF-8", "_X=1"},
					AllowedOrigins: []string{"maidkit.solsynth.dev", "https://*.solsynth.dev"},
					AllowRemote:    true,
					MaxSessions:    4,
					IdleTimeout:    15 * time.Minute,
					MaxLifetime:    8 * time.Hour,
				}
			},
			ok: true,
		},
		{
			name: "enabled without shells rejected",
			mutate: func(d *DaemonConfig) {
				d.Terminal = TerminalConfig{Enabled: true}
			},
		},
		{
			name: "relative terminal shell rejected",
			mutate: func(d *DaemonConfig) {
				d.Terminal = TerminalConfig{Enabled: true, Shells: []string{"bin/sh"}}
			},
		},
		{
			name: "duplicate terminal shell rejected",
			mutate: func(d *DaemonConfig) {
				d.Terminal = TerminalConfig{Enabled: true, Shells: []string{"/bin/sh", "/bin/sh"}}
			},
		},
		{
			name: "duplicate terminal user rejected",
			mutate: func(d *DaemonConfig) {
				d.Terminal = TerminalConfig{
					Enabled: true, Shells: []string{"/bin/sh"},
					Users: []string{current.Username, current.Username},
				}
			},
		},
		{
			name: "missing terminal user rejected",
			mutate: func(d *DaemonConfig) {
				d.Terminal = TerminalConfig{
					Enabled: true, Shells: []string{"/bin/sh"},
					Users: []string{"definitely-not-a-real-user-xyz"},
				}
			},
		},
		{
			name: "relative terminal cwd rejected",
			mutate: func(d *DaemonConfig) {
				d.Terminal = TerminalConfig{Enabled: true, Shells: []string{"/bin/sh"}, Cwd: "srv/app"}
			},
		},
		{
			name: "malformed terminal env rejected",
			mutate: func(d *DaemonConfig) {
				d.Terminal = TerminalConfig{Enabled: true, Shells: []string{"/bin/sh"}, Env: []string{"1BAD=value"}}
			},
		},
		{
			name: "terminal secret with whitespace rejected",
			mutate: func(d *DaemonConfig) {
				d.Terminal = TerminalConfig{Enabled: true, Shells: []string{"/bin/sh"}, Secret: " padded "}
			},
		},
		{
			name: "bare wildcard origin rejected",
			mutate: func(d *DaemonConfig) {
				d.Terminal = TerminalConfig{Enabled: true, Shells: []string{"/bin/sh"}, AllowedOrigins: []string{"*"}}
			},
		},
		{
			name: "malformed origin pattern rejected",
			mutate: func(d *DaemonConfig) {
				d.Terminal = TerminalConfig{Enabled: true, Shells: []string{"/bin/sh"}, AllowedOrigins: []string{"["}}
			},
		},
		{
			name: "oversized terminal maxSessions rejected",
			mutate: func(d *DaemonConfig) {
				d.Terminal = TerminalConfig{Enabled: true, Shells: []string{"/bin/sh"}, MaxSessions: 9}
			},
		},
		{
			name: "negative terminal idle timeout rejected",
			mutate: func(d *DaemonConfig) {
				d.Terminal = TerminalConfig{Enabled: true, Shells: []string{"/bin/sh"}, IdleTimeout: -time.Second}
			},
		},
		{
			name: "negative terminal max lifetime rejected",
			mutate: func(d *DaemonConfig) {
				d.Terminal = TerminalConfig{Enabled: true, Shells: []string{"/bin/sh"}, MaxLifetime: -time.Second}
			},
		},
		{
			name: "terminal max lifetime shorter than idle timeout rejected",
			mutate: func(d *DaemonConfig) {
				d.Terminal = TerminalConfig{
					Enabled: true, Shells: []string{"/bin/sh"},
					IdleTimeout: time.Hour, MaxLifetime: time.Minute,
				}
			},
		},
		{
			name: "relay terminal accepted without the direct endpoint",
			mutate: func(d *DaemonConfig) {
				d.CloudURL = "https://mk.solsynth.dev"
				d.CloudSecret = "cloud-secret"
				d.Terminal = TerminalConfig{
					Shells: []string{"/bin/sh"},
					Relay: TerminalRelayConfig{
						Enabled:  true,
						Users:    []string{"alice@solsynth.dev"},
						PollWait: 15 * time.Second,
					},
				}
			},
			ok: true,
		},
		{
			name: "relay terminal without shells rejected",
			mutate: func(d *DaemonConfig) {
				d.CloudURL = "https://mk.solsynth.dev"
				d.CloudSecret = "cloud-secret"
				d.Terminal = TerminalConfig{Relay: TerminalRelayConfig{Enabled: true}}
			},
		},
		{
			name: "relay terminal without cloud url rejected",
			mutate: func(d *DaemonConfig) {
				d.CloudSecret = "cloud-secret"
				d.Terminal = TerminalConfig{
					Shells: []string{"/bin/sh"},
					Relay:  TerminalRelayConfig{Enabled: true},
				}
			},
		},
		{
			name: "relay terminal without cloud secret rejected",
			mutate: func(d *DaemonConfig) {
				d.CloudURL = "https://mk.solsynth.dev"
				d.Terminal = TerminalConfig{
					Shells: []string{"/bin/sh"},
					Relay:  TerminalRelayConfig{Enabled: true},
				}
			},
		},
		{
			name: "relay terminal identity with whitespace rejected",
			mutate: func(d *DaemonConfig) {
				d.CloudURL = "https://mk.solsynth.dev"
				d.CloudSecret = "cloud-secret"
				d.Terminal = TerminalConfig{
					Shells: []string{"/bin/sh"},
					Relay:  TerminalRelayConfig{Enabled: true, Users: []string{" alice"}},
				}
			},
		},
		{
			name: "relay terminal duplicate identity rejected",
			mutate: func(d *DaemonConfig) {
				d.CloudURL = "https://mk.solsynth.dev"
				d.CloudSecret = "cloud-secret"
				d.Terminal = TerminalConfig{
					Shells: []string{"/bin/sh"},
					Relay:  TerminalRelayConfig{Enabled: true, Users: []string{"alice", "alice"}},
				}
			},
		},
		{
			name: "relay terminal short poll wait rejected",
			mutate: func(d *DaemonConfig) {
				d.CloudURL = "https://mk.solsynth.dev"
				d.CloudSecret = "cloud-secret"
				d.Terminal = TerminalConfig{
					Shells: []string{"/bin/sh"},
					Relay:  TerminalRelayConfig{Enabled: true, PollWait: time.Second},
				}
			},
		},
		{
			name: "relay terminal oversized poll wait rejected",
			mutate: func(d *DaemonConfig) {
				d.CloudURL = "https://mk.solsynth.dev"
				d.CloudSecret = "cloud-secret"
				d.Terminal = TerminalConfig{
					Shells: []string{"/bin/sh"},
					Relay:  TerminalRelayConfig{Enabled: true, PollWait: time.Minute},
				}
			},
		},
		{
			name: "disabled file API ignores shape",
			mutate: func(d *DaemonConfig) {
				d.Files = FilesConfig{Roots: []FilesRootConfig{{Path: "relative"}, {Path: "/does/not/exist"}}}
			},
			ok: true,
		},
		{
			name: "file API enabled without roots rejected",
			mutate: func(d *DaemonConfig) {
				d.Files = FilesConfig{Enabled: true}
			},
		},
		{
			name: "relative file root rejected",
			mutate: func(d *DaemonConfig) {
				d.Files = FilesConfig{Enabled: true, Roots: []FilesRootConfig{{Path: "srv/data"}}}
			},
		},
		{
			name: "missing file root rejected",
			mutate: func(d *DaemonConfig) {
				d.Files = FilesConfig{Enabled: true, Roots: []FilesRootConfig{{Path: "/definitely/not/a/directory-xyz"}}}
			},
		},
		{
			name: "duplicate file root rejected",
			mutate: func(d *DaemonConfig) {
				d.Files = FilesConfig{Enabled: true, Roots: []FilesRootConfig{{Path: dir}, {Path: dir}}}
			},
		},
		{
			name: "file root directory accepted",
			mutate: func(d *DaemonConfig) {
				d.Files = FilesConfig{Enabled: true, Roots: []FilesRootConfig{{Path: dir}}, AllowWrite: true}
			},
			ok: true,
		},
		{
			name: "file API secret with whitespace rejected",
			mutate: func(d *DaemonConfig) {
				d.Files = FilesConfig{Enabled: true, Roots: []FilesRootConfig{{Path: dir}}, Secret: " padded "}
			},
		},
		{
			name: "oversized file transfer caps rejected",
			mutate: func(d *DaemonConfig) {
				d.Files = FilesConfig{Enabled: true, Roots: []FilesRootConfig{{Path: dir}}, MaxReadBytes: FilesMaxTransferBytes + 1}
			},
		},
		{
			name: "oversized file list cap rejected",
			mutate: func(d *DaemonConfig) {
				d.Files = FilesConfig{Enabled: true, Roots: []FilesRootConfig{{Path: dir}}, MaxListEntries: FilesMaxListEntriesLimit + 1}
			},
		},
		{
			name: "file root pointing at a file rejected",
			mutate: func(d *DaemonConfig) {
				d.Files = FilesConfig{Enabled: true, Roots: []FilesRootConfig{{Path: file}}}
			},
		},
		{
			name: "privileged file root without profile rejected",
			mutate: func(d *DaemonConfig) {
				d.Files = FilesConfig{
					Enabled: true,
					Roots:   []FilesRootConfig{{Path: dir, Privileged: true}},
				}
				d.Priv = PrivConfig{Helper: helper}
			},
		},
		{
			name: "profile without privileged rejected",
			mutate: func(d *DaemonConfig) {
				d.Files = FilesConfig{Enabled: true, Roots: []FilesRootConfig{{Path: dir, Profile: "nginx"}}}
			},
		},
		{
			name: "malformed profile name rejected",
			mutate: func(d *DaemonConfig) {
				d.Files = FilesConfig{
					Enabled: true,
					Roots:   []FilesRootConfig{{Path: dir, Privileged: true, Profile: "Nginx Prod"}},
				}
				d.Priv = PrivConfig{Helper: helper}
			},
		},
		{
			name: "missing privileged helper rejected",
			mutate: func(d *DaemonConfig) {
				d.Files = FilesConfig{
					Enabled: true,
					Roots:   []FilesRootConfig{{Path: dir, Privileged: true, Profile: "nginx"}},
				}
				d.Priv = PrivConfig{Helper: filepath.Join(dir, "absent-helper")}
			},
		},
		{
			name: "systemd routing without a helper rejected",
			mutate: func(d *DaemonConfig) {
				d.Priv = PrivConfig{Systemd: true}
			},
		},
		{
			name: "systemd routing with a missing helper rejected",
			mutate: func(d *DaemonConfig) {
				d.Priv = PrivConfig{Systemd: true, Helper: filepath.Join(dir, "absent-helper")}
			},
		},
		{
			name: "systemd routing with an installed helper accepted",
			mutate: func(d *DaemonConfig) {
				d.Priv = PrivConfig{Systemd: true, Helper: helper}
			},
			ok: true,
		},
		{
			name: "relative helper path rejected",
			mutate: func(d *DaemonConfig) {
				d.Priv = PrivConfig{Helper: "libexec/maidkit-priv"}
			},
		},
		{
			name: "a helper path that is a directory rejected",
			mutate: func(d *DaemonConfig) {
				d.Priv = PrivConfig{Systemd: true, Helper: dir}
			},
		},
		{
			name: "a helper path that is not executable rejected",
			mutate: func(d *DaemonConfig) {
				plain := filepath.Join(dir, "not-executable")
				if err := os.WriteFile(plain, []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
				d.Priv = PrivConfig{Systemd: true, Helper: plain}
			},
		},
		{
			// Naming a helper without routing anything to it must not require
			// it to exist: an operator may install it later.
			name: "an unrouted helper path is accepted without the binary",
			mutate: func(d *DaemonConfig) {
				d.Priv = PrivConfig{Helper: filepath.Join(dir, "absent-helper")}
			},
			ok: true,
		},
		{
			name: "privileged file root accepted",
			mutate: func(d *DaemonConfig) {
				d.Files = FilesConfig{
					Enabled: true,
					Roots:   []FilesRootConfig{{Path: dir, Privileged: true, Profile: "nginx"}},
				}
				d.Priv = PrivConfig{Helper: helper}
			},
			ok: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{Daemon: base}
			tc.mutate(&cfg.Daemon)
			err := cfg.ValidateDaemon()
			if tc.ok && err != nil {
				t.Fatalf("expected valid config, got %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

// TestLoadAcceptsBothFilesRootShapes pins the compatibility guarantee: the
// bare-path form the first released example wrote must keep loading, because a
// config that fails to decode takes the whole daemon down — including on a host
// that has not enabled the API at all.
func TestLoadAcceptsBothFilesRootShapes(t *testing.T) {
	root := t.TempDir()
	base := `
[daemon]
id = "host-1"
metricsSecret = "metrics-secret"
metricsInterval = "1m"
streamInterval = "1s"
runtimes = ["java"]
processesLimit = 50
`
	legacy := writeConfig(t, fmt.Sprintf(base+"[daemon.files]\nenabled = false\nroots = [%q]\n", root))
	cfg, err := Load(legacy)
	if err != nil {
		t.Fatalf("legacy string roots failed to load: %v", err)
	}
	if cfg.Daemon.Files.Enabled || len(cfg.Daemon.Files.Roots) != 1 || cfg.Daemon.Files.Roots[0].Path != root {
		t.Fatalf("legacy roots decoded as %+v", cfg.Daemon.Files.Roots)
	}

	// Enabled with the legacy form: still a plain, unprivileged root.
	legacyEnabled := writeConfig(t, fmt.Sprintf(base+"[daemon.files]\nenabled = true\nallowWrite = true\nroots = [%q]\n", root))
	cfg, err = Load(legacyEnabled)
	if err != nil {
		t.Fatalf("enabled legacy roots failed to load: %v", err)
	}
	if err := (&Config{Daemon: cfg.Daemon}).ValidateDaemon(); err != nil {
		t.Fatalf("enabled legacy roots failed validation: %v", err)
	}
	if len(cfg.Daemon.Files.Roots) != 1 || cfg.Daemon.Files.Roots[0].Privileged {
		t.Fatalf("legacy root decoded as %+v", cfg.Daemon.Files.Roots)
	}

	// The current shape, including a privileged root, is unchanged.
	current := writeConfig(t, fmt.Sprintf(base+`
[daemon.files]
enabled = true

[[daemon.files.roots]]
path = %q

[[daemon.files.roots]]
path = %q
privileged = false
`, root, root))
	cfg, err = Load(current)
	if err != nil {
		t.Fatalf("current roots failed to load: %v", err)
	}
	if len(cfg.Daemon.Files.Roots) != 2 || cfg.Daemon.Files.Roots[0].Path != root {
		t.Fatalf("current roots decoded as %+v", cfg.Daemon.Files.Roots)
	}

	// A malformed entry is a validation error naming the path, not a decode
	// error naming nothing.
	mixed := writeConfig(t, fmt.Sprintf(base+"[daemon.files]\nenabled = true\nroots = [%q, 7]\n", root))
	if _, err := Load(mixed); err == nil {
		t.Fatal("a numeric root entry loaded")
	}
}

func TestWebhookLabelFallsBackToName(t *testing.T) {
	named := WebhookConfig{Name: "deploy", DisplayName: "Deploy the app"}
	if named.Label() != "Deploy the app" {
		t.Fatalf("Label() = %q", named.Label())
	}
	plain := WebhookConfig{Name: "deploy"}
	if plain.Label() != "deploy" {
		t.Fatalf("Label() fallback = %q", plain.Label())
	}
	blank := WebhookConfig{Name: "deploy", DisplayName: "   "}
	if blank.Label() != "deploy" {
		t.Fatalf("Label() blank display = %q", blank.Label())
	}
}

func TestLoadMergesActionFragments(t *testing.T) {
	dir := t.TempDir()
	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	base := writeConfig(t, `
[daemon]
id = "host-1"
metricsSecret = "metrics-secret"
actionsDir = "`+filepath.ToSlash(dir)+`"
`)
	if err := os.WriteFile(filepath.Join(dir, "deploy.toml"), []byte(`
name = "deploy"
command = "/etc/maidcafe/actions/deploy.sh"
script = true
cwd = "/srv/myapp"
user = "`+current.Username+`"
env = ["CI_BUILD=42"]
timeout = "2m"
`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cleanup.toml"), []byte(`
name = "cleanup"
command = "/etc/maidcafe/actions/cleanup.sh"
`), 0600); err != nil {
		t.Fatal(err)
	}
	// Non-TOML files in the dir are ignored.
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("nope"), 0600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(base)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Daemon.Actions) != 2 {
		t.Fatalf("merged actions = %d, want 2 (%+v)", len(cfg.Daemon.Actions), cfg.Daemon.Actions)
	}
	// Sorted by file name: cleanup before deploy.
	cleanup, deploy := cfg.Daemon.Actions[0], cfg.Daemon.Actions[1]
	if cleanup.Name != "cleanup" || deploy.Name != "deploy" {
		t.Fatalf("unexpected order: %q, %q", cleanup.Name, deploy.Name)
	}
	if deploy.Cwd != "/srv/myapp" || deploy.User != current.Username ||
		len(deploy.Env) != 1 || deploy.Env[0] != "CI_BUILD=42" ||
		deploy.Timeout != 2*time.Minute {
		t.Fatalf("fragment fields not merged: %+v", deploy)
	}
	if err := cfg.ValidateDaemon(); err != nil {
		t.Fatal(err)
	}
}

func TestLoadFragmentOverridesLegacyInlineAction(t *testing.T) {
	dir := t.TempDir()
	base := writeConfig(t, `
[daemon]
id = "host-1"
metricsSecret = "metrics-secret"
actionsDir = "`+filepath.ToSlash(dir)+`"

[[daemon.actions]]
name = "deploy"
command = "/etc/maidcafe/actions/legacy.sh"
`)
	if err := os.WriteFile(filepath.Join(dir, "deploy.toml"), []byte(`
name = "deploy"
command = "/etc/maidcafe/actions/deploy.sh"
script = true
cwd = "/srv/myapp"
`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(base)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Daemon.Actions) != 1 {
		t.Fatalf("merged actions = %d, want 1 (%+v)", len(cfg.Daemon.Actions), cfg.Daemon.Actions)
	}
	if cfg.Daemon.Actions[0].Command != "/etc/maidcafe/actions/deploy.sh" ||
		cfg.Daemon.Actions[0].Cwd != "/srv/myapp" {
		t.Fatalf("fragment did not win over the inline entry: %+v", cfg.Daemon.Actions[0])
	}
	// The merged single action must validate: the duplicate-name crash a
	// legacy leftover used to cause is gone.
	if err := cfg.ValidateDaemon(); err != nil {
		t.Fatalf("merged config rejected: %v", err)
	}
}

func TestDaemonRejectsReservedNativeOpNames(t *testing.T) {
	cfg := Config{Daemon: DaemonConfig{
		ID:                "host-1",
		Transport:         "http",
		Listen:            "127.0.0.1:8747",
		MetricsSecret:     "metrics-secret",
		MetricsInterval:   time.Minute,
		StreamInterval:    time.Second,
		Runtimes:          []string{"java", "dotnet", "python"},
		ProcessesLimit:    50,
		RequestTimeout:    time.Second,
		ScriptTimeout:     time.Second,
		MaxBodyBytes:      1,
		MaxConcurrentRuns: 1,
		Actions: []WebhookConfig{{
			Name:    "container.restart",
			Command: "/etc/maidcafe/actions/container-restart.sh",
		}},
	}}
	err := cfg.ValidateDaemon()
	if err == nil {
		t.Fatal("expected reserved native op name to be rejected")
	}
	if !strings.Contains(err.Error(), "reserved for a built-in operation") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestDaemonRejectsActionWebhookNameCollision(t *testing.T) {
	cfg := Config{Daemon: DaemonConfig{
		ID:                "host-1",
		Transport:         "http",
		Listen:            "127.0.0.1:8747",
		MetricsSecret:     "metrics-secret",
		MetricsInterval:   time.Minute,
		StreamInterval:    time.Second,
		Runtimes:          []string{"java", "dotnet", "python"},
		ProcessesLimit:    50,
		RequestTimeout:    time.Second,
		ScriptTimeout:     time.Second,
		MaxBodyBytes:      1,
		MaxConcurrentRuns: 1,
		Webhooks: []WebhookConfig{{
			Name:    "deploy",
			Secret:  "s",
			Command: "/bin/true",
		}},
		Actions: []WebhookConfig{{
			Name:    "deploy",
			Command: "/etc/maidcafe/actions/deploy.sh",
		}},
	}}
	err := cfg.ValidateDaemon()
	if err == nil {
		t.Fatal("expected webhook/action name collision to be rejected")
	}
	if !strings.Contains(err.Error(), "collides with a webhook of the same name") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoadIgnoresMissingActionsDir(t *testing.T) {
	path := writeConfig(t, `
[daemon]
id = "host-1"
metricsSecret = "s"
actionsDir = "`+filepath.ToSlash(filepath.Join(t.TempDir(), "missing"))+`"
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Daemon.Actions) != 0 {
		t.Fatalf("actions = %+v", cfg.Daemon.Actions)
	}
}

func TestLoadRejectsBrokenFragment(t *testing.T) {
	dir := t.TempDir()
	base := writeConfig(t, `
[daemon]
id = "host-1"
metricsSecret = "s"
actionsDir = "`+filepath.ToSlash(dir)+`"
`)
	if err := os.WriteFile(filepath.Join(dir, "bad.toml"), []byte("name = [not-a-string"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(base); err == nil {
		t.Fatal("expected broken fragment to fail the load")
	}
}

func TestDaemonRejectsPrivilegedListenPort(t *testing.T) {
	cfg := Config{Daemon: DaemonConfig{
		ID:                "host-1",
		Transport:         "http",
		Listen:            "127.0.0.1:80",
		MetricsSecret:     "metrics-secret",
		MetricsInterval:   time.Minute,
		StreamInterval:    time.Second,
		Runtimes:          []string{"java", "dotnet", "python"},
		ProcessesLimit:    50,
		RequestTimeout:    time.Second,
		ScriptTimeout:     time.Second,
		MaxBodyBytes:      1,
		MaxConcurrentRuns: 1,
	}}
	if err := cfg.ValidateDaemon(); err == nil {
		t.Fatal("expected privileged daemon port to be rejected")
	}
}

func TestEnvironmentOverrides(t *testing.T) {
	t.Setenv("DAEMON_ID", "env-host")
	t.Setenv("DAEMON_REQUEST_TIMEOUT", "2s")
	t.Setenv("DAEMON_STREAM_INTERVAL", "2s")
	t.Setenv("DAEMON_CONTAINERS_INTERVAL", "7s")
	t.Setenv("DAEMON_IMAGES_INTERVAL", "11s")
	t.Setenv("DAEMON_PROCESSES_INTERVAL", "3s")
	t.Setenv("DAEMON_SYSTEMD_INTERVAL", "45s")
	t.Setenv("DAEMON_PROCESSES_LIMIT", "77")
	t.Setenv("DAEMON_ALARMS_DIR", "/etc/maidcafe/alarms")
	t.Setenv("RING_TARGET", "metoer:9090")
	cfg, err := Load(writeConfig(t, "[daemon]\nid = \"file-host\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Daemon.ID != "env-host" || cfg.Daemon.RequestTimeout != 2*time.Second || cfg.Ring.Target != "metoer:9090" {
		t.Fatalf("environment override failed: %#v", cfg)
	}
	if cfg.Daemon.StreamInterval != 2*time.Second ||
		cfg.Daemon.ContainersInterval != 7*time.Second ||
		cfg.Daemon.ImagesInterval != 11*time.Second ||
		cfg.Daemon.ProcessesInterval != 3*time.Second ||
		cfg.Daemon.SystemdInterval != 45*time.Second ||
		cfg.Daemon.ProcessesLimit != 77 ||
		cfg.Daemon.AlarmsDir != "/etc/maidcafe/alarms" {
		t.Fatalf("stream environment overrides failed: %#v", cfg.Daemon)
	}
}

func TestLoadMergesAlarmFragments(t *testing.T) {
	dir := t.TempDir()
	base := writeConfig(t, `
[daemon]
id = "host-1"
metricsSecret = "metrics-secret"
alarmsDir = "`+filepath.ToSlash(dir)+`"
`)
	if err := os.WriteFile(filepath.Join(dir, "cpu_percent.toml"), []byte(`
kind = "cpu_percent"
threshold = 85
cooldownSeconds = 120
`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "memory_used_percent.toml"), []byte(`
kind = "memory_used_percent"
threshold = 90
enabled = false
`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("nope"), 0600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(base)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Daemon.Alarms) != 2 {
		t.Fatalf("merged alarms = %d, want 2 (%+v)", len(cfg.Daemon.Alarms), cfg.Daemon.Alarms)
	}
	if err := cfg.ValidateDaemon(); err != nil {
		t.Fatal(err)
	}
	cpu, memory := cfg.Daemon.Alarms[0], cfg.Daemon.Alarms[1]
	if cpu.Kind != "cpu_percent" || memory.Kind != "memory_used_percent" {
		t.Fatalf("unexpected order: %q, %q", cpu.Kind, memory.Kind)
	}
	if cpu.Threshold != 85 || cpu.CooldownSeconds != 120 {
		t.Fatalf("cpu fragment fields not merged: %+v", cpu)
	}
	if memory.Threshold != 90 || memory.Enabled == nil || *memory.Enabled {
		t.Fatalf("memory fragment fields not merged: %+v", memory)
	}
	// Validation defaults: absent enabled -> true, absent cooldown -> 300.
	if cpu.Enabled == nil || !*cpu.Enabled {
		t.Fatalf("cpu alarm enabled did not default to true: %+v", cpu)
	}
	if memory.CooldownSeconds != 300 {
		t.Fatalf("memory alarm cooldown did not default to 300: %+v", memory)
	}
}

func TestLoadAlarmFragmentOverridesLegacyInlineAlarm(t *testing.T) {
	dir := t.TempDir()
	base := writeConfig(t, `
[daemon]
id = "host-1"
metricsSecret = "metrics-secret"
alarmsDir = "`+filepath.ToSlash(dir)+`"

[[daemon.alarms]]
kind = "cpu_percent"
threshold = 50
`)
	if err := os.WriteFile(filepath.Join(dir, "cpu_percent.toml"), []byte(`
kind = "cpu_percent"
threshold = 95
cooldownSeconds = 60
`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(base)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Daemon.Alarms) != 1 {
		t.Fatalf("merged alarms = %d, want 1 (%+v)", len(cfg.Daemon.Alarms), cfg.Daemon.Alarms)
	}
	if cfg.Daemon.Alarms[0].Threshold != 95 || cfg.Daemon.Alarms[0].CooldownSeconds != 60 {
		t.Fatalf("fragment did not win over the inline entry: %+v", cfg.Daemon.Alarms[0])
	}
	if err := cfg.ValidateDaemon(); err != nil {
		t.Fatal(err)
	}
}

func TestDaemonRejectsInvalidAlarms(t *testing.T) {
	cases := []struct {
		name  string
		alarm AlarmConfig
	}{
		{"unknown kind", AlarmConfig{Kind: "filesystem_health", Threshold: 80}},
		{"zero threshold", AlarmConfig{Kind: "cpu_percent", Threshold: 0}},
		{"threshold above 100", AlarmConfig{Kind: "cpu_percent", Threshold: 120}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{Daemon: DaemonConfig{
				ID:                "host-1",
				MetricsSecret:     "metrics-secret",
				Alarms:            []AlarmConfig{tc.alarm},
				MetricsInterval:   time.Minute,
				StreamInterval:    time.Second,
				Runtimes:          []string{"java", "dotnet", "python"},
				ProcessesLimit:    50,
				RequestTimeout:    10 * time.Second,
				ScriptTimeout:     30 * time.Second,
				MaxBodyBytes:      65536,
				MaxConcurrentRuns: 4,
			}}
			if err := cfg.ValidateDaemon(); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
	// Duplicate kinds are rejected too.
	dup := Config{Daemon: DaemonConfig{
		ID:                "host-1",
		MetricsSecret:     "metrics-secret",
		Alarms:            []AlarmConfig{{Kind: "cpu_percent", Threshold: 80}, {Kind: "cpu_percent", Threshold: 90}},
		MetricsInterval:   time.Minute,
		StreamInterval:    time.Second,
		Runtimes:          []string{"java", "dotnet", "python"},
		ProcessesLimit:    50,
		RequestTimeout:    10 * time.Second,
		ScriptTimeout:     30 * time.Second,
		MaxBodyBytes:      65536,
		MaxConcurrentRuns: 4,
	}}
	if err := dup.ValidateDaemon(); err == nil {
		t.Fatal("expected duplicate-kind validation error")
	}
}

func TestLoadIgnoresMissingAlarmsDir(t *testing.T) {
	cfg, err := Load(writeConfig(t, `
[daemon]
id = "host-1"
metricsSecret = "metrics-secret"
alarmsDir = "`+filepath.ToSlash(filepath.Join(t.TempDir(), "missing"))+`"
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Daemon.Alarms) != 0 {
		t.Fatalf("expected no alarms, got %+v", cfg.Daemon.Alarms)
	}
	if err := cfg.ValidateDaemon(); err != nil {
		t.Fatal(err)
	}
}

func TestDaemonValidatesJobs(t *testing.T) {
	base := DaemonConfig{
		ID:                "host-1",
		Transport:         "stdio",
		MetricsInterval:   time.Minute,
		StreamInterval:    time.Second,
		Runtimes:          []string{"java", "dotnet", "python"},
		ProcessesLimit:    50,
		RequestTimeout:    time.Second,
		ScriptTimeout:     time.Second,
		MaxBodyBytes:      1,
		MaxConcurrentRuns: 1,
	}
	// A cron expression and an @every descriptor both validate.
	cfg := Config{Daemon: base}
	cfg.Daemon.Jobs = []JobConfig{
		{Name: "nightly", Schedule: "0 3 * * *", Action: "backup"},
		{Name: "cleanup", Schedule: "@every 30s", Action: "process.kill", Body: map[string]any{"pid": 42}},
	}
	if err := cfg.ValidateDaemon(); err != nil {
		t.Fatalf("valid jobs rejected: %v", err)
	}
	if cfg.Daemon.Jobs[0].Enabled == nil || !*cfg.Daemon.Jobs[0].Enabled {
		t.Fatal("enabled should default to true")
	}
	bad := []struct {
		name string
		job  JobConfig
	}{
		{"empty name", JobConfig{Schedule: "0 3 * * *", Action: "backup"}},
		{"bad name", JobConfig{Name: "bad;name", Schedule: "0 3 * * *", Action: "backup"}},
		{"missing schedule", JobConfig{Name: "j", Action: "backup"}},
		{"bad schedule", JobConfig{Name: "j", Schedule: "not a cron", Action: "backup"}},
		{"missing action", JobConfig{Name: "j", Schedule: "0 3 * * *"}},
		{"duplicate", JobConfig{Name: "j", Schedule: "0 3 * * *", Action: "a"}},
	}
	for _, tc := range bad {
		cfg := Config{Daemon: base}
		cfg.Daemon.Jobs = []JobConfig{{Name: "j", Schedule: "0 3 * * *", Action: "a"}, tc.job}
		err := cfg.ValidateDaemon()
		if err == nil {
			t.Errorf("%s: expected validation error", tc.name)
		}
	}
	// Duplicate name is rejected even without the filler.
	cfg = Config{Daemon: base}
	cfg.Daemon.Jobs = []JobConfig{
		{Name: "dup", Schedule: "@every 1m", Action: "a"},
		{Name: "dup", Schedule: "@every 2m", Action: "b"},
	}
	if err := cfg.ValidateDaemon(); err == nil || !strings.Contains(err.Error(), "duplicated") {
		t.Fatalf("duplicate job name: err=%v", err)
	}
}

func TestLoadJobFragments(t *testing.T) {
	dir := t.TempDir()
	writeConfigFragment := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name+".toml"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeConfigFragment("nightly", "name = \"nightly\"\nschedule = \"0 3 * * *\"\naction = \"backup\"\n")
	writeConfigFragment("cleanup", "name = \"cleanup\"\nschedule = \"@every 30s\"\naction = \"process.kill\"\nbody = { pid = 42 }\n")
	path := writeConfig(t, `
[daemon]
id = "host-1"
metricsSecret = "s"
jobsDir = "`+filepath.ToSlash(dir)+`"
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Daemon.Jobs) != 2 {
		t.Fatalf("expected 2 jobs, got %d", len(cfg.Daemon.Jobs))
	}
	if cfg.Daemon.Jobs[0].Name != "cleanup" || cfg.Daemon.Jobs[1].Name != "nightly" {
		t.Fatalf("jobs not sorted by fragment name: %+v", cfg.Daemon.Jobs)
	}
	pid, ok := cfg.Daemon.Jobs[0].Body["pid"]
	if !ok {
		t.Fatalf("job body not parsed: %+v", cfg.Daemon.Jobs[0].Body)
	}
	switch n := pid.(type) {
	case int, int64, float64:
		// TOML integers surface as int/int64/float64 depending on the
		// decoder; any numeric 42 is the point of this test.
		_ = n
	default:
		t.Fatalf("job body pid has unexpected type %T: %+v", pid, cfg.Daemon.Jobs[0].Body)
	}
}

func TestDaemonValidatesLogAlerts(t *testing.T) {
	base := DaemonConfig{ID: "host-1", Transport: "stdio", MetricsInterval: time.Minute, StreamInterval: time.Second, Runtimes: []string{"java"}, ProcessesLimit: 50, RequestTimeout: time.Second, ScriptTimeout: time.Second, MaxBodyBytes: 1024, MaxConcurrentRuns: 1, LogsUploadBatchLines: 100}
	enabled := true
	cfg := Config{Daemon: base}
	cfg.Daemon.LogAlerts = []LogAlertConfig{{Name: "errors", Pattern: `(?i)error|fail`, Enabled: &enabled}}
	if err := cfg.ValidateDaemon(); err != nil {
		t.Fatal(err)
	}
	if cfg.Daemon.LogAlerts[0].CooldownSeconds != 300 {
		t.Fatalf("default cooldown = %d", cfg.Daemon.LogAlerts[0].CooldownSeconds)
	}
	bad := cfg
	bad.Daemon.LogAlerts = []LogAlertConfig{{Name: "bad", Pattern: "["}}
	if err := bad.ValidateDaemon(); err == nil {
		t.Fatal("invalid log regex accepted")
	}
}

func TestLogUploadRequiresCaptureCadence(t *testing.T) {
	base := DaemonConfig{
		ID:                   "host-1",
		Transport:            "stdio",
		MetricsInterval:      time.Minute,
		StreamInterval:       time.Second,
		ContainersInterval:   5 * time.Second,
		ImagesInterval:       time.Minute,
		ProcessesInterval:    10 * time.Second,
		SystemdInterval:      30 * time.Second,
		Runtimes:             []string{"java", "dotnet", "python"},
		ProcessesLimit:       50,
		RequestTimeout:       time.Second,
		ScriptTimeout:        time.Second,
		MaxBodyBytes:         1,
		MaxConcurrentRuns:    1,
		LogsUploadEnabled:    true,
		LogsUploadInterval:   30 * time.Second,
		LogsUploadBatchLines: 100,
	}
	cfg := Config{Daemon: base}
	if err := cfg.ValidateDaemon(); err == nil {
		t.Fatal("log upload accepted with capture disabled")
	}
	cfg.Daemon.LogsInterval = 30 * time.Second
	if err := cfg.ValidateDaemon(); err != nil {
		t.Fatalf("log upload with capture rejected: %v", err)
	}
	cfg.Daemon.LogsUploadMinLevel = "warning"
	if err := cfg.ValidateDaemon(); err != nil {
		t.Fatalf("warning alias rejected: %v", err)
	}
	if cfg.Daemon.LogsUploadMinLevel != "warn" {
		t.Fatalf("warning alias = %q, want warn", cfg.Daemon.LogsUploadMinLevel)
	}
	cfg.Daemon.LogsUploadMinLevel = "loud"
	if err := cfg.ValidateDaemon(); err == nil {
		t.Fatal("unknown log level accepted")
	}
}

func TestDaemonAgentConfigParsesAndValidates(t *testing.T) {
	path := writeConfig(t, `
[daemon]
id = "host-1"
metricsSecret = "metrics-secret"
[daemon.agent]
enabled = true
secret = "agent-secret"
cwd = "/tmp"
allowedAgents = ["opencode", "omp"]
maxSessions = 4
captureInterval = "250ms"
historyDir = "/tmp/maidcafe-agent"
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	agent := cfg.Daemon.Agent
	if !agent.Enabled || agent.Secret != "agent-secret" || agent.Cwd != "/tmp" ||
		len(agent.AllowedAgents) != 2 || agent.AllowedAgents[0] != "opencode" ||
		agent.MaxSessions != 4 || agent.CaptureInterval != 250*time.Millisecond ||
		agent.HistoryDir != "/tmp/maidcafe-agent" {
		t.Fatalf("unexpected agent config: %#v", agent)
	}
	if err := cfg.ValidateDaemon(); err != nil {
		t.Fatal(err)
	}

	defaults, err := Load(writeConfig(t, `
[daemon]
id = "host-1"
metricsSecret = "metrics-secret"
`))
	if err != nil {
		t.Fatal(err)
	}
	if defaults.Daemon.Agent.Enabled ||
		defaults.Daemon.Agent.MaxSessions != AgentDefaultMaxSessions ||
		defaults.Daemon.Agent.CaptureInterval != AgentDefaultCapture ||
		defaults.Daemon.Agent.HistoryDir != AgentDefaultHistoryDir {
		t.Fatalf("unexpected agent defaults: %#v", defaults.Daemon.Agent)
	}
	if defaults.Daemon.SlowOpTimeout != DefaultSlowOpTimeout {
		t.Fatalf("slowOpTimeout default = %v, want %v", defaults.Daemon.SlowOpTimeout, DefaultSlowOpTimeout)
	}
	if err := defaults.ValidateDaemon(); err != nil {
		t.Fatal(err)
	}

	bad := *cfg
	bad.Daemon.Agent.AllowedAgents = []string{"not-an-agent"}
	if err := bad.ValidateDaemon(); err == nil {
		t.Fatal("expected unknown allowed agent to be rejected")
	}
	bad = *cfg
	bad.Daemon.Agent.CaptureInterval = -time.Second
	if err := bad.ValidateDaemon(); err == nil {
		t.Fatal("expected negative capture interval to be rejected")
	}
	bad = *cfg
	bad.Daemon.Agent.MaxSessions = AgentMaxSessionsLimit + 1
	if err := bad.ValidateDaemon(); err == nil {
		t.Fatal("expected oversized maxSessions to be rejected")
	}
}

func TestDaemonModulesConfigParsesAndValidates(t *testing.T) {
	path := writeConfig(t, `
[daemon]
id = "host-1"
metricsSecret = "metrics-secret"
[daemon.modules]
enabled = ["Agent", "metrics", "terminal"]
disabled = ["stream"]
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Daemon.ModuleEnabled(ModuleAgent) || !cfg.Daemon.ModuleEnabled(ModuleMetrics) ||
		!cfg.Daemon.ModuleEnabled(ModuleTerminal) {
		t.Fatalf("expected selected modules to be allowed: %+v", cfg.Daemon.Modules)
	}
	if cfg.Daemon.ModuleEnabled(ModuleStream) || cfg.Daemon.ModuleEnabled(ModuleContainers) {
		t.Fatalf("unexpected unselected module allowed: %+v", cfg.Daemon.Modules)
	}
	if err := cfg.ValidateDaemon(); err != nil {
		t.Fatalf("valid module selection rejected: %v", err)
	}

	defaults := DaemonConfig{}
	for _, name := range DaemonModuleNames {
		if !defaults.ModuleEnabled(name) {
			t.Fatalf("default selection disabled %q", name)
		}
	}

	bad := []struct {
		name     string
		modules  ModulesConfig
		contains string
	}{
		{"unknown", ModulesConfig{Enabled: []string{"bogus"}}, "not a known module"},
		{"duplicate", ModulesConfig{Enabled: []string{"metrics", "metrics"}}, "duplicated"},
		{"both", ModulesConfig{Enabled: []string{"metrics"}, Disabled: []string{"Metrics"}}, "both enabled and disabled"},
		{"logs requires containers", ModulesConfig{Enabled: []string{"logs"}}, "logs requires containers"},
		{"updates requires containers", ModulesConfig{Enabled: []string{"updates"}}, "updates requires containers"},
		{"compose requires containers", ModulesConfig{Enabled: []string{"compose"}}, "compose requires containers"},
		{"alarms requires metrics", ModulesConfig{Enabled: []string{"alarms", "notifications"}}, "alarms requires metrics"},
		{"alarms requires notifications", ModulesConfig{Enabled: []string{"alarms", "metrics"}}, "alarms requires notifications"},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			d := &Config{Daemon: DaemonConfig{
				ID:                "host-1",
				Transport:         "stdio",
				MetricsInterval:   time.Minute,
				StreamInterval:    time.Second,
				Runtimes:          []string{"java"},
				ProcessesLimit:    50,
				RequestTimeout:    time.Second,
				ScriptTimeout:     time.Second,
				MaxBodyBytes:      1024,
				MaxConcurrentRuns: 1,
				Modules:           tc.modules,
			}}
			err := d.ValidateDaemon()
			if err == nil || !strings.Contains(err.Error(), tc.contains) {
				t.Fatalf("ValidateDaemon error = %v, want %q", err, tc.contains)
			}
		})
	}
	if !(ModulesConfig{Enabled: []string{"autoUpdate"}}).Allows(ModuleSelfUpdate) {
		t.Fatal("autoUpdate alias not recognized")
	}
}
