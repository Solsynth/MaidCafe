package config

import (
	"testing"
	"time"
)

func TestValidateAgent(t *testing.T) {
	if err := validateAgent(AgentConfig{MaxSessions: AgentMaxSessionsLimit + 1}); err == nil {
		t.Fatal("maxSessions over limit accepted")
	}
	if err := validateAgent(AgentConfig{CaptureInterval: time.Millisecond}); err == nil {
		t.Fatal("too-fast capture interval accepted")
	}
	if err := validateAgent(AgentConfig{Cwd: "relative"}); err == nil {
		t.Fatal("relative cwd accepted")
	}
	if err := validateAgent(AgentConfig{Secret: "has space"}); err == nil {
		t.Fatal("secret with whitespace accepted")
	}
	if err := validateAgent(AgentConfig{AllowedAgents: []string{"Bad"}}); err == nil {
		t.Fatal("invalid agent id accepted")
	}
	if err := validateAgent(AgentConfig{AllowedAgents: []string{"omp", "omp"}}); err == nil {
		t.Fatal("duplicate agent id accepted")
	}
	if err := validateAgent(AgentConfig{AllowedAgents: []string{"codex", "claude", "antigravity", "opencode", "pi", "omp"}, MaxSessions: 4, CaptureInterval: 300 * time.Millisecond}); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
}
