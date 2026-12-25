package gui

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/catalog"
	"github.com/yetone/magpie/internal/cloudmode"
	"github.com/yetone/magpie/internal/library"
	"github.com/yetone/magpie/internal/provider"
)

func TestCloudProxyRouting(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	t.Setenv("HOME", dir)

	var seenAuth, seenPath, seenMethod string
	var seenOrigin, seenSecFetch string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		seenPath = r.URL.Path
		seenMethod = r.Method
		seenOrigin = r.Header.Get("Origin")
		seenSecFetch = r.Header.Get("Sec-Fetch-Site")
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/magpie/admin/providers":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"providers": []any{},
				"gateway":   map[string]any{"url": "http://127.0.0.1:3425", "running": true, "mine": true},
			})
		case "/v1/magpie/admin/provider/save":
			body, _ := io.ReadAll(r.Body)
			_, _ = w.Write(body)
		case "/v1/magpie/quotas/cards":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"provider": "copilot"}},
			})
		case "/api/hello":
			if r.URL.Query().Get("k") == "web-secret-key-12345" {
				http.SetCookie(w, &http.Cookie{Name: "magpie_web_3430", Value: "web-secret-key-12345", Path: "/"})
				w.WriteHeader(http.StatusSeeOther)
				return
			}
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		case "/api/gateway/trace":
			if c, err := r.Cookie("magpie_web_3430"); err != nil || c.Value != "web-secret-key-12345" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"routes": []string{"ok"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	if err := cloudmode.Save(cloudmode.Config{URL: srv.URL, AdminKey: "sk-admin-mock"}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	cloudState.clearCache()
	cloudState.resetWebSession()

	h := cloudProxy(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))

	// 1. /api/providers maps to /v1/magpie/admin/providers and rewrites gateway.url.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/providers", nil))
	if rec.Code != http.StatusOK || seenPath != "/v1/magpie/admin/providers" || seenAuth != "Bearer sk-admin-mock" {
		t.Fatalf("providers proxy failed: code=%d path=%q auth=%q body=%s", rec.Code, seenPath, seenAuth, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), srv.URL) || strings.Contains(rec.Body.String(), "127.0.0.1:3425") {
		t.Fatalf("expected gateway.url rewritten to %s, got %s", srv.URL, rec.Body.String())
	}

	// 2. Write routes proxy POST body to /v1/magpie/admin/provider/save.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/provider/save", bytes.NewBufferString(`{"id":"ds"}`)))
	if rec.Code != http.StatusOK || seenMethod != http.MethodPost || seenPath != "/v1/magpie/admin/provider/save" {
		t.Fatalf("provider save proxy failed: code=%d method=%q path=%q", rec.Code, seenMethod, seenPath)
	}

	// 3. /api/usage/quotas unwraps {"data": [...]}.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/usage/quotas", nil))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `[{"provider":"copilot"}]` {
		t.Fatalf("quotas unwrap failed: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 4. Web-only routes (including memory) return 501 without WebKey, icons return 404.
	for _, p := range []string{"/api/gateway/trace", "/api/memory"} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusNotImplemented {
			t.Fatalf("expected 501 for %s without WebKey, got %d", p, rec.Code)
		}
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/icons/file:abc.webp", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for custom icon without WebKey, got %d", rec.Code)
	}

	// 5. With WebKey configured, /api/gateway/trace exchanges cookie and omits Origin / Sec-Fetch-Site.
	if err := cloudmode.Save(cloudmode.Config{URL: srv.URL, AdminKey: "sk-admin-mock", WebKey: "web-secret-key-12345"}); err != nil {
		t.Fatalf("Save with WebKey: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/gateway/trace", nil)
	req.Header.Set("Origin", "http://local-webview")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok"`) {
		t.Fatalf("trace with WebKey failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if seenOrigin != "" || seenSecFetch != "" {
		t.Fatalf("Origin/Sec-Fetch-Site must be stripped, got origin=%q sec=%q", seenOrigin, seenSecFetch)
	}

	// 6. Local-only routes (including sessions and non-cloud library sections) fall through untouched.
	for _, p := range []string{"/api/state", "/api/sessions", "/api/sessions/overview", "/api/library/rtk", "/api/library/hooks/save", "/api/library/env/save", "/api/library/pi", "/api/library/bili"} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusTeapot {
			t.Fatalf("expected %s to fall through to local handler, got %d", p, rec.Code)
		}
	}
}

func TestCloudLibraryMerge(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	t.Setenv("HOME", dir)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/hello":
			http.SetCookie(w, &http.Cookie{Name: "magpie_web_3430", Value: "web-secret-key-12345", Path: "/"})
			w.WriteHeader(http.StatusSeeOther)
		case "/api/library", "/api/library/servers/save":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"instructions": map[string]any{"sets": []any{map[string]any{"id": "cloud", "name": "Cloud Instr"}}},
				"servers":      []any{map[string]any{"name": "cloud-mcp"}},
				"skills":       []any{map[string]any{"name": "cloud-skill"}},
				"agents":       []any{},
			})
		case "/api/memory":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []string{"cloud-mem"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	if err := cloudmode.Save(cloudmode.Config{URL: srv.URL, AdminKey: "sk-admin", WebKey: "web-secret-key-12345"}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	cloudState.clearCache()
	cloudState.resetWebSession()

	local := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/library" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"agents":       []any{map[string]any{"id": "claude"}},
				"hooks":        []any{map[string]any{"id": "local-hook"}},
				"instructions": map[string]any{"sets": []any{}},
				"servers":      []any{map[string]any{"name": "local-mcp"}},
				"skills":       []any{map[string]any{"name": "local-skill"}},
			})
			return
		}
		w.WriteHeader(http.StatusTeapot)
	})
	h := cloudProxy(local)

	// GET /api/library merges cloud Instructions/MCP/Skills with local agents/hooks.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/library", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/library code=%d body=%s", rec.Code, rec.Body.String())
	}
	b := rec.Body.String()
	for _, want := range []string{"cloud-mcp", "cloud-skill", "Cloud Instr", "claude", "local-hook"} {
		if !strings.Contains(b, want) {
			t.Fatalf("merged library missing %q: %s", want, b)
		}
	}
	for _, unwant := range []string{"local-mcp", "local-skill"} {
		if strings.Contains(b, unwant) {
			t.Fatalf("merged library should replace %q with cloud copy: %s", unwant, b)
		}
	}

	// POST /api/library/servers/save returns merged view keeping local agents/hooks.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/library/servers/save", bytes.NewBufferString(`{"name":"cloud-mcp"}`)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "cloud-mcp") || !strings.Contains(rec.Body.String(), "local-hook") {
		t.Fatalf("POST /api/library/servers/save unexpected: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// GET /api/memory goes completely to cloud.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/memory", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "cloud-mem") {
		t.Fatalf("GET /api/memory unexpected: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Non-cloud library route stays local even when WebKey IS set.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/library/hooks/save", bytes.NewBufferString(`{}`)))
	if rec.Code != http.StatusTeapot {
		t.Fatalf("expected /api/library/hooks/save to stay local, got %d", rec.Code)
	}
}

