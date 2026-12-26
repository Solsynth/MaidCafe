// Command mcc is the MaidCafe CLI. It talks to the local daemon over its Unix
// socket gRPC API and offers colorful human output plus stable JSON for
// machines (MaidKit uses `mcc info --json` instead of reading the daemon's
// config file over SSH).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"runtime/debug"
	"strings"
	"time"

	"src.solsynth.dev/solsynth/maidcafe/internal/config"
	"src.solsynth.dev/solsynth/maidcafe/internal/daemoninfo"
	"src.solsynth.dev/solsynth/maidcafe/internal/daemonpb"
)

const commandTimeout = 8 * time.Second

func main() {
	args := os.Args[1:]
	if len(args) == 0 {
		printUsage()
		os.Exit(2)
	}
	command := args[0]
	var err error
	switch command {
	case "info":
		err = runInfo(args[1:])
	case "notify":
		err = runNotify(args[1:])
	case "health":
		err = runHealth(args[1:])
	case "version", "--version", "-v":
		err = runVersion(args[1:])
	case "help", "--help", "-h":
		printUsage()
		return
	default:
		fmt.Fprintf(os.Stderr, "mcc: unknown command %q\n\n", command)
		printUsage()
		os.Exit(2)
	}
	if err != nil {
		// --json callers still get a structured error on stderr, human callers
		// get a red cross; stdout stays clean for both.
		message := err.Error()
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, newPalette(false).fail(message))
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Fprintf(os.Stderr, `mcc — MaidCafe CLI

Usage:
  mcc <command> [flags]

Commands:
  info      Show the daemon's loaded configuration (add --json for machines)
  notify    Send a push notification through the daemon and the cloud
  health    Check the local daemon and report its version
  version   Print CLI and daemon versions

Common flags:
  --socket PATH   daemon Unix socket (default: daemon.socket from config)
  --config PATH   daemon config file (default: /etc/maidcafe/config.toml)
  --secret VALUE  daemon metrics secret (default: from config or MAIDCAFE_SECRET)
  --json          machine-readable JSON output
  --no-color      disable ANSI colors

Examples:
  mcc info
  mcc info --json
  mcc notify --title "Backup done" --body "The nightly backup finished"
  mcc notify --title "Disk full" --body "Root is at 96%%" --kind daemon.alarm --json
`)
}

func addCommonFlags(fs *flag.FlagSet, flags *commonFlags) {
	fs.StringVar(&flags.config, "config", "", "daemon config file path")
	fs.StringVar(&flags.socket, "socket", "", "daemon Unix socket path")
	fs.StringVar(&flags.secret, "secret", "", "daemon metrics secret")
	fs.BoolVar(&flags.json, "json", false, "output JSON")
	fs.BoolVar(&flags.noColor, "no-color", false, "disable ANSI colors")
}

// ---- info ----

func runInfo(args []string) error {
	fs := flag.NewFlagSet("info", flag.ContinueOnError)
	var flags commonFlags
	addCommonFlags(fs, &flags)
	if err := fs.Parse(args); err != nil {
		return err
	}
	pal := newPalette(flags.noColor || flags.json)
	socketPath, secret, _, configPath := resolveConnection(flags)

	doc, err := fetchInfo(socketPath, secret)
	if err != nil {
		// No daemon reachable: fall back to loading the config file so
		// `mcc info` still answers when the service is stopped.
		loaded, loadErr := config.Load(configPath)
		if loadErr != nil {
			return fmt.Errorf("cannot reach daemon (%v) and cannot load %s: %w", grpcErrorMessage(err), configPath, loadErr)
		}
		fallback := daemoninfo.Build(
			configPath,
			loaded.Daemon,
			loaded.Daemon.Modules.ActiveModules(),
			loaded.Daemon.Socket,
		)
		fallback.Source = "file"
		doc = &fallback
	}
	if flags.json {
		return prettyJSON(doc)
	}
	printInfo(pal, doc)
	return nil
}

