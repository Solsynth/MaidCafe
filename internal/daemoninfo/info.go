// Package daemoninfo builds the loaded-configuration document shared by the
// daemon's Info gRPC method and the mcc CLI. It reports the effective daemon
// configuration together with the raw config and fragment files the daemon
// loads, so a client (MaidKit) can show what is actually active without
// reading /etc/maidcafe/config.toml itself.
package daemoninfo

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	"src.solsynth.dev/solsynth/maidcafe/internal/config"
)

// Document is the JSON shape returned by `mcc info --json` and the daemon's
// Info RPC. Field names are camelCase so MaidKit can consume them directly.
type Document struct {
	OK            bool     `json:"ok"`
	GeneratedAt   string   `json:"generatedAt"`
	Source        string   `json:"source,omitempty"`
	Path          string   `json:"path"`
	ConfigError   string   `json:"configError,omitempty"`
	ID            string   `json:"id"`
	Version       string   `json:"version"`
	Transport     string   `json:"transport"`
	Listen        string   `json:"listen"`
	Socket        string   `json:"socket"`
	ActiveModules []string `json:"activeModules"`
	// DaemonSection is the [daemon] section (and legacy inline
	// [[daemon.actions]] blocks) extracted the same way the SSH reader did.
	DaemonSection string `json:"daemonSection"`
	// ConfigText is the raw config file text, for patch-based editors.
	ConfigText string `json:"configText"`
	// Loaded is the effective configuration after defaults, fragments and
	// hot-reloadable overrides, keyed by the TOML/mapstructure field names.
	Loaded          map[string]any    `json:"loaded"`
	ActionConfigs   map[string]string `json:"actionConfigs"`
	AlarmConfigs    map[string]string `json:"alarmConfigs"`
	JobConfigs      map[string]string `json:"jobConfigs"`
	LogAlertConfigs map[string]string `json:"logAlertConfigs"`
	Scripts         map[string]string `json:"scripts"`
}

// Build assembles the info document for [cfg] read from [path]. activeModules
// and socket are supplied by the caller because they are startup/runtime
// properties rather than part of the loaded file alone.
func Build(path string, cfg config.DaemonConfig, activeModules []string, socket string) Document {
	doc := Document{
		OK:              true,
		GeneratedAt:     time.Now().UTC().Format(time.RFC3339Nano),
		Path:            path,
		ID:              cfg.ID,
		Version:         cfg.Version,
		Transport:       cfg.Transport,
		Listen:          cfg.Listen,
		Socket:          socket,
		ActiveModules:   append([]string(nil), activeModules...),
		ActionConfigs:   map[string]string{},
		AlarmConfigs:    map[string]string{},
		JobConfigs:      map[string]string{},
		LogAlertConfigs: map[string]string{},
		Scripts:         map[string]string{},
		Loaded:          EffectiveMap(cfg),
	}
	if raw, err := os.ReadFile(path); err == nil {
		doc.ConfigText = string(raw)
		doc.DaemonSection = ExtractDaemonSection(string(raw))
	} else if path != "" {
		doc.ConfigError = err.Error()
	}
	doc.ActionConfigs = readFragments(cfg.ActionsDir, ".toml")
	doc.AlarmConfigs = readFragments(cfg.AlarmsDir, ".toml")
	doc.JobConfigs = readFragments(cfg.JobsDir, ".toml")
	doc.LogAlertConfigs = readFragments(cfg.LogAlertsDir, ".toml")
	doc.Scripts = readFragments(cfg.ActionsDir, ".sh")
	return doc
}

// EffectiveMap converts the effective daemon configuration to a JSON-friendly
// map keyed by its mapstructure (camelCase TOML) field names. Durations become
// their string form so the JSON reads like the TOML config rather than
// nanosecond counts, and nested sections (terminal, files, agent, actions,
// ...) keep their tag names instead of Go struct field names.
func EffectiveMap(cfg config.DaemonConfig) map[string]any {
	converted, ok := jsonValue(reflect.ValueOf(cfg)).(map[string]any)
	if !ok {
		return map[string]any{}
	}
	return converted
}

var durationType = reflect.TypeOf(time.Duration(0))

func jsonValue(value reflect.Value) any {
	if !value.IsValid() {
		return nil
	}
	for value.Kind() == reflect.Interface || value.Kind() == reflect.Pointer {
		if value.IsNil() {
			return nil
		}
		value = value.Elem()
	}
	if value.Type() == durationType {
		return time.Duration(value.Int()).String()
	}
	switch value.Kind() {
	case reflect.Struct:
		if value.Type() == reflect.TypeOf(time.Time{}) {
			return value.Interface().(time.Time).Format(time.RFC3339Nano)
		}
		out := make(map[string]any, value.NumField())
		typ := value.Type()
		for i := 0; i < value.NumField(); i++ {
			field := typ.Field(i)
			if field.PkgPath != "" {
				continue
			}
			name := field.Name
			if tag := field.Tag.Get("mapstructure"); tag != "" {
				parts := strings.Split(tag, ",")
				if parts[0] == "-" {
					continue
				}
				if parts[0] != "" {
					name = parts[0]
				}
			}
			out[name] = jsonValue(value.Field(i))
		}
		return out
	case reflect.Slice, reflect.Array:
		if value.Kind() == reflect.Slice && value.IsNil() {
			return []any{}
		}
		out := make([]any, 0, value.Len())
		for i := 0; i < value.Len(); i++ {
			out = append(out, jsonValue(value.Index(i)))
		}
		return out
	case reflect.Map:
		if value.IsNil() {
			return map[string]any{}
		}
		out := make(map[string]any, value.Len())
		iter := value.MapRange()
		for iter.Next() {
			out[fmt.Sprint(iter.Key().Interface())] = jsonValue(iter.Value())
		}
		return out
	case reflect.String:
		return value.String()
	case reflect.Bool:
		return value.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return value.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return value.Uint()
	case reflect.Float32, reflect.Float64:
		return value.Float()
	}
	return value.Interface()
}

// ExtractDaemonSection mirrors the shell awk filter MaidKit historically ran:
// it keeps the [daemon] section and legacy [[daemon.actions]] blocks, and
// stops at the next table header.
func ExtractDaemonSection(text string) string {
	var out []string
	section := ""
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[[") && strings.HasSuffix(trimmed, "]]") {
			if section == "daemon" && trimmed == "[[daemon.actions]]" {
				section = "actions"
				continue
			}
			if section == "daemon" || section == "actions" {
				section = ""
			}
		} else if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			if trimmed == "[daemon]" {
				section = "daemon"
				continue
			}
			if section == "daemon" || section == "actions" {
				section = ""
			}
		}
		if section == "daemon" || section == "actions" {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// readFragments reads `<dir>/*<ext>` (one level) keyed by base name without
// the extension. Missing directories yield an empty map.
func readFragments(dir, ext string) map[string]string {
	out := map[string]string{}
	if strings.TrimSpace(dir) == "" {
		return out
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return out
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ext) {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	for _, name := range names {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		out[strings.TrimSuffix(name, ext)] = string(raw)
	}
	return out
}