func TestCloudWebProxy404Message(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	t.Setenv("HOME", dir)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/hello" {
			http.SetCookie(w, &http.Cookie{Name: "magpie_web_3430", Value: "web-secret-key-12345", Path: "/"})
			w.WriteHeader(http.StatusSeeOther)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("<html><head><title>404 Not Found</title></head><body><hr><center>nginx</center></body></html>"))
	}))
	defer srv.Close()

	if err := probeWebKey(context.Background(), srv.URL, "", "", "web-secret-key-12345"); err == nil || !strings.Contains(err.Error(), "Web 地址") {
		t.Fatalf("probeWebKey should detect nginx 404 on /api/state, got %v", err)
	}
	if err := cloudmode.Save(cloudmode.Config{URL: srv.URL, AdminKey: "sk-admin", WebKey: "web-secret-key-12345"}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	cloudState.clearCache()
	cloudState.resetWebSession()

	h := cloudProxy(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))
	for _, p := range []string{"/api/library", "/api/memory"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "cloud_web_proxy_404") {
			t.Fatalf("%s expected 502 cloud_web_proxy_404, got code=%d body=%s", p, rec.Code, rec.Body.String())
		}
	}
}

func TestCloudSeparateWebURLAndBasicAuth(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	t.Setenv("HOME", dir)

	var apiSawBasic, webSawBearer bool
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Header.Get("Authorization"), "Basic ") {
			apiSawBasic = true
		}
		if r.URL.Path == "/v1/magpie/admin/providers" && r.Header.Get("Authorization") == "Bearer sk-admin-only" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"providers": []any{}, "gateway": map[string]any{"url": "http://127.0.0.1:3425"}})
			return
		}
		http.NotFound(w, r)
	}))
	defer apiSrv.Close()

	webSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			webSawBearer = true
		}
		u, p, ok := r.BasicAuth()
		if !ok || u != "admin" || p != "pw123" {
			w.Header().Set("WWW-Authenticate", `Basic realm="web"`)
			http.Error(w, "401 Authorization Required", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/hello":
			if r.URL.Query().Get("k") == "wk-123" {
				http.SetCookie(w, &http.Cookie{Name: "magpie_web_3430", Value: "wk-123", Path: "/"})
				w.WriteHeader(http.StatusSeeOther)
				return
			}
			http.Error(w, "bad web key", http.StatusUnauthorized)
		case "/api/state":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case "/api/memory":
			if c, err := r.Cookie("magpie_web_3430"); err != nil || c.Value != "wk-123" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []string{"ok-basic"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer webSrv.Close()

	if err := probeWebKey(context.Background(), webSrv.URL, "admin", "wrong", "wk-123"); err == nil || !strings.Contains(err.Error(), "Basic") {
		t.Fatalf("expected Basic auth error, got %v", err)
	}
	if err := probeWebKey(context.Background(), webSrv.URL, "admin", "pw123", "wk-123"); err != nil {
		t.Fatalf("probeWebKey with Basic auth failed: %v", err)
	}
	if err := cloudmode.Save(cloudmode.Config{
		URL:          apiSrv.URL,
		AdminKey:     "sk-admin-only",
		WebURL:       webSrv.URL,
		WebBasicUser: "admin",
		WebBasicPass: "pw123",
		WebKey:       "wk-123",
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	cloudState.clearCache()
	cloudState.resetWebSession()

	h := cloudProxy(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/providers", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("api/providers code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/memory", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ok-basic") {
		t.Fatalf("api/memory code=%d body=%s", rec.Code, rec.Body.String())
	}
	if apiSawBasic || webSawBearer {
		t.Fatalf("credential separation failed: apiSawBasic=%v webSawBearer=%v", apiSawBasic, webSawBearer)
	}
}

func TestCloudProxySingleflight(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	t.Setenv("HOME", dir)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/magpie/usage" {
			hits.Add(1)
			time.Sleep(80 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"total":42}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	if err := cloudmode.Save(cloudmode.Config{URL: srv.URL, AdminKey: "sk-admin"}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	cloudState.clearCache()

	h := cloudProxy(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))
	var wg sync.WaitGroup
	errs := make(chan string, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/usage", nil))
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"total":42`) {
				errs <- rec.Body.String()
			}
		}()
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatalf("unexpected coalesced response: %s", msg)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("expected 1 upstream hit via singleflight, got %d", got)
	}
}

func TestCloudWebCookieSingleflight(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	t.Setenv("HOME", dir)

	var hellos atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/hello":
			hellos.Add(1)
			time.Sleep(80 * time.Millisecond)
			http.SetCookie(w, &http.Cookie{Name: "magpie_web_3430", Value: "wk-sf", Path: "/"})
			w.WriteHeader(http.StatusSeeOther)
		case "/api/memory":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"items":["ok"]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	if err := cloudmode.Save(cloudmode.Config{URL: srv.URL, AdminKey: "sk-admin", WebKey: "wk-sf"}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	cloudState.clearCache()
	cloudState.resetWebSession()

	h := cloudProxy(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))
	var wg sync.WaitGroup
	errs := make(chan string, 6)
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/memory", nil))
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok"`) {
				errs <- rec.Body.String()
			}
		}()
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatalf("unexpected cookie-coalesced response: %s", msg)
	}
	if got := hellos.Load(); got != 1 {
		t.Fatalf("expected 1 /api/hello cookie exchange via singleflight, got %d", got)
	}
}

func TestCloudSaveSingleWaveAndIconETagCache(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	t.Setenv("HOME", dir)

	var modelHits, provHits, prov304, groupHits, iconHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			modelHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"openai/gpt-5","owned_by":"openai"}]}`))
		case "/v1/magpie/admin/providers":
			provHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"prov-1"`)
			if r.Header.Get("If-None-Match") == `"prov-1"` {
				prov304.Add(1)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			_, _ = w.Write([]byte(`{"providers":[{"id":"openai","name":"OpenAI"}],"gateway":{"url":"http://127.0.0.1:3425"}}`))
		case "/v1/magpie/admin/routing-groups":
			groupHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"groups":[]}`))
		case "/api/hello":
			http.SetCookie(w, &http.Cookie{Name: "magpie_web_3430", Value: "wk-icon", Path: "/"})
			w.WriteHeader(http.StatusSeeOther)
		case "/api/icons/file:test.svg":
			iconHits.Add(1)
			w.Header().Set("ETag", `"ic-1"`)
			w.Header().Set("Cache-Control", "max-age=3600")
			w.Header().Set("Content-Type", "image/svg+xml")
			_, _ = w.Write([]byte(`<svg/>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	mux := http.NewServeMux()
	cloudRoutes(mux)
	h := cloudProxy(mux)

	body := bytes.NewBufferString(`{"url":"` + srv.URL + `","adminKey":"sk-admin","webKey":"wk-icon"}`)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/cloud/save", body))
	if rec.Code != http.StatusOK {
		t.Fatalf("cloud/save code=%d body=%s", rec.Code, rec.Body.String())
	}
	if modelHits.Load() != 1 || provHits.Load() != 1 || groupHits.Load() != 1 {
		t.Fatalf("expected 1 GET per endpoint on save, got models=%d providers=%d groups=%d", modelHits.Load(), provHits.Load(), groupHits.Load())
	}

	// Icon GET caches locally and answers If-None-Match with 304 without hitting upstream.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/icons/file:test.svg", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("ETag") != `"ic-1"` || rec.Header().Get("Cache-Control") != "max-age=3600" {
		t.Fatalf("first icon fetch unexpected: code=%d headers=%v", rec.Code, rec.Header())
	}
	req304 := httptest.NewRequest(http.MethodGet, "/api/icons/file:test.svg", nil)
	req304.Header.Set("If-None-Match", `"ic-1"`)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req304)
	if rec.Code != http.StatusNotModified || iconHits.Load() != 1 {
		t.Fatalf("expected cached 304 icon response with 1 upstream hit, got code=%d hits=%d", rec.Code, iconHits.Load())
	}

	// Providers GET caches ETag; after TTL expires, sends If-None-Match and refreshes on 304.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/providers", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), srv.URL) {
		t.Fatalf("first providers fetch failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	cloudState.mu.Lock()
	for k, v := range cloudState.cache {
		if strings.Contains(k, "/v1/magpie/admin/providers") {
			v.expires = time.Now().Add(-time.Second)
			cloudState.cache[k] = v
		}
	}
	cloudState.mu.Unlock()
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/providers", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), srv.URL) || prov304.Load() != 1 {
		t.Fatalf("304-revalidated providers fetch failed: code=%d prov304=%d body=%s", rec.Code, prov304.Load(), rec.Body.String())
	}
}