func fetchInfo(socketPath, secret string) (*daemoninfo.Document, error) {
	conn, err := dial(socketPath)
	if err != nil {
		return nil, err
	}
	defer conn.close()
	ctx, cancel := authContext(context.Background(), secret, commandTimeout)
	defer cancel()
	response, err := conn.client.Info(ctx, &daemonpb.InfoRequest{})
	if err != nil {
		return nil, err
	}
	var doc daemoninfo.Document
	if err := json.Unmarshal(response.GetJson(), &doc); err != nil {
		return nil, fmt.Errorf("decode daemon info: %w", err)
	}
	if doc.Source == "" {
		doc.Source = "daemon"
	}
	return &doc, nil
}

func printInfo(pal palette, doc *daemoninfo.Document) {
	source := doc.Source
	if source == "" {
		source = "daemon"
	}
	fmt.Printf("%s %s %s\n\n", pal.bold(pal.cyan("MaidCafe daemon info")), pal.dim("·"), pal.dim(source+" · "+doc.Path))
	if doc.ConfigError != "" {
		fmt.Println(pal.warn("config file not readable: " + doc.ConfigError))
	}
	loaded := doc.Loaded

	fmt.Println(pal.heading("Identity"))
	fmt.Println(pal.field("id", pal.bold(doc.ID)))
	fmt.Println(pal.field("version", doc.Version))
	fmt.Println(pal.field("transport", doc.Transport))
	fmt.Println(pal.field("listen", doc.Listen))
	fmt.Println(pal.field("socket", doc.Socket))
	fmt.Println(pal.field("active modules", strings.Join(doc.ActiveModules, ", ")))
	fmt.Println()

	fmt.Println(pal.heading("Cloud"))
	fmt.Println(pal.field("cloud url", stringValue(loaded, "cloudUrl")))
	fmt.Println(pal.field("cloud transport", stringValue(loaded, "cloudTransport")))
	fmt.Println(pal.field("cloud secret", secretState(stringValue(loaded, "cloudSecret"))))
	fmt.Println(pal.field("metrics secret", secretState(stringValue(loaded, "metricsSecret"))))
	fmt.Println(pal.field("logs upload", boolWord(boolValue(loaded, "logsUploadEnabled"))))
	fmt.Println(pal.field("status upload", boolWord(boolValue(loaded, "statusUploadEnabled"))))
	fmt.Println()

	fmt.Println(pal.heading("Collection"))
	for _, entry := range [][2]string{
		{"metricsInterval", "metrics interval"},
		{"streamInterval", "stream interval"},
		{"containersInterval", "containers interval"},
		{"imagesInterval", "images interval"},
		{"processesInterval", "processes interval"},
		{"systemdInterval", "systemd interval"},
		{"runtimesInterval", "runtimes interval"},
		{"databaseMetricsInterval", "database interval"},
		{"logsInterval", "logs interval"},
		{"updateCheckInterval", "update check"},
		{"logsUploadInterval", "logs upload"},
	} {
		if value := durationValue(loaded, entry[0]); value != "" {
			fmt.Println(pal.field(entry[1], value))
		}
	}
	fmt.Println()

	fmt.Println(pal.heading("Limits"))
	fmt.Println(pal.field("processes limit", intValue(loaded, "processesLimit")))
	fmt.Println(pal.field("max body bytes", intValue(loaded, "maxBodyBytes")))
	fmt.Println(pal.field("max concurrent", intValue(loaded, "maxConcurrentRuns")))
	fmt.Println(pal.field("script timeout", durationValue(loaded, "scriptTimeout")))
	fmt.Println(pal.field("slow op timeout", durationValue(loaded, "slowOpTimeout")))
	fmt.Println(pal.field("request timeout", durationValue(loaded, "requestTimeout")))
	fmt.Println()

	fmt.Println(pal.heading("Modules"))
	fmt.Println(pal.field("terminal", moduleLine(loaded, "terminal", "shells")))
	fmt.Println(pal.field("files", moduleLine(loaded, "files", "roots")))
	fmt.Println(pal.field("agent", moduleLine(loaded, "agent", "allowedAgents")))
	fmt.Println(pal.field("runtimes", strings.Join(stringSliceValue(loaded, "runtimes"), ", ")))
	fmt.Println(pal.field("watched processes", strings.Join(stringSliceValue(loaded, "watchedProcesses"), ", ")))
	fmt.Println()

	fmt.Println(pal.heading("Configured"))
	fmt.Println(pal.field("actions", fmt.Sprintf("%d", len(doc.ActionConfigs))))
	fmt.Println(pal.field("alarms", fmt.Sprintf("%d", len(doc.AlarmConfigs))))
	fmt.Println(pal.field("jobs", fmt.Sprintf("%d", len(doc.JobConfigs))))
	fmt.Println(pal.field("log alerts", fmt.Sprintf("%d", len(doc.LogAlertConfigs))))
	fmt.Println(pal.field("action scripts", fmt.Sprintf("%d", len(doc.Scripts))))
}

