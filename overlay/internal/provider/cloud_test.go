package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yetone/magpie/internal/cloudmode"
)

func TestCloudSyncAndCatalogInjection(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	t.Setenv("HOME", dir)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("expected GET, got %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer sk-test-admin" && r.Header.Get("Authorization") != "Bearer sk-test-agent" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{
						"id":                "auto/gpt-6.3-astra",
						"display_name":      "GPT-6.3 Astra",
						"owned_by":          "sub2api",
						"context_window":    1050000,
						"max_output_tokens": 128000,
						"reasoning":         true,
						"reasoning_levels":  []string{"low", "high"},
						"modalities":        map[string]any{"input": []string{"text", "image"}, "output": []string{"text"}},
					},
					{
						"id":              "copilot/claude-sonnet-5",
						"display_name":    "Claude Sonnet 5",
						"owned_by":        "copilot",
						"context_window":  200000,
						"max_output_tokens": 64000,
					},
				},
			})
		case "/v1/magpie/admin/providers":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"providers": []map[string]any{
					{"id": "copilot", "name": "Copilot", "icon": "githubcopilot"},
					{"id": "sub2api", "name": "Sub2API", "icon": "openai"},
				},
				"gateway": map[string]any{
					"groups": []map[string]any{
						{"id": "auto/gpt-6.3-astra", "name": "GPT-6.3 Astra", "icons": []string{"openai"}, "members": []string{"sub2api/gpt-6.3-astra"}},
					},
				},
			})
		case "/v1/magpie/admin/routing-groups":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"groups": []map[string]any{
					{"id": "gpt-6.3-astra", "ref": "auto/gpt-6.3-astra", "name": "GPT-6.3 Astra", "icons": []string{"openai"}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	if err := cloudmode.Save(cloudmode.Config{URL: srv.URL, AdminKey: "sk-test-admin", AgentKey: "sk-test-agent"}); err != nil {
		t.Fatalf("cloudmode.Save: %v", err)
	}
	defer ResetCloudCatalog()

	counts, err := SyncCloudNow(context.Background())
	if err != nil {
		t.Fatalf("SyncCloudNow: %v", err)
	}
	if counts.Models != 2 || counts.Providers != 2 || counts.Groups != 1 {
		t.Fatalf("unexpected counts: %+v", counts)
	}
	cat := Catalog()
	if len(cat) != 2 {
		t.Fatalf("Catalog() len = %d, want 2: %+v", len(cat), cat)
	}
	if cat[0].ID != "auto/gpt-6.3-astra" || cat[0].Group != "auto/gpt-6.3-astra" {
		t.Fatalf("expected group first, got %+v", cat[0])
	}
	if cat[1].ID != "copilot/claude-sonnet-5" || cat[1].Model != "claude-sonnet-5" {
		t.Fatalf("unexpected model entry: %+v", cat[1])
	}
	if p, model, ok := Resolve("copilot/claude-sonnet-5"); !ok || p.ID != "copilot" || model != "claude-sonnet-5" {
		t.Fatalf("Resolve failed: ok=%v p=%+v model=%q", ok, p, model)
	}
}