func BenchmarkRewriteCloudGatewayJSON(b *testing.B) {
	var buf bytes.Buffer
	buf.WriteString(`{"providers":[`)
	for i := range 200 {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.WriteString(`{"id":"prov-item","name":"Provider Name","models":["m1","m2","m3","m4","m5"],"enabled":true,"extra":{"a":1,"b":"two","c":[1,2,3]}}`)
	}
	buf.WriteString(`],"gateway":{"url":"http://127.0.0.1:3425","running":true,"mine":true}}`)
	in := buf.Bytes()
	b.ResetTimer()
	b.ReportAllocs()
	for b.Loop() {
		_ = rewriteCloudGatewayJSON(in, "https://cloud.example.com")
	}
}

func TestCloudLibraryParallelAndCacheInvalidation(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	t.Setenv("HOME", dir)

	var cloudHits, localHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/hello":
			http.SetCookie(w, &http.Cookie{Name: "magpie_web_3430", Value: "wk-lib", Path: "/"})
			w.WriteHeader(http.StatusSeeOther)
		case "/api/library":
			cloudHits.Add(1)
			time.Sleep(80 * time.Millisecond)
			_, _ = w.Write([]byte(`{"instructions":{"sets":[]},"servers":[{"name":"c1"}],"skills":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	if err := cloudmode.Save(cloudmode.Config{URL: srv.URL, AdminKey: "sk-admin", WebKey: "wk-lib"}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	cloudState.clearCache()
	cloudState.resetWebSession()

	local := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/library" {
			localHits.Add(1)
			time.Sleep(80 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"agents":[{"id":"claude"}],"hooks":[]}`))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	h := cloudProxy(local)

	// Cold GET runs cloud + local in parallel and coalesces concurrent callers.
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/library", nil))
			if rec.Code != http.StatusOK {
				t.Errorf("GET /api/library code=%d", rec.Code)
			}
		}()
	}
	wg.Wait()
	if cloudHits.Load() != 1 || localHits.Load() != 1 {
		t.Fatalf("expected 1 cloud and 1 local hit, got cloud=%d local=%d", cloudHits.Load(), localHits.Load())
	}

	// Second GET hits cache.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/library", nil))
	if rec.Code != http.StatusOK || cloudHits.Load() != 1 || localHits.Load() != 1 {
		t.Fatalf("expected cached library hit, got cloud=%d local=%d", cloudHits.Load(), localHits.Load())
	}

	// Local library mutation invalidates cached merged /api/library.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/library/hooks/save", bytes.NewBufferString(`{}`)))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("local hook save code=%d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/library", nil))
	if rec.Code != http.StatusOK || cloudHits.Load() != 2 || localHits.Load() != 2 {
		t.Fatalf("expected local hook save to invalidate merged library cache, got cloud=%d local=%d", cloudHits.Load(), localHits.Load())
	}
}

func TestCloudRewriteGatewayPreservesRawPayload(t *testing.T) {
	in := []byte(`{"providers":[{"id":"p1","big":12345678901234567890}],"gateway":{"url":"http://127.0.0.1:3425","running":false,"mine":true}}`)
	out := rewriteCloudGatewayJSON(in, "https://cloud.example.com")
	s := string(out)
	if !strings.Contains(s, "12345678901234567890") {
		t.Fatalf("rewrite must preserve untouched raw JSON numbers exactly, got %s", s)
	}
	if !strings.Contains(s, `"url":"https://cloud.example.com"`) || !strings.Contains(s, `"cloud":true`) {
		t.Fatalf("gateway fields not rewritten: %s", s)
	}
}

func TestCloudLowMemArgs(t *testing.T) {
	disabled, enabled, other := webView2Args(`--enable-features=MediaRouter --disable-features=RendererCodeIntegrity --disable-background-networking=custom --foo`)
	disabled, other = cloudLowMemArgs(disabled, enabled, other)

	has := func(list []string, want string) bool {
		for _, v := range list {
			if v == want {
				return true
			}
		}
		return false
	}

	if has(disabled, "MediaRouter") {
		t.Fatalf("must respect user-enabled MediaRouter, disabled=%v", disabled)
	}
	if !has(disabled, "RendererCodeIntegrity") || !has(disabled, "BackForwardCache") || !has(disabled, "OptimizationHints") {
		t.Fatalf("expected user disabled + cloud disabled features, got %v", disabled)
	}
	bgCount := 0
	for _, a := range other {
		if strings.HasPrefix(a, "--disable-background-networking") {
			bgCount++
		}
		if a == "--disable-gpu" {
			t.Fatalf("conservative preset must not pass --disable-gpu: %v", other)
		}
	}
	if bgCount != 1 || !has(other, "--disable-background-networking=custom") {
		t.Fatalf("must preserve user switch without duplicating, other=%v", other)
	}
	if !has(other, "--disable-component-update") || !has(other, "--disable-gpu-memory-buffer-video-frames") {
		t.Fatalf("expected conservative cloud switches, got %v", other)
	}
}