func moduleLine(loaded map[string]any, key, listKey string) string {
	section := mapValue(loaded, key)
	if section == nil {
		return "not configured"
	}
	enabled := boolValue(section, "enabled")
	state := "disabled"
	if enabled {
		state = palStateOn
	}
	items, _ := section[listKey].([]any)
	if len(items) > 0 {
		return fmt.Sprintf("%s (%d %s)", state, len(items), listKey)
	}
	return state
}

const palStateOn = "enabled"

func boolWord(value bool) string {
	if value {
		return "enabled"
	}
	return "disabled"
}

// ---- notify ----

func runNotify(args []string) error {
	fs := flag.NewFlagSet("notify", flag.ContinueOnError)
	var flags commonFlags
	addCommonFlags(fs, &flags)
	title := fs.String("title", "", "notification title (required)")
	subtitle := fs.String("subtitle", "", "notification subtitle")
	body := fs.String("body", "", "notification body (required)")
	kind := fs.String("kind", "daemon.notification", "notification kind")
	metadata := fs.String("metadata", "", "extra metadata as a JSON object")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pal := newPalette(flags.noColor || flags.json)
	socketPath, secret, _, _ := resolveConnection(flags)
	titleText := strings.TrimSpace(*title)
	bodyText := strings.TrimSpace(*body)
	if titleText == "" || bodyText == "" {
		return errors.New("--title and --body are required")
	}
	if len(bodyText) > 4096 {
		return errors.New("--body must be at most 4096 bytes")
	}
	kindText := strings.TrimSpace(*kind)
	if kindText == "" {
		kindText = "daemon.notification"
	}
	var metadataJSON []byte
	if strings.TrimSpace(*metadata) != "" {
		var object map[string]any
		if err := json.Unmarshal([]byte(*metadata), &object); err != nil {
			return fmt.Errorf("--metadata must be a JSON object: %w", err)
		}
		metadataJSON = []byte(*metadata)
	}
	conn, err := dial(socketPath)
	if err != nil {
		return err
	}
	defer conn.close()
	ctx, cancel := authContext(context.Background(), secret, commandTimeout)
	defer cancel()
	_, err = conn.client.Notify(ctx, &daemonpb.NotifyRequest{
		Kind:         kindText,
		Title:        titleText,
		Subtitle:     strings.TrimSpace(*subtitle),
		Body:         bodyText,
		MetadataJson: metadataJSON,
	})
	if err != nil {
		return fmt.Errorf("send notification: %s", grpcErrorMessage(err))
	}
	if flags.json {
		return prettyJSON(map[string]any{
			"ok":       true,
			"kind":     kindText,
			"title":    titleText,
			"subtitle": strings.TrimSpace(*subtitle),
		})
	}
	fmt.Println(pal.ok("notification sent"))
	fmt.Println(pal.field("kind", kindText))
	fmt.Println(pal.field("title", pal.bold(titleText)))
	if subtitleText := strings.TrimSpace(*subtitle); subtitleText != "" {
		fmt.Println(pal.field("subtitle", subtitleText))
	}
	fmt.Println(pal.field("body", bodyText))
	return nil
}

// ---- health ----

