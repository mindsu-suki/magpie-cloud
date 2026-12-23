package library

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