func TestCloudWarmStepsSkipsLocalUsage(t *testing.T) {
	orig := pageShown
	t.Cleanup(func() { pageShown = orig })

	pageShown = func(id string) bool { return id == "usage" }
	if steps := warmSteps(); len(steps) != 0 {
		t.Fatalf("CloudOnly with only usage shown must schedule 0 warm steps, got %d", len(steps))
	}

	pageShown = func(id string) bool { return id == "sessions" || id == "usage" }
	if steps := warmSteps(); len(steps) != 1 {
		t.Fatalf("CloudOnly with sessions+usage shown must keep only warmStats (1 step), got %d", len(steps))
	}
}

func TestCloudPluginPagesAndSignInUnified(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	t.Setenv("HOME", dir)

	tok := "0123456789abcdef0123456789abcdef"
	var seen []string
	var lastQuery, lastBody string

	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path)
		lastQuery = r.URL.RawQuery
		b, _ := io.ReadAll(r.Body)
		lastBody = string(b)

		if r.URL.Path == "/api/hello" {
			http.SetCookie(w, &http.Cookie{Name: "magpie_web_3430", Value: "wk-plug", Path: "/"})
			w.WriteHeader(http.StatusSeeOther)
			return
		}
		if r.URL.Path == pluginPagePrefix+tok+"/index.html" {
			w.Header().Add("Content-Security-Policy", "sandbox allow-scripts; default-src 'none'")
			w.Header().Add("Content-Security-Policy", "frame-ancestors 'self'")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Referrer-Policy", "no-referrer")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte("<!doctype html><title>cloud-plugin</title>"))
			return
		}
		if r.URL.Path == pluginPagePrefix+tok+"/"+pageServicePath+"redir" {
			w.Header().Set("Location", "./next")
			w.WriteHeader(http.StatusFound)
			return
		}
		if r.URL.Path == pluginPagePrefix+tok+"/"+pageServicePath+"api" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"echo":` + lastBody + `}`))
			return
		}
		if r.URL.Path == pluginPagePrefix+tok+"/missing.js" {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("<html>404</html>"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/plugin-pages":
			_, _ = w.Write([]byte(`[{"key":"plugin-wb","title":"WorkBuddy Plus"}]`))
		case "/api/plugin-panels":
			_, _ = w.Write([]byte(`[{"key":"panel-1"}]`))
		case "/api/plugin-pages/read", "/api/plugin-pages/options", "/api/plugin-pages/framed",
			"/api/plugin-pages/arrange", "/api/plugin-pages/fold",
			"/api/plugin-signin/prompt", "/api/plugin-signin", "/api/signin",
			"/api/settings/plugin-option":
			_, _ = w.Write([]byte(`{"cloud":true,"path":"` + r.URL.Path + `"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer cloudSrv.Close()

	local := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})
	h := noFramedAPI(cloudProxy(local))

	// 1. Unconfigured: plugin-pages/panels return 200 [], asset returns 404, plugin-signin returns 428.
	cloudState.clearCache()
	cloudState.resetWebSession()
	_ = cloudmode.Save(cloudmode.Config{})
	for _, p := range []string{"/api/plugin-pages", "/api/plugin-panels"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
			t.Fatalf("unconfigured %s expected 200 [], got %d %q", p, rec.Code, rec.Body.String())
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, pluginPagePrefix+tok+"/index.html", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unconfigured plugin asset expected 404, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/plugin-signin", bytes.NewBufferString(`{}`)))
	if rec.Code != http.StatusPreconditionRequired {
		t.Fatalf("unconfigured plugin-signin expected 428, got %d", rec.Code)
	}

	// 2. Configured without WebKey: plugin-pages/panels still return 200 [], asset returns 404, plugin-signin returns 501.
	if err := cloudmode.Save(cloudmode.Config{URL: cloudSrv.URL, AdminKey: "sk-admin"}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	for _, p := range []string{"/api/plugin-pages", "/api/plugin-panels"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
			t.Fatalf("no-webkey %s expected 200 [], got %d %q", p, rec.Code, rec.Body.String())
		}
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, pluginPagePrefix+tok+"/index.html", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("no-webkey plugin asset expected 404, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/plugin-signin", bytes.NewBufferString(`{}`)))
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("no-webkey plugin-signin expected 501, got %d", rec.Code)
	}

	// 3. Configured with WebKey: all plugin pages, panels, assets, services, and sign-in routes go to cloud web.
	if err := cloudmode.Save(cloudmode.Config{URL: cloudSrv.URL, AdminKey: "sk-admin", WebKey: "wk-plug"}); err != nil {
		t.Fatalf("Save with WebKey: %v", err)
	}
	cloudState.clearCache()
	cloudState.resetWebSession()

	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/plugin-pages", ""},
		{http.MethodGet, "/api/plugin-panels", ""},
		{http.MethodPost, "/api/plugin-pages/read", `{}`},
		{http.MethodPost, "/api/plugin-pages/options", `{}`},
		{http.MethodPost, "/api/plugin-pages/framed", `{}`},
		{http.MethodPost, "/api/plugin-pages/arrange", `{"order":[]}`},
		{http.MethodPost, "/api/plugin-pages/fold", `{"folded":false}`},
		{http.MethodPost, "/api/plugin-signin/prompt", `{}`},
		{http.MethodPost, "/api/plugin-signin", `{}`},
		{http.MethodPost, "/api/signin", `{"agent":"claude"}`},
		{http.MethodPost, "/api/settings/plugin-option", `{}`},
	} {
		rec := httptest.NewRecorder()
		var body io.Reader
		if tc.body != "" {
			body = bytes.NewBufferString(tc.body)
		}
		h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, body))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s expected 200, got %d body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// Plugin HTML asset forwards _o and preserves multiple CSP & security headers.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, pluginPagePrefix+tok+"/index.html?_o=http://wails.localhost", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "cloud-plugin") {
		t.Fatalf("plugin html asset failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(lastQuery, "_o=http") {
		t.Fatalf("expected _o query forwarded, got %q", lastQuery)
	}
	if len(rec.Header().Values("Content-Security-Policy")) != 2 {
		t.Fatalf("expected 2 CSP headers preserved, got %v", rec.Header().Values("Content-Security-Policy"))
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("expected security headers preserved, got xcto=%q rp=%q", rec.Header().Get("X-Content-Type-Options"), rec.Header().Get("Referrer-Policy"))
	}

	// Plugin HTML 404 is NOT rewritten to cloud_web_proxy_404 JSON.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, pluginPagePrefix+tok+"/missing.js", nil))
	if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "cloud_web_proxy_404") {
		t.Fatalf("plugin 404 must stay 404, got code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Plugin service redirect is preserved without following.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, pluginPagePrefix+tok+"/"+pageServicePath+"redir", nil))
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "./next" {
		t.Fatalf("service redirect failed: code=%d loc=%q", rec.Code, rec.Header().Get("Location"))
	}

	// Security check with noFramedAPI: /api/* from sandboxed iframe is blocked, /_magpie/plugin/* service POST is allowed.
	for _, hdr := range [][2]string{{"Origin", "null"}, {"Sec-Fetch-Dest", "iframe"}} {
		req := httptest.NewRequest(http.MethodGet, "/api/usage", nil)
		req.Header.Set(hdr[0], hdr[1])
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected /api/usage with %s: %s blocked (403), got %d", hdr[0], hdr[1], rec.Code)
		}
	}
	req := httptest.NewRequest(http.MethodPost, pluginPagePrefix+tok+"/"+pageServicePath+"api", bytes.NewBufferString(`{"a":1}`))
	req.Header.Set("Origin", "null")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"echo":{"a":1}`) {
		t.Fatalf("service POST with Origin: null failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(seen) == 0 {
		t.Fatal("expected cloud server requests")
	}
}

func TestCloudUsagePreferWebAndGatewayQueryStrip(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	t.Setenv("HOME", dir)

	var gwHits atomic.Int32
	var gwLastPath, gwLastQuery string
	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gwHits.Add(1)
		gwLastPath = r.URL.Path
		gwLastQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"source":"gw"}`))
	}))
	defer gwSrv.Close()

	var webLastPath, webLastQuery string
	webSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/hello" {
			http.SetCookie(w, &http.Cookie{Name: "magpie_web_3430", Value: "wk-use", Path: "/"})
			w.WriteHeader(http.StatusSeeOther)
			return
		}
		webLastPath = r.URL.Path
		webLastQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"source":"web"}`))
	}))
	defer webSrv.Close()

	h := cloudProxy(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))

	// 1. With WebKey: all usage/requests/quotas endpoints hit cloud web with tz & via intact.
	if err := cloudmode.Save(cloudmode.Config{URL: gwSrv.URL, AdminKey: "sk-admin", WebURL: webSrv.URL, WebKey: "wk-use"}); err != nil {
		t.Fatalf("Save with WebKey: %v", err)
	}
	cloudState.clearCache()
	cloudState.resetWebSession()

	for _, tc := range []struct {
		method, path, wantQuery string
	}{
		{http.MethodGet, "/api/usage?period=today&via=all&tz=Asia%2FShanghai", "period=today&via=all&tz=Asia%2FShanghai"},
		{http.MethodGet, "/api/usage/requests?period=today&tz=Asia%2FShanghai&offset=0&limit=50", "period=today&tz=Asia%2FShanghai&offset=0&limit=50"},
		{http.MethodGet, "/api/usage/quotas", ""},
		{http.MethodPost, "/api/usage/quotas/refresh", ""},
		{http.MethodGet, "/api/usage/quotas/history?days=45", "days=45"},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		wantPath := strings.Split(tc.path, "?")[0]
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"source":"web"`) {
			t.Fatalf("with WebKey %s %s expected web 200, got %d %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		if webLastPath != wantPath || webLastQuery != tc.wantQuery {
			t.Fatalf("with WebKey %s got %s?%s, want %s?%s", tc.path, webLastPath, webLastQuery, wantPath, tc.wantQuery)
		}
	}
	if gwHits.Load() != 0 {
		t.Fatalf("expected 0 gateway hits when WebKey is set, got %d", gwHits.Load())
	}

	// 2. Without WebKey: usage/requests fall back to gateway with unsupported query params stripped.
	if err := cloudmode.Save(cloudmode.Config{URL: gwSrv.URL, AdminKey: "sk-admin"}); err != nil {
		t.Fatalf("Save without WebKey: %v", err)
	}
	cloudState.clearCache()
	cloudState.resetWebSession()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/usage?period=today&via=all&tz=Asia%2FShanghai", nil))
	if rec.Code != http.StatusOK || gwLastPath != "/v1/magpie/usage" || gwLastQuery != "period=today" {
		t.Fatalf("gateway /api/usage failed: code=%d got %s?%s", rec.Code, gwLastPath, gwLastQuery)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/usage/requests?period=today&tz=Asia%2FShanghai&offset=0&limit=50", nil))
	if rec.Code != http.StatusOK || gwLastPath != "/v1/magpie/usage/requests" {
		t.Fatalf("gateway /api/usage/requests failed: code=%d path=%s query=%s", rec.Code, gwLastPath, gwLastQuery)
	}
	if strings.Contains(gwLastQuery, "tz=") || !strings.Contains(gwLastQuery, "period=today") || !strings.Contains(gwLastQuery, "offset=0") || !strings.Contains(gwLastQuery, "limit=50") {
		t.Fatalf("gateway /api/usage/requests query strip mismatch: %q", gwLastQuery)
	}
}