func runHealth(args []string) error {
	fs := flag.NewFlagSet("health", flag.ContinueOnError)
	var flags commonFlags
	addCommonFlags(fs, &flags)
	if err := fs.Parse(args); err != nil {
		return err
	}
	pal := newPalette(flags.noColor || flags.json)
	socketPath, secret, _, _ := resolveConnection(flags)
	conn, err := dial(socketPath)
	if err != nil {
		return err
	}
	defer conn.close()
	ctx, cancel := authContext(context.Background(), secret, commandTimeout)
	defer cancel()
	response, err := conn.client.Health(ctx, &daemonpb.Empty{})
	if err != nil {
		return fmt.Errorf("daemon unhealthy: %s", grpcErrorMessage(err))
	}
	payload := map[string]any{
		"ok":        response.GetOk(),
		"mode":      response.GetMode(),
		"id":        response.GetId(),
		"version":   response.GetVersion(),
		"transport": response.GetTransport(),
		"socket":    socketPath,
	}
	if flags.json {
		return prettyJSON(payload)
	}
	fmt.Println(pal.ok("daemon is healthy"))
	fmt.Println(pal.field("id", response.GetId()))
	fmt.Println(pal.field("version", response.GetVersion()))
	fmt.Println(pal.field("transport", response.GetTransport()))
	fmt.Println(pal.field("socket", socketPath))
	return nil
}

// ---- version ----

func runVersion(args []string) error {
	fs := flag.NewFlagSet("version", flag.ContinueOnError)
	var flags commonFlags
	addCommonFlags(fs, &flags)
	if err := fs.Parse(args); err != nil {
		return err
	}
	version := buildVersion()
	socketPath, secret, _, _ := resolveConnection(flags)
	daemonVersion := ""
	if conn, err := dial(socketPath); err == nil {
		defer conn.close()
		ctx, cancel := authContext(context.Background(), secret, 2*time.Second)
		if response, callErr := conn.client.Health(ctx, &daemonpb.Empty{}); callErr == nil {
			daemonVersion = response.GetVersion()
		}
		cancel()
	}
	if flags.json {
		return prettyJSON(map[string]any{
			"mcc":          version,
			"daemon":       daemonVersion,
			"daemon_found": daemonVersion != "",
		})
	}
	fmt.Printf("mcc %s\n", version)
	if daemonVersion != "" {
		fmt.Printf("daemon %s\n", daemonVersion)
	} else {
		fmt.Println(newPalette(flags.noColor).dim("daemon not reachable"))
	}
	return nil
}

func buildVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}

// ---- value helpers ----

func mapValue(m map[string]any, key string) map[string]any {
	if m == nil {
		return nil
	}
	if value, ok := m[key].(map[string]any); ok {
		return value
	}
	return nil
}

func stringValue(m map[string]any, key string) string {
	if value, ok := m[key].(string); ok {
		return value
	}
	return ""
}

func boolValue(m map[string]any, key string) bool {
	if value, ok := m[key].(bool); ok {
		return value
	}
	return false
}

func intValue(m map[string]any, key string) string {
	switch value := m[key].(type) {
	case float64:
		return fmt.Sprintf("%.0f", value)
	case int:
		return fmt.Sprintf("%d", value)
	case int64:
		return fmt.Sprintf("%d", value)
	case uint64:
		return fmt.Sprintf("%d", value)
	case json.Number:
		return value.String()
	}
	return ""
}

func durationValue(m map[string]any, key string) string {
	switch value := m[key].(type) {
	case string:
		if parsed, err := time.ParseDuration(value); err == nil {
			return parsed.String()
		}
		return value
	case float64:
		return time.Duration(int64(value)).String()
	case int64:
		return time.Duration(value).String()
	case int:
		return time.Duration(value).String()
	}
	return ""
}

func stringSliceValue(m map[string]any, key string) []string {
	switch value := m[key].(type) {
	case []string:
		return value
	case []any:
		out := make([]string, 0, len(value))
		for _, item := range value {
			out = append(out, fmt.Sprint(item))
		}
		return out
	}
	return nil
}
