package config

import (
	"fmt"
	"strings"
)

// Daemon feature modules.
//
// Modules are the outer feature gate: a disabled module mounts no routes, starts
// no collector or background loop and publishes no module-specific events.
// Existing opt-in settings (daemon.terminal.enabled, daemon.files.enabled,
// daemon.agent.enabled, daemon.autoUpdate.enabled, ...) remain the inner policy
// switch and can be hot-reloaded. Module selection itself is fixed at startup,
// so changing it takes a daemon restart.
const (
	ModuleConfig        = "config"
	ModuleMetrics       = "metrics"
	ModuleStream        = "stream"
	ModuleContainers    = "containers"
	ModuleImages        = "images"
	ModuleProcesses     = "processes"
	ModuleSystemd       = "systemd"
	ModuleRuntimes      = "runtimes"
	ModuleDatabase      = "database"
	ModuleLogs          = "logs"
	ModuleUpdates       = "updates"
	ModuleWebhooks      = "webhooks"
	ModuleAudit         = "audit"
	ModuleJobs          = "jobs"
	ModuleAlarms        = "alarms"
	ModuleOperations    = "operations"
	ModuleCompose       = "compose"
	ModuleNotifications = "notifications"
	ModuleTerminal      = "terminal"
	ModuleFiles         = "files"
	ModuleAgent         = "agent"
	ModuleSelfUpdate    = "selfUpdate"
)

// DaemonModuleNames is the ordered module catalog used by validation, docs and
// API surfaces.
var DaemonModuleNames = []string{
	ModuleConfig,
	ModuleMetrics,
	ModuleStream,
	ModuleContainers,
	ModuleImages,
	ModuleProcesses,
	ModuleSystemd,
	ModuleRuntimes,
	ModuleDatabase,
	ModuleLogs,
	ModuleUpdates,
	ModuleWebhooks,
	ModuleAudit,
	ModuleJobs,
	ModuleAlarms,
	ModuleOperations,
	ModuleCompose,
	ModuleNotifications,
	ModuleTerminal,
	ModuleFiles,
	ModuleAgent,
	ModuleSelfUpdate,
}

var daemonModuleAliases = map[string]string{
	"config":        ModuleConfig,
	"metrics":       ModuleMetrics,
	"stream":        ModuleStream,
	"containers":    ModuleContainers,
	"images":        ModuleImages,
	"processes":     ModuleProcesses,
	"systemd":       ModuleSystemd,
	"runtimes":      ModuleRuntimes,
	"database":      ModuleDatabase,
	"logs":          ModuleLogs,
	"updates":       ModuleUpdates,
	"webhooks":      ModuleWebhooks,
	"audit":         ModuleAudit,
	"jobs":          ModuleJobs,
	"alarms":        ModuleAlarms,
	"operations":    ModuleOperations,
	"compose":       ModuleCompose,
	"notifications": ModuleNotifications,
	"terminal":      ModuleTerminal,
	"files":         ModuleFiles,
	"agent":         ModuleAgent,
	"selfupdate":    ModuleSelfUpdate,
	"autoupdate":    ModuleSelfUpdate,
	"auto-update":   ModuleSelfUpdate,
	"self-update":   ModuleSelfUpdate,
}

// ModulesConfig selects daemon feature modules. An empty Enabled list selects
// every built-in module (the backwards-compatible default); an explicit list
// opts in only those modules. Disabled removes modules after Enabled is
// applied. Existing per-module [daemon.*] enabled flags still apply inside a
// selected module.
type ModulesConfig struct {
	Enabled  []string `mapstructure:"enabled"`
	Disabled []string `mapstructure:"disabled"`
}

// CanonicalModuleName resolves a configured module name (case-insensitive,
// with a few aliases) to the canonical catalog name.
func CanonicalModuleName(raw string) (string, bool) {
	name, ok := daemonModuleAliases[strings.ToLower(strings.TrimSpace(raw))]
	return name, ok
}

// Allows reports whether the module selection permits [name]. It checks only
// the module gate; a module's own enabled policy is evaluated separately.
func (m ModulesConfig) Allows(name string) bool {
	canonical, ok := CanonicalModuleName(name)
	if !ok {
		return false
	}
	explicit := len(m.Enabled) > 0
	if explicit {
		found := false
		for _, raw := range m.Enabled {
			if selected, ok := CanonicalModuleName(raw); ok && selected == canonical {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	for _, raw := range m.Disabled {
		if selected, ok := CanonicalModuleName(raw); ok && selected == canonical {
			return false
		}
	}
	return true
}

// Explicit reports whether the operator configured module selection rather
// than inheriting the default "all modules" behavior.
func (m ModulesConfig) Explicit() bool {
	return len(m.Enabled) > 0 || len(m.Disabled) > 0
}

// ActiveModules lists the canonical module names permitted by this selection.
func (m ModulesConfig) ActiveModules() []string {
	out := make([]string, 0, len(DaemonModuleNames))
	for _, name := range DaemonModuleNames {
		if m.Allows(name) {
			out = append(out, name)
		}
	}
	return out
}

// ModuleEnabled reports whether the module gate permits [name] for this
// daemon configuration.
func (c DaemonConfig) ModuleEnabled(name string) bool {
	return c.Modules.Allows(name)
}

func validateModules(m ModulesConfig) error {
	checkList := func(field string, raw []string) (map[string]struct{}, error) {
		seen := make(map[string]struct{}, len(raw))
		for i, item := range raw {
			canonical, ok := CanonicalModuleName(item)
			if !ok {
				return nil, fmt.Errorf("daemon.modules.%s[%d] %q is not a known module (%s)", field, i, item, strings.Join(DaemonModuleNames, ", "))
			}
			if _, dup := seen[canonical]; dup {
				return nil, fmt.Errorf("daemon.modules.%s[%d] %q is duplicated", field, i, canonical)
			}
			seen[canonical] = struct{}{}
		}
		return seen, nil
	}
	enabled, err := checkList("enabled", m.Enabled)
	if err != nil {
		return err
	}
	disabled, err := checkList("disabled", m.Disabled)
	if err != nil {
		return err
	}
	for name := range enabled {
		if _, both := disabled[name]; both {
			return fmt.Errorf("daemon.modules %q cannot be both enabled and disabled", name)
		}
	}
	requires := map[string][]string{
		ModuleLogs:    {ModuleContainers},
		ModuleUpdates: {ModuleContainers},
		ModuleCompose: {ModuleContainers},
		ModuleAlarms:  {ModuleMetrics, ModuleNotifications},
	}
	for module, deps := range requires {
		if !m.Allows(module) {
			continue
		}
		for _, dep := range deps {
			if !m.Allows(dep) {
				return fmt.Errorf("daemon.modules: %s requires %s", module, dep)
			}
		}
	}
	return nil
}