func TestCloudSyncAndAgentsRescan(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	t.Setenv("HOME", dir)
	t.Setenv("MAGPIE_PLUGIN_MARKET", "off")

	provider.ResetCloudCatalog()
	cloudState.clearCache()
	cloudState.resetWebSession()
	t.Cleanup(func() {
		provider.ResetCloudCatalog()
		cloudState.clearCache()
		cloudState.resetWebSession()
	})

	var modelPhase atomic.Int32
	modelPhase.Store(1)
	var webSyncHits atomic.Int32
	var webSyncFail atomic.Bool

	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			switch modelPhase.Load() {
			case 1:
				_, _ = w.Write([]byte(`{"data":[{"id":"openai/model-a","display_name":"Model A","owned_by":"openai"}]}`))
			case 2:
				_, _ = w.Write([]byte(`{"data":[{"id":"openai/model-a","display_name":"Model A","owned_by":"openai"},{"id":"openai/model-b","display_name":"Model B","owned_by":"openai"}]}`))
			default:
				_, _ = w.Write([]byte(`{"data":[{"id":"openai/model-a","display_name":"Model A","owned_by":"openai"},{"id":"openai/model-b","display_name":"Model B","owned_by":"openai"},{"id":"openai/model-c","display_name":"Model C","owned_by":"openai"}]}`))
			}
		case "/v1/magpie/admin/providers":
			_, _ = w.Write([]byte(`{"providers":[{"id":"openai","name":"OpenAI"}]}`))
		case "/v1/magpie/admin/routing-groups":
			_, _ = w.Write([]byte(`{"groups":[]}`))
		case "/v1/magpie/library":
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer gwSrv.Close()

	webSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/hello":
			http.SetCookie(w, &http.Cookie{Name: "magpie_web_3430", Value: "wk-sync", Path: "/"})
			w.WriteHeader(http.StatusSeeOther)
		case "/api/sync":
			webSyncHits.Add(1)
			if webSyncFail.Load() {
				http.Error(w, "cloud web boom", http.StatusInternalServerError)
				return
			}
			modelPhase.Store(2)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"agents":[{"id":"remote-only"}],"unread":["slow-vendor"],"partly":[{"name":"multi","unread":1,"keys":3}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer webSrv.Close()

	var localNextHits atomic.Int32
	var localLastPath string
	h := cloudProxy(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		localNextHits.Add(1)
		localLastPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"local":true}`))
	}))

	// 1. With WebKey: POST /api/sync triggers cloud web sync, pulls updated /v1/models,
	// keeps local state() (never remote-only agents), preserves unread/partly, and skips local next.
	if err := cloudmode.Save(cloudmode.Config{URL: gwSrv.URL, AdminKey: "sk-admin", WebURL: webSrv.URL, WebKey: "wk-sync"}); err != nil {
		t.Fatalf("Save with WebKey: %v", err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sync", strings.NewReader("{}")))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/sync with WebKey failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if localNextHits.Load() != 0 {
		t.Fatalf("POST /api/sync must not hit local handler, got %d hits", localNextHits.Load())
	}
	if webSyncHits.Load() != 1 {
		t.Fatalf("expected 1 cloud web /api/sync hit, got %d", webSyncHits.Load())
	}
	if strings.Contains(rec.Body.String(), "remote-only") {
		t.Fatalf("POST /api/sync must return local state(), not remote agents: %s", rec.Body.String())
	}
	var resp1 struct {
		Unread []string          `json:"unread"`
		Partly []cloudSyncPartly `json:"partly"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp1); err != nil {
		t.Fatalf("unmarshal /api/sync response: %v", err)
	}
	if len(resp1.Unread) != 1 || resp1.Unread[0] != "slow-vendor" {
		t.Fatalf("unread = %v, want [slow-vendor]", resp1.Unread)
	}
	if len(resp1.Partly) != 1 || resp1.Partly[0].Name != "multi" || resp1.Partly[0].Unread != 1 || resp1.Partly[0].Keys != 3 {
		t.Fatalf("partly = %+v, want [{Name:multi Unread:1 Keys:3}]", resp1.Partly)
	}
	if got := provider.CloudCatalogCounts().Models; got != 2 {
		t.Fatalf("CloudCatalogCounts().Models = %d, want 2", got)
	}

	// 2. Without WebKey: POST /api/sync skips cloud web, still syncs gateway models, returns 200 with no unread.
	if err := cloudmode.Save(cloudmode.Config{URL: gwSrv.URL, AdminKey: "sk-admin"}); err != nil {
		t.Fatalf("Save without WebKey: %v", err)
	}
	cloudState.clearCache()
	cloudState.resetWebSession()
	webSyncHits.Store(0)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sync", strings.NewReader("{}")))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/sync without WebKey failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if webSyncHits.Load() != 0 {
		t.Fatalf("expected 0 cloud web hits without WebKey, got %d", webSyncHits.Load())
	}
	if strings.Contains(rec.Body.String(), `"unread"`) {
		t.Fatalf("expected no unread without WebKey, got %s", rec.Body.String())
	}

	// 3. When cloud web /api/sync returns 500: degrades gracefully and still refreshes gateway models.
	if err := cloudmode.Save(cloudmode.Config{URL: gwSrv.URL, AdminKey: "sk-admin", WebURL: webSrv.URL, WebKey: "wk-sync"}); err != nil {
		t.Fatalf("Save with WebKey (fail): %v", err)
	}
	cloudState.clearCache()
	cloudState.resetWebSession()
	webSyncFail.Store(true)
	modelPhase.Store(3)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sync", strings.NewReader("{}")))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/sync with failing webSync failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := provider.CloudCatalogCounts().Models; got != 3 {
		t.Fatalf("CloudCatalogCounts().Models = %d, want 3 after graceful fallback", got)
	}

	// 4. POST /api/agents/rescan refreshes cloud catalog AND still runs local next.
	modelPhase.Store(2)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/agents/rescan", strings.NewReader("{}")))
	if rec.Code != http.StatusOK || localNextHits.Load() != 1 || localLastPath != "/api/agents/rescan" {
		t.Fatalf("POST /api/agents/rescan failed: code=%d localHits=%d path=%q", rec.Code, localNextHits.Load(), localLastPath)
	}
	if got := provider.CloudCatalogCounts().Models; got != 2 {
		t.Fatalf("CloudCatalogCounts().Models = %d, want 2 after agents/rescan", got)
	}
}

