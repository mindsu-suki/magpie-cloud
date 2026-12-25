package library

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yetone/magpie/internal/cloudmode"
)

func TestSyncCloudLibraryMergesAndRespectsETag(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	t.Setenv("HOME", dir)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("expected GET, got %s", r.Method)
		}
		if r.URL.Path != "/v1/magpie/library" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer sk-admin-test" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		hits.Add(1)
		if r.Header.Get("If-None-Match") == `"lib-v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"lib-v1"`)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"noAgents": true,
			"instructions": map[string]any{
				"agents": []string{},
				"sets": []map[string]any{
					{"id": "team", "name": "Team Rules", "on": true},
				},
				"each": true,
			},
			"texts": map[string]string{
				"team": "Always write concise Go code.",
			},
			"skills": []map[string]any{
				{
					"name":   "cloud-demo",
					"agents": []string{},
					"files": map[string]string{
						"SKILL.md": "LS0tCm5hbWU6IGNsb3VkLWRlbW8KZGVzY3JpcHRpb246IGRlbW8KLS0tCkhlbGxvIGZyb20gY2xvdWQuCg==",
					},
				},
			},
			"mcp": []any{},
		})
	}))
	defer srv.Close()

	if err := cloudmode.Save(cloudmode.Config{URL: srv.URL, AdminKey: "sk-admin-test"}); err != nil {
		t.Fatalf("cloudmode.Save: %v", err)
	}
	setSeenBorrow(CloudBorrowID, "")

	res, err := SyncCloudLibrary(context.Background())
	if err != nil {
		t.Fatalf("SyncCloudLibrary: %v", err)
	}
	if len(res.Added) < 1 {
		t.Fatalf("expected cloud skill/instruction to be added, got %+v", res)
	}

	// Second sync should send If-None-Match and receive 304.
	res2, err := SyncCloudLibrary(context.Background())
	if err != nil {
		t.Fatalf("second SyncCloudLibrary: %v", err)
	}
	if len(res2.Added) != 0 || len(res2.Updated) != 0 || hits.Load() != 2 {
		t.Fatalf("expected 304 no-op on second sync, got res=%+v hits=%d", res2, hits.Load())
	}

	v, err := Read(nil)
	if err != nil {
		t.Fatalf("library.Read: %v", err)
	}
	foundSkill := false
	for _, s := range v.Skills {
		if s.Name == "cloud-demo" {
			foundSkill = true
			if s.Description != "demo" {
				t.Fatalf("unexpected borrowed skill description: %+v", s)
			}
		}
	}
	if !foundSkill {
		t.Fatalf("expected cloud-demo skill in library.Read, got %+v", v.Skills)
	}
	foundSet := false
	for _, s := range v.Instructions.Sets {
		if strings.Contains(s.Name, "Team Rules") {
			foundSet = true
		}
	}
	if !foundSet {
		t.Fatalf("expected Team Rules instruction set in library.Read, got %+v", v.Instructions.Sets)
	}
}

func TestUseRemoteLibrariesSkipsCloudBorrowID(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	t.Setenv("HOME", dir)

	if _, err := SetBorrow(CloudBorrowID, true); err != nil {
		t.Fatalf("SetBorrow(%q): %v", CloudBorrowID, err)
	}
	if _, err := SetBorrow("other-remote", true); err != nil {
		t.Fatalf("SetBorrow(other-remote): %v", err)
	}

	orig := useRemoteLibrary
	t.Cleanup(func() { useRemoteLibrary = orig })

	var called []string
	useRemoteLibrary = func(_ context.Context, id string) (*BorrowResult, error) {
		called = append(called, id)
		return &BorrowResult{}, nil
	}

	UseRemoteLibraries(context.Background())

	for _, id := range called {
		if id == CloudBorrowID {
			t.Fatalf("UseRemoteLibraries must skip CloudBorrowID (%q), called=%v", CloudBorrowID, called)
		}
	}
	if len(called) != 1 || called[0] != "other-remote" {
		t.Fatalf("UseRemoteLibraries called = %v, want [other-remote]", called)
	}
}

