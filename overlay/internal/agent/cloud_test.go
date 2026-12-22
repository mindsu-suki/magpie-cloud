package agent

import (
	"testing"
	"time"

	"github.com/yetone/magpie/internal/cloudmode"
	"github.com/yetone/magpie/internal/gateway"
)

func TestCloudDirectAgentWiring(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	t.Setenv("HOME", dir)

	err := cloudmode.Save(cloudmode.Config{
		URL:      "https://api.example.com/v1/",
		AdminKey: "sk-admin-xyz",
		AgentKey: "sk-agent-xyz",
	})
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if got := gateway.URL(); got != "https://api.example.com" {
		t.Fatalf("gateway.URL() = %q, want https://api.example.com", got)
	}
	if got := keyAt(gateway.URL()); got != "sk-agent-xyz" {
		t.Fatalf("keyAt = %q, want sk-agent-xyz", got)
	}
	if got := agentKey("claude"); got != "sk-agent-xyz" {
		t.Fatalf("agentKey(claude) = %q, want sk-agent-xyz (must not append -claude)", got)
	}
	if got := keyPathAt(gateway.URL()); got != "" {
		t.Fatalf("keyPathAt = %q, want empty", got)
	}
	if got := keyedAgentURL(gateway.URL(), "cindy"); got != "https://api.example.com" {
		t.Fatalf("keyedAgentURL(cindy) = %q, want https://api.example.com", got)
	}
	if !ourKey("sk-agent-xyz") || !ourKey("sk-admin-xyz") {
		t.Fatalf("ourKey should recognize configured cloud keys")
	}
	if !gatewayKey("sk-agent-xyz") {
		t.Fatalf("gatewayKey should recognize configured cloud key")
	}
	if got := ClientKeyAt("https://api.example.com/v1"); got != "sk-agent-xyz" {
		t.Fatalf("ClientKeyAt = %q, want sk-agent-xyz", got)
	}
	if got := ClientKeyAt("https://evil.example.com/v1"); got == "sk-agent-xyz" {
		t.Fatalf("ClientKeyAt must never leak cloud key to another host")
	}

	// Cloud-only mode skips local-gateway-only proxy / lastSeen drift checks.
	a := &Agent{
		ID:   "codex",
		Name: "Codex",
		viaProxy: func() (bool, bool, string, string) {
			return false, true, "http://127.0.0.1:7890", "HTTP_PROXY"
		},
		Answered: func(time.Time) (time.Time, string, string) {
			return time.Now(), "https://api.example.com", "200 OK"
		},
	}
	if d := a.proxied(Field{Key: "model"}, "gpt-5"); d != nil {
		t.Fatalf("proxied must be nil in cloud mode, got %+v", d)
	}
	if d := a.answeredElsewhere(Field{Key: "model"}, "gpt-5", time.Now().Add(-time.Minute)); d != nil {
		t.Fatalf("answeredElsewhere must be nil in cloud mode, got %+v", d)
	}
}
