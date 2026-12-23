package gui

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/cloudmode"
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