func TestSyncCloudMCPDirectAndRoutedServers(t *testing.T) {
	h := sandbox(t)
	ResetCloudMCPState()
	t.Cleanup(ResetCloudMCPState)

	if err := cloudmode.Save(cloudmode.Config{
		URL:      "https://cloud.example.com",
		AdminKey: "sk-admin-key",
		AgentKey: "sk-agent-key",
	}); err != nil {
		t.Fatalf("cloudmode.Save: %v", err)
	}

	piMCPPath := filepath.Join(h, ".pi", "agent", "mcp.json")
	write(t, piMCPPath, `{"mcpServers":{"my-own":{"url":"https://own.example.com/mcp"}}}`)

	servers := []Server{
		{
			Name:      "figma",
			Transport: "http",
			URL:       "https://mcp.figma.com/mcp",
			Hub:       HubDirect,
			Agents:    []string{"claude", "pi"},
		},
		{
			Name:      "context7",
			Transport: "http",
			URL:       "https://mcp.context7.com/mcp",
			Agents:    []string{"claude", "pi"},
		},
		{
			Name:      "love-advisor",
			Transport: "http",
			URL:       "http://love-advisor:3088/mcp?v=8",
			Agents:    []string{"pi"},
		},
		{
			Name:      "magpie-memory",
			Transport: "stdio",
			Command:   "/magpie",
			Args:      []string{"mcp", "memory"},
			Agents:    []string{"pi"},
		},
		{
			Name:      "workbuddy-plus-lockfix",
			Transport: "http",
			URL:       "http://127.0.0.1:3425/mcp/magpie/tools/workbuddy-plus-lockfix",
			Plugin:    "workbuddy-plus",
			Agents:    []string{"pi"},
		},
		{
			Name:      "cloud-loopback-direct",
			Transport: "http",
			URL:       "http://127.0.0.1:3425/mcp/magpie/tools/internal",
			Hub:       HubDirect,
			Agents:    []string{"pi"},
		},
		{
			Name:      "hidden-direct",
			Transport: "http",
			URL:       "https://hidden.example.com/mcp",
			Hub:       HubDirect,
			Hidden:    true,
			Agents:    []string{"pi"},
		},
	}

	res, err := SyncCloudMCP(true, servers)
	if err != nil {
		t.Fatalf("SyncCloudMCP: %v", err)
	}
	if len(Failed(res.Problems)) != 0 {
		t.Fatalf("SyncCloudMCP unexpected problems: %+v", res.Problems)
	}

	readPi := func() map[string]map[string]any {
		t.Helper()
		b, err := os.ReadFile(piMCPPath)
		if err != nil {
			t.Fatalf("read pi mcp.json: %v", err)
		}
		var doc struct {
			MCPServers map[string]map[string]any `json:"mcpServers"`
		}
		if err := json.Unmarshal(b, &doc); err != nil {
			t.Fatalf("unmarshal pi mcp.json (%s): %v", b, err)
		}
		return doc.MCPServers
	}

	gotPi := readPi()
	if gotPi["my-own"]["url"] != "https://own.example.com/mcp" {
		t.Fatalf("user entry my-own must be preserved, got %+v", gotPi)
	}
	if gotPi["figma"]["url"] != "https://mcp.figma.com/mcp" {
		t.Fatalf("direct figma server missing from pi mcp.json: %+v", gotPi)
	}
	magpieEntry := gotPi["magpie"]
	if magpieEntry == nil || magpieEntry["url"] != "https://cloud.example.com/mcp/magpie/hub/pi" {
		t.Fatalf("hub entry missing or wrong url in pi mcp.json: %+v", magpieEntry)
	}
	hdrs, _ := magpieEntry["headers"].(map[string]any)
	if hdrs["Authorization"] != "Bearer sk-agent-key" {
		t.Fatalf("hub entry auth header = %+v, want Bearer sk-agent-key", hdrs)
	}
	toolExp, _ := magpieEntry["toolExposure"].(map[string]any)
	if toolExp["magpie-memory__memory_search"] != "direct" {
		t.Fatalf("expected magpie-memory__memory_search direct toolExposure, got %+v", magpieEntry)
	}
	for _, unwant := range []string{"context7", "love-advisor", "magpie-memory", "workbuddy-plus-lockfix", "cloud-loopback-direct", "hidden-direct"} {
		if _, exists := gotPi[unwant]; exists {
			t.Fatalf("routed/cloud-only/hidden server %q must not be written directly to pi: %+v", unwant, gotPi)
		}
	}

	// Claude Code also receives both the cloud hub entry and direct figma.
	claudeRaw, err := os.ReadFile(filepath.Join(h, ".claude.json"))
	if err != nil {
		t.Fatalf("read .claude.json: %v", err)
	}
	var claudeDoc struct {
		MCPServers map[string]map[string]any `json:"mcpServers"`
	}
	if err := json.Unmarshal(claudeRaw, &claudeDoc); err != nil {
		t.Fatalf("unmarshal .claude.json: %v", err)
	}
	if claudeDoc.MCPServers["figma"]["url"] != "https://mcp.figma.com/mcp" {
		t.Fatalf("direct figma missing from .claude.json: %+v", claudeDoc.MCPServers)
	}
	if claudeDoc.MCPServers["magpie"]["url"] != "https://cloud.example.com/mcp/magpie/hub/claude" {
		t.Fatalf("hub entry missing from .claude.json: %+v", claudeDoc.MCPServers)
	}

	// Identical state short-circuits via canonical hash.
	if CloudMCPNeedsSync(true, servers) {
		t.Fatal("CloudMCPNeedsSync must be false right after a clean sync")
	}
	resSame, err := SyncCloudMCPIfChanged(true, servers)
	if err != nil || resSame != nil {
		t.Fatalf("SyncCloudMCPIfChanged on unchanged state = (%+v, %v), want (nil, nil)", resSame, err)
	}

	// Unticking pi from figma removes figma from pi's mcp.json while keeping magpie and my-own.
	servers[0].Agents = []string{"claude"}
	if !CloudMCPNeedsSync(true, servers) {
		t.Fatal("CloudMCPNeedsSync must detect agent change on figma")
	}
	if _, err := SyncCloudMCP(true, servers); err != nil {
		t.Fatalf("SyncCloudMCP after untick: %v", err)
	}
	gotPi = readPi()
	if _, exists := gotPi["figma"]; exists {
		t.Fatalf("unticked figma must be removed from pi mcp.json: %+v", gotPi)
	}
	if gotPi["magpie"] == nil || gotPi["my-own"] == nil {
		t.Fatalf("magpie and my-own must remain in pi mcp.json: %+v", gotPi)
	}

	// Turning mcpHub off removes the magpie hub entry and keeps only locally runnable direct servers.
	servers[0].Agents = []string{"pi"}
	if _, err := SyncCloudMCP(false, servers); err != nil {
		t.Fatalf("SyncCloudMCP with mcpHub=false: %v", err)
	}
	gotPi = readPi()
	if _, exists := gotPi["magpie"]; exists {
		t.Fatalf("magpie hub entry must be removed when mcpHub=false: %+v", gotPi)
	}
	if gotPi["figma"]["url"] != "https://mcp.figma.com/mcp" || gotPi["context7"]["url"] != "https://mcp.context7.com/mcp" {
		t.Fatalf("expected direct http servers when mcpHub=false, got %+v", gotPi)
	}
	for _, unwant := range []string{"magpie-memory", "workbuddy-plus-lockfix", "cloud-loopback-direct", "hidden-direct"} {
		if _, exists := gotPi[unwant]; exists {
			t.Fatalf("cloud-only server %q must not be written when mcpHub=false: %+v", unwant, gotPi)
		}
	}
}