func TestCloudWriteRoutesAndUnchangedHashSkipsAgents(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	t.Setenv("HOME", dir)
	t.Setenv("MAGPIE_PLUGIN_MARKET", "off")

	provider.ResetCloudCatalog()
	cloudState.clearCache()
	cloudState.resetWebSession()
	t.Cleanup(func() {
		provider.ResetCloudCatalog()
		cloudState.clearCache()
		cloudState.resetWebSession()
	})

	var touched atomic.Int32
	prevChanged := catalog.Changed
	catalog.Changed = func() { touched.Add(1) }
	t.Cleanup(func() { catalog.Changed = prevChanged })

	var modelPhase atomic.Int32
	modelPhase.Store(1)
	var webPaths []string
	var webMu sync.Mutex
	var gwModelHits atomic.Int32

	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			gwModelHits.Add(1)
			switch modelPhase.Load() {
			case 1:
				_, _ = w.Write([]byte(`{"data":[{"id":"openai/model-a","display_name":"Model A","owned_by":"openai"}]}`))
			case 2:
				_, _ = w.Write([]byte(`{"data":[{"id":"openai/model-a","display_name":"Model A","owned_by":"openai"},{"id":"group/fast","display_name":"Fast","owned_by":"magpie"}]}`))
			default:
				_, _ = w.Write([]byte(`{"data":[{"id":"openai/model-a","display_name":"Model A","owned_by":"openai"},{"id":"group/fast","display_name":"Fast","owned_by":"magpie"},{"id":"openai/model-b","display_name":"Model B","owned_by":"openai"}]}`))
			}
		case "/v1/magpie/admin/providers":
			_, _ = w.Write([]byte(`{"providers":[{"id":"openai","name":"OpenAI"}],"gateway":{"calls":` + strings.Repeat("1", int(modelPhase.Load())) + `}}`))
		case "/v1/magpie/admin/routing-groups":
			if modelPhase.Load() == 1 {
				_, _ = w.Write([]byte(`{"groups":[]}`))
			} else {
				_, _ = w.Write([]byte(`{"groups":[{"id":"fast","ref":"group/fast","name":"Fast"}]}`))
			}
		case "/v1/magpie/library":
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer gwSrv.Close()

	webSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/hello" {
			http.SetCookie(w, &http.Cookie{Name: "magpie_web_3430", Value: "wk-auto", Path: "/"})
			w.WriteHeader(http.StatusSeeOther)
			return
		}
		webMu.Lock()
		webPaths = append(webPaths, r.URL.Path)
		webMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/groups/save":
			modelPhase.Store(2)
			_, _ = w.Write([]byte(`{"groups":[]}`))
		case "/api/groups/first", "/api/providers/arrange", "/api/groups/plan", "/api/sync":
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer webSrv.Close()

	if err := cloudmode.Save(cloudmode.Config{URL: gwSrv.URL, AdminKey: "sk-admin", WebURL: webSrv.URL, WebKey: "wk-auto"}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	h := cloudProxy(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Route checks: plural provider arrange and group actions use preferWeb; read-only group plan does not sync.
	if rt, ok := matchCloudRoute(http.MethodPost, "/api/groups/first"); !ok || !rt.preferWeb || !rt.isWrite || !rt.syncAfter {
		t.Fatalf("/api/groups/first route = %+v, ok=%v", rt, ok)
	}
	if rt, ok := matchCloudRoute(http.MethodPost, "/api/groups/plan"); !ok || !rt.preferWeb || rt.isWrite || rt.syncAfter {
		t.Fatalf("/api/groups/plan route = %+v, ok=%v", rt, ok)
	}
	if rt, ok := matchCloudRoute(http.MethodPost, "/api/providers/arrange"); !ok || !rt.preferWeb || !rt.isWrite || !rt.syncAfter {
		t.Fatalf("/api/providers/arrange route = %+v, ok=%v", rt, ok)
	}
	if rt, ok := matchCloudRoute(http.MethodPost, "/api/providers/delete"); !ok || !rt.webOnly || !rt.isWrite || !rt.syncAfter {
		t.Fatalf("/api/providers/delete route = %+v, ok=%v", rt, ok)
	}

	// 1. Seed initial catalog (phase 1).
	if _, err := provider.SyncCloudNow(context.Background()); err != nil {
		t.Fatalf("initial SyncCloudNow: %v", err)
	}
	touched.Store(0)

	// 2. Unchanged hash on POST /api/sync and POST /api/agents/rescan skips catalog.Changed.
	for _, p := range []string{"/api/sync", "/api/agents/rescan"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, p, strings.NewReader("{}")))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s returned %d: %s", p, rec.Code, rec.Body.String())
		}
	}
	if touched.Load() != 0 {
		t.Fatalf("unchanged hash must skip catalog.Changed, got %d", touched.Load())
	}

	// 3. Read-only POST /api/groups/plan must not trigger SyncCloudSoon / gwModelHits.
	hitsBefore := gwModelHits.Load()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/groups/plan", strings.NewReader("{}")))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/groups/plan returned %d: %s", rec.Code, rec.Body.String())
	}
	time.Sleep(450 * time.Millisecond)
	if gwModelHits.Load() != hitsBefore || touched.Load() != 0 {
		t.Fatalf("read-only /api/groups/plan triggered sync: hits %d->%d touched=%d", hitsBefore, gwModelHits.Load(), touched.Load())
	}

	// 4. POST /api/groups/save mutates cloud to phase 2 -> SyncCloudSoon runs and fires catalog.Changed once.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/groups/save", strings.NewReader("{}")))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/groups/save returned %d: %s", rec.Code, rec.Body.String())
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && touched.Load() == 0 {
		time.Sleep(25 * time.Millisecond)
	}
	if touched.Load() != 1 || provider.CloudCatalogCounts().Models != 2 {
		t.Fatalf("after /api/groups/save: touched=%d counts=%+v; want touched=1 Models=2", touched.Load(), provider.CloudCatalogCounts())
	}

	// 5. POST /api/groups/first and POST /api/providers/arrange hit cloud web and trigger sync without spurious catalog.Changed.
	touched.Store(0)
	hitsBefore = gwModelHits.Load()
	for _, p := range []string{"/api/groups/first", "/api/providers/arrange"} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, p, strings.NewReader("{}")))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s returned %d: %s", p, rec.Code, rec.Body.String())
		}
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && gwModelHits.Load() == hitsBefore {
		time.Sleep(25 * time.Millisecond)
	}
	time.Sleep(400 * time.Millisecond)
	if gwModelHits.Load() == hitsBefore {
		t.Fatal("expected /api/groups/first and /api/providers/arrange to trigger cloud sync")
	}
	if touched.Load() != 0 {
		t.Fatalf("unchanged catalog after arrange/first must not fire catalog.Changed, got %d", touched.Load())
	}

	// 6. When phase 3 changes models, POST /api/agents/rescan fires catalog.Changed.
	modelPhase.Store(3)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/agents/rescan", strings.NewReader("{}")))
	if rec.Code != http.StatusOK || touched.Load() != 1 || provider.CloudCatalogCounts().Models != 3 {
		t.Fatalf("phase 3 /api/agents/rescan: code=%d touched=%d counts=%+v", rec.Code, touched.Load(), provider.CloudCatalogCounts())
	}
}

