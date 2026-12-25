package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/cloudmode"
	"github.com/yetone/magpie/internal/edit"
	"github.com/yetone/magpie/internal/gateway"
	"github.com/yetone/magpie/internal/provider"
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

func TestClaudeDisconnectIgnoresStaleGroupAndUnroutedTiersInConnectWas(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"auto/kimi-k3.2-flash","display_name":"Kimi K3.2 Flash","owned_by":"moonshot","context_window":1050000,"max_output_tokens":128000}]}`))
		case "/v1/magpie/admin/providers":
			_, _ = w.Write([]byte(`{"providers":[{"id":"moonshot","name":"Moonshot"}],"gateway":{"groups":[{"id":"auto/kimi-k3.2-flash","name":"Kimi K3.2 Flash","members":["moonshot/kimi-k3.2-flash"]}]}}`))
		case "/v1/magpie/admin/routing-groups":
			_, _ = w.Write([]byte(`{"groups":[{"id":"auto-kimi-k3-2-flash","ref":"auto/kimi-k3.2-flash","name":"Kimi K3.2 Flash"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	if err := cloudmode.Save(cloudmode.Config{
		URL:      srv.URL,
		AdminKey: "sk-admin-xyz",
		AgentKey: "sk-agent-xyz",
	}); err != nil {
		t.Fatalf("cloudmode.Save: %v", err)
	}
	t.Cleanup(provider.ResetCloudCatalog)
	if _, err := provider.SyncCloudNow(context.Background()); err != nil {
		t.Fatalf("SyncCloudNow: %v", err)
	}

	settingsPath := filepath.Join(dir, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o755); err != nil {
		t.Fatalf("mkdir .claude: %v", err)
	}
	if err := os.WriteFile(settingsPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("write settings.json: %v", err)
	}

	a := claude(dir)

	// 1. Stale deleted routing group (auto/qwen4-max[1m]) in claude.connect.was
	//    must be treated as magpie state by wasOn() so Disconnect succeeds instead
	//    of failing with "opus: pick a model through magpie for Claude Code first".
	if err := a.Apply("model", "auto/kimi-k3.2-flash[1m]"); err != nil {
		t.Fatalf("Apply model: %v", err)
	}
	if !a.Wired() {
		t.Fatal("expected claude to be wired after Apply")
	}
	stash(map[string]string{
		"claude.connect.was": `{"model":"auto/qwen4-max[1m]","opus":"auto/qwen4-max[1m]","sonnet":"auto/qwen4-max[1m]"}`,
	})
	if was := a.wasOn(); was != nil {
		t.Fatalf("wasOn() with deleted auto/ routing group = %v, want nil", was)
	}
	if err := a.Disconnect(); err != nil {
		t.Fatalf("Disconnect with stale deleted routing group in connect.was failed: %v", err)
	}
	if a.Wired() {
		t.Fatal("expected claude to be unwired after Disconnect")
	}
	if u, _ := edit.GetJSON(settingsPath, "env.ANTHROPIC_BASE_URL"); u != "" {
		t.Fatalf("ANTHROPIC_BASE_URL still set after Disconnect: %q", u)
	}
	if m, _ := edit.GetJSON(settingsPath, "model"); m != "" {
		t.Fatalf("model still set after Disconnect: %q", m)
	}
	if got := unstashPeek("claude.connect.was"); got != "" {
		t.Fatalf("claude.connect.was should be cleared after Disconnect, got %q", got)
	}
	if _, err := a.ConnectHow(); err != nil {
		t.Fatalf("ConnectHow after Disconnect failed: %v", err)
	}
	if !a.Wired() {
		t.Fatal("expected claude to reconnect cleanly after Disconnect")
	}

	// 2. Stale deleted non-group provider model in secondary routed-only fields
	//    (opus/sonnet) of claude.connect.was must not break Disconnect after Unwire.
	stash(map[string]string{
		"claude.connect.was": `{"model":"claude-opus-4-6","opus":"removed-provider/claude-opus-5.5","sonnet":"removed-provider/claude-sonnet-5.5"}`,
	})
	if err := a.Disconnect(); err != nil {
		t.Fatalf("Disconnect with unrouted tier values in connect.was failed: %v", err)
	}
	if a.Wired() {
		t.Fatal("expected claude to be unwired after Disconnect (case 2)")
	}
	if m, _ := edit.GetJSON(settingsPath, "model"); m != "claude-opus-4-6" {
		t.Fatalf("user's own model = %q, want claude-opus-4-6", m)
	}
	if o, _ := edit.GetJSON(settingsPath, "env.ANTHROPIC_DEFAULT_OPUS_MODEL"); o != "" {
		t.Fatalf("opus env must stay empty after Disconnect, got %q", o)
	}

	// 3. Active settings.json pointing to a deleted routing group without an
	//    applied.json record still reads as Wired (so Pick does not poison
	//    claude.connect.was) and Disconnect clears the stale group cleanly.
	if err := os.WriteFile(settingsPath, []byte(`{"model":"auto/qwen4-max[1m]","env":{"ANTHROPIC_BASE_URL":"`+srv.URL+`","ANTHROPIC_AUTH_TOKEN":"sk-agent-xyz"}}`+"\n"), 0o600); err != nil {
		t.Fatalf("write stale-group settings.json: %v", err)
	}
	a.forgetSetUp()
	if !a.Wired() {
		t.Fatal("expected claude routed on deleted auto/ group to still read as Wired")
	}
	if err := a.Pick("model", "auto/kimi-k3.2-flash[1m]"); err != nil {
		t.Fatalf("Pick over deleted active routing group failed: %v", err)
	}
	if got := unstashPeek("claude.connect.was"); got != "" {
		t.Fatalf("Pick over already-routed deleted group must not stash connect.was, got %q", got)
	}
	if err := os.WriteFile(settingsPath, []byte(`{"model":"auto/qwen4-max[1m]","env":{"ANTHROPIC_BASE_URL":"`+srv.URL+`","ANTHROPIC_AUTH_TOKEN":"sk-agent-xyz"}}`+"\n"), 0o600); err != nil {
		t.Fatalf("rewrite stale-group settings.json: %v", err)
	}
	a.forgetSetUp()
	if err := a.Disconnect(); err != nil {
		t.Fatalf("Disconnect on deleted active routing group failed: %v", err)
	}
	if m, _ := edit.GetJSON(settingsPath, "model"); m != "" {
		t.Fatalf("deleted routing group model left in settings.json: %q", m)
	}
}