func TestCloudMCPPartMergeAndLocalDirectSync(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, ".config"))
	t.Setenv("APPDATA", filepath.Join(dir, ".config"))
	t.Setenv("LOCALAPPDATA", filepath.Join(dir, ".local"))
	t.Setenv("PI_CODING_AGENT_DIR", "")

	// Install a minimal local Pi agent fixture so library.SyncCloudMCP writes its mcp.json.
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "pi"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write pi: %v", err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "pi.exe"), []byte(""), 0o755); err != nil {
		t.Fatalf("write pi.exe: %v", err)
	}
	t.Setenv("PATH", binDir)

	piDir := filepath.Join(dir, ".pi", "agent")
	if err := os.MkdirAll(piDir, 0o755); err != nil {
		t.Fatalf("mkdir pi dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(piDir, "settings.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatalf("write pi settings: %v", err)
	}

	library.ResetCloudMCPState()
	cloudState.clearCache()
	cloudState.resetWebSession()
	t.Cleanup(func() {
		library.ResetCloudMCPState()
		cloudState.clearCache()
		cloudState.resetWebSession()
	})

	var figmaAgents []string
	figmaAgents = []string{"pi"}
	var cloudPaths []string
	var cloudMu sync.Mutex

	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/hello" {
			http.SetCookie(w, &http.Cookie{Name: "magpie_web_3430", Value: "wk-mcp", Path: "/"})
			w.WriteHeader(http.StatusSeeOther)
			return
		}
		cloudMu.Lock()
		cloudPaths = append(cloudPaths, r.Method+" "+r.URL.Path)
		cloudMu.Unlock()

		cloudAgents := []map[string]any{
			{"id": "pi", "name": "Pi", "mcp": "/mcp/magpie/hub/pi", "remote": true, "hub": "on"},
		}
		cloudServers := []map[string]any{
			{"name": "figma", "transport": "http", "url": "https://mcp.figma.com/mcp", "hub": "direct", "agents": figmaAgents},
			{"name": "context7", "transport": "http", "url": "https://mcp.context7.com/mcp", "agents": []string{"pi"}},
		}

		switch r.URL.Path {
		case "/api/library":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"agents":           cloudAgents,
				"instructions":     map[string]any{"sets": []any{}},
				"servers":          cloudServers,
				"skills":           []any{},
				"mcpHub":           true,
				"mcpNoTrack":       false,
				"hubFindsItself":   []string{"pi"},
				"hubOnDemandOver":  10,
				"hubOnDemandQuery": "tools=on-demand",
			})
		case "/api/library/servers/agents":
			var in struct {
				Name   string   `json:"name"`
				Agents []string `json:"agents"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			if in.Name == "figma" {
				figmaAgents = in.Agents
				cloudServers[0]["agents"] = figmaAgents
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"part": "mcp",
				"mcp": map[string]any{
					"agents":       cloudAgents,
					"servers":      cloudServers,
					"foundServers": []any{},
					"projects":     []any{},
					"plugins":      []any{},
					"mcpHub":       true,
					"mcpNoTrack":   false,
				},
				"result":   map[string]any{"changed": []string{}, "problems": []any{}},
				"problems": []any{},
			})
		case "/api/library/market/server":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"part": "mcp",
				"mcp": map[string]any{
					"agents":   cloudAgents,
					"servers":  cloudServers,
					"projects": []any{},
					"plugins":  []any{},
					"mcpHub":   true,
				},
				"result":   map[string]any{"changed": []string{}, "problems": []any{}},
				"problems": []any{},
			})
		case "/api/library/market/skill":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"agents":       cloudAgents,
				"instructions": map[string]any{"sets": []any{}},
				"servers":      cloudServers,
				"skills":       []any{map[string]any{"name": "cloud-added-skill"}},
				"mcpHub":       true,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer cloudSrv.Close()

	if err := cloudmode.Save(cloudmode.Config{
		URL:      cloudSrv.URL,
		AdminKey: "sk-admin",
		AgentKey: "sk-agent",
		WebKey:   "wk-mcp",
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}

	var localProjectSkillHits atomic.Int32
	local := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/library":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"agents":       []any{map[string]any{"id": "pi", "name": "Pi", "mcp": filepath.Join(piDir, "mcp.json"), "hub": "on"}},
				"projects":     []any{map[string]any{"dir": "/local/proj"}},
				"plugins":      []any{map[string]any{"name": "local-plugin"}},
				"hooks":        []any{},
				"instructions": map[string]any{"sets": []any{}},
				"servers":      []any{},
				"skills":       []any{},
			})
		case "/api/library/market/skill":
			localProjectSkillHits.Add(1)
			_, _ = w.Write([]byte(`{"localProjectSkill":true}`))
		default:
			w.WriteHeader(http.StatusTeapot)
		}
	})
	h := cloudProxy(local)

	// 1. POST /api/library/servers/agents returns {"part":"mcp"} merged with LOCAL agents
	//    (never cloud's remote:true Pi) and writes direct figma + cloud hub into ~/.pi/agent/mcp.json.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/library/servers/agents",
		bytes.NewBufferString(`{"name":"figma","agents":["pi"]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/library/servers/agents code=%d body=%s", rec.Code, rec.Body.String())
	}
	var mcpResp struct {
		Part string `json:"part"`
		MCP  struct {
			Agents   []map[string]any `json:"agents"`
			Servers  []map[string]any `json:"servers"`
			Projects []map[string]any `json:"projects"`
			Plugins  []map[string]any `json:"plugins"`
		} `json:"mcp"`
		Result struct {
			Changed []string `json:"changed"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &mcpResp); err != nil {
		t.Fatalf("unmarshal mcp response: %v (body=%s)", err, rec.Body.String())
	}
	if mcpResp.Part != "mcp" {
		t.Fatalf("part = %q, want mcp", mcpResp.Part)
	}
	if len(mcpResp.MCP.Agents) != 1 || mcpResp.MCP.Agents[0]["id"] != "pi" {
		t.Fatalf("expected local pi agent in merged part:mcp response, got %+v", mcpResp.MCP.Agents)
	}
	if remote, _ := mcpResp.MCP.Agents[0]["remote"].(bool); remote {
		t.Fatalf("local pi agent was overwritten with cloud remote:true: %+v", mcpResp.MCP.Agents[0])
	}
	if len(mcpResp.MCP.Projects) != 1 || mcpResp.MCP.Projects[0]["dir"] != "/local/proj" {
		t.Fatalf("local projects lost in merged part:mcp response: %+v", mcpResp.MCP.Projects)
	}
	if len(mcpResp.MCP.Plugins) != 1 || mcpResp.MCP.Plugins[0]["name"] != "local-plugin" {
		t.Fatalf("local plugins lost in merged part:mcp response: %+v", mcpResp.MCP.Plugins)
	}
	if !strings.Contains(strings.Join(mcpResp.Result.Changed, ","), "pi") {
		t.Fatalf("expected local pi in result.changed, got %+v", mcpResp.Result.Changed)
	}

	piBytes, err := os.ReadFile(filepath.Join(piDir, "mcp.json"))
	if err != nil {
		t.Fatalf("expected local pi mcp.json to be written: %v", err)
	}
	var piDoc struct {
		MCPServers map[string]map[string]any `json:"mcpServers"`
	}
	if err := json.Unmarshal(piBytes, &piDoc); err != nil {
		t.Fatalf("unmarshal pi mcp.json: %v", err)
	}
	if piDoc.MCPServers["figma"]["url"] != "https://mcp.figma.com/mcp" {
		t.Fatalf("figma missing from local pi mcp.json: %+v", piDoc.MCPServers)
	}
	if piDoc.MCPServers["magpie"]["url"] != cloudSrv.URL+"/mcp/magpie/hub/pi" {
		t.Fatalf("cloud hub entry missing from local pi mcp.json: %+v", piDoc.MCPServers)
	}

	// 2. POST /api/library/market/server proxies to cloud and merges part:mcp with local agents.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/library/market/server",
		bytes.NewBufferString(`{"id":"figma","agents":["pi"]}`)))
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"remote":true`) {
		t.Fatalf("POST /api/library/market/server failed or leaked remote:true: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 3. POST /api/library/market/skill routes global installs to cloud and project installs (with dir) to local.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/library/market/skill",
		bytes.NewBufferString(`{"source":"s","id":"cloud-added-skill"}`)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "cloud-added-skill") || strings.Contains(rec.Body.String(), `"remote":true`) {
		t.Fatalf("global POST /api/library/market/skill unexpected: code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/library/market/skill",
		bytes.NewBufferString(`{"source":"s","id":"proj-skill","dir":"/local/proj"}`)))
	if rec.Code != http.StatusOK || localProjectSkillHits.Load() != 1 {
		t.Fatalf("project-scoped POST /api/library/market/skill must stay local: code=%d localHits=%d body=%s", rec.Code, localProjectSkillHits.Load(), rec.Body.String())
	}

	// 4. GET /api/library preserves cloud mcpNoTrack/hubFindsItself/hubOnDemand* fields and keeps local agents.
	cloudState.clearCache()
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/library", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/library code=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`"mcpNoTrack":false`, `"hubFindsItself":["pi"]`, `"hubOnDemandOver":10`, `"hubOnDemandQuery":"tools=on-demand"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("GET /api/library missing %s: %s", want, body)
		}
	}
	if strings.Contains(body, `"remote":true`) {
		t.Fatalf("GET /api/library leaked cloud remote:true agent: %s", body)
	}
}
