package gui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/yetone/magpie/internal/agent"
	"github.com/yetone/magpie/internal/cloudmode"
	"github.com/yetone/magpie/internal/library"
	"github.com/yetone/magpie/internal/provider"
)

// CloudOnly marks this GUI build as a cloud-only client: it never listens on
// a local gateway port, never runs local vendor fetches or plugin hosts, and
// proxies cloud management and observability routes straight to the configured
// remote Magpie server.
const CloudOnly = true

type cloudCacheEntry struct {
	status      int
	contentType string
	body        []byte
	expires     time.Time
}

type cloudFlight struct {
	wg  sync.WaitGroup
	res cloudCacheEntry
	err error
}

type cloudProxyState struct {
	mu           sync.Mutex
	cache        map[string]cloudCacheEntry
	cacheGen     uint64
	flights      map[string]*cloudFlight
	webURL       string
	webKey       string
	webBasicUser string
	webBasicPass string
	cookies      []*http.Cookie
}

var cloudState = &cloudProxyState{
	cache:   make(map[string]cloudCacheEntry),
	flights: make(map[string]*cloudFlight),
}

func (s *cloudProxyState) clearCache() {
	s.mu.Lock()
	s.cache = make(map[string]cloudCacheEntry)
	s.cacheGen++
	s.mu.Unlock()
}

func (s *cloudProxyState) gen() uint64 {
	s.mu.Lock()
	g := s.cacheGen
	s.mu.Unlock()
	return g
}

func (s *cloudProxyState) doCoalesced(key string, fn func() (cloudCacheEntry, error)) (cloudCacheEntry, error) {
	s.mu.Lock()
	if f, ok := s.flights[key]; ok {
		s.mu.Unlock()
		f.wg.Wait()
		return f.res, f.err
	}
	f := &cloudFlight{}
	f.wg.Add(1)
	s.flights[key] = f
	s.mu.Unlock()

	f.res, f.err = fn()

	s.mu.Lock()
	delete(s.flights, key)
	s.mu.Unlock()
	f.wg.Done()
	return f.res, f.err
}

func (s *cloudProxyState) resetWebSession() {
	s.mu.Lock()
	s.webURL, s.webKey, s.webBasicUser, s.webBasicPass, s.cookies = "", "", "", "", nil
	s.mu.Unlock()
}

func (s *cloudProxyState) getCached(key string) (cloudCacheEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.cache[key]
	if !ok || time.Now().After(e.expires) {
		delete(s.cache, key)
		return cloudCacheEntry{}, false
	}
	return e, true
}

func (s *cloudProxyState) putCachedIfGen(key string, gen uint64, e cloudCacheEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cacheGen != gen {
		return
	}
	if len(s.cache) > 64 {
		now := time.Now()
		for k, v := range s.cache {
			if now.After(v.expires) {
				delete(s.cache, k)
			}
		}
	}
	s.cache[key] = e
}

// cloudStatusJSON is returned by GET /api/cloud and POST mutations. Secrets
// are never sent back to the page.
type cloudStatusJSON struct {
	CloudOnly       bool                 `json:"cloudOnly"`
	Configured      bool                 `json:"configured"`
	URL             string               `json:"url"`
	WebURL          string               `json:"webUrl,omitempty"`
	WebBasicUser    string               `json:"webBasicUser,omitempty"`
	HasWebBasicPass bool                 `json:"hasWebBasicPass"`
	HasAdminKey     bool                 `json:"hasAdminKey"`
	HasAgentKey     bool                 `json:"hasAgentKey"`
	HasWebKey       bool                 `json:"hasWebKey"`
	OK              bool                 `json:"ok"`
	Error           string               `json:"error,omitempty"`
	Counts          provider.CloudCounts `json:"counts"`
	UpdatedAt       string               `json:"updatedAt,omitempty"`
}

func currentCloudStatus() cloudStatusJSON {
	c := cloudmode.Load()
	ok, errMsg, at := cloudmode.Health()
	counts := provider.CloudCatalogCounts()
	st := cloudStatusJSON{
		CloudOnly:       CloudOnly,
		Configured:      c.Configured(),
		URL:             c.URL,
		WebURL:          c.WebURL,
		WebBasicUser:    c.WebBasicUser,
		HasWebBasicPass: c.WebBasicPass != "",
		HasAdminKey:     c.AdminKey != "",
		HasAgentKey:     c.AgentKey != "",
		HasWebKey:       c.WebKey != "",
		OK:              ok,
		Error:           errMsg,
		Counts:          counts,
	}
	if !at.IsZero() {
		st.UpdatedAt = at.Format(time.RFC3339)
	}
	return st
}

// cloudSideGateway describes the sidebar bottom gateway indicator in cloud mode.
func cloudSideGateway() map[string]any {
	c := cloudmode.Load()
	ok, _, _ := cloudmode.Health()
	if c.URL == "" {
		return map[string]any{"url": "", "running": false, "cloud": true, "configured": false}
	}
	return map[string]any{
		"url":        c.URL,
		"running":    ok,
		"cloud":      true,
		"configured": c.Configured(),
		"boot":       true,
	}
}

func cloudRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/cloud", func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Cache-Control", "no-store")
		writeJSON(rw, currentCloudStatus())
	})
	mux.HandleFunc("POST /api/cloud/test", func(rw http.ResponseWriter, r *http.Request) {
		var in struct {
			URL          string `json:"url"`
			WebURL       string `json:"webUrl"`
			WebBasicUser string `json:"webBasicUser"`
			WebBasicPass string `json:"webBasicPass"`
			AdminKey     string `json:"adminKey"`
			AgentKey     string `json:"agentKey"`
			WebKey       string `json:"webKey"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 16384)).Decode(&in); err != nil {
			fail(rw, err)
			return
		}
		old := cloudmode.Load()
		urlRaw := strings.TrimSpace(in.URL)
		if urlRaw == "" {
			urlRaw = old.URL
		}
		norm, extractedWebKey, err := cloudmode.NormalizeURL(urlRaw)
		if err != nil {
			fail(rw, err)
			return
		}
		webURL := strings.TrimSpace(in.WebURL)
		webKeyFromURL := ""
		if webURL != "" {
			webURL, webKeyFromURL, err = cloudmode.NormalizeURL(webURL)
			if err != nil {
				fail(rw, fmt.Errorf("web URL: %w", err))
				return
			}
		}
		effectiveWebURL := norm
		if webURL != "" {
			effectiveWebURL = webURL
		}
		sameWebHost := strings.EqualFold(effectiveWebURL, old.EffectiveWebURL())
		adminKey := strings.TrimSpace(in.AdminKey)
		agentKey := strings.TrimSpace(in.AgentKey)
		webKey := strings.TrimSpace(in.WebKey)
		if webKey == "" {
			webKey = webKeyFromURL
		}
		if webKey == "" {
			webKey = extractedWebKey
		}
		webBasicUser := strings.TrimSpace(in.WebBasicUser)
		webBasicPass := in.WebBasicPass
		if strings.EqualFold(norm, old.URL) {
			if adminKey == "" {
				adminKey = old.AdminKey
			}
			if agentKey == "" {
				agentKey = old.AgentKey
			}
			if webKey == "" {
				webKey = old.WebKey
			}
		}
		if sameWebHost && webBasicPass == "" {
			if webBasicUser == "" || webBasicUser == old.WebBasicUser {
				webBasicPass = old.WebBasicPass
			}
		}
		if webBasicUser == "" && sameWebHost && webBasicPass == "" {
			webBasicUser = old.WebBasicUser
			webBasicPass = old.WebBasicPass
		}
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		counts, err := provider.ProbeCloud(ctx, norm, adminKey, agentKey, webKey)
		if err != nil {
			fail(rw, err)
			return
		}
		webOK := false
		webErr := ""
		if webKey != "" {
			if err := probeWebKey(ctx, effectiveWebURL, webBasicUser, webBasicPass, webKey); err != nil {
				webErr = err.Error()
			} else {
				webOK = true
			}
		}
		writeJSON(rw, map[string]any{
			"ok":     true,
			"url":    norm,
			"webUrl": webURL,
			"counts": counts,
			"webOK":  webOK,
			"webErr": webErr,
		})
	})
	mux.HandleFunc("POST /api/cloud/save", func(rw http.ResponseWriter, r *http.Request) {
		var in struct {
			URL           string `json:"url"`
			WebURL        string `json:"webUrl"`
			WebBasicUser  string `json:"webBasicUser"`
			WebBasicPass  string `json:"webBasicPass"`
			AdminKey      string `json:"adminKey"`
			AgentKey      string `json:"agentKey"`
			WebKey        string `json:"webKey"`
			ClearAgentKey bool   `json:"clearAgentKey"`
			ClearWebKey   bool   `json:"clearWebKey"`
			ClearWebBasic bool   `json:"clearWebBasic"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 16384)).Decode(&in); err != nil {
			fail(rw, err)
			return
		}
		old := cloudmode.Load()
		norm, extractedWebKey, err := cloudmode.NormalizeURL(in.URL)
		if err != nil {
			fail(rw, err)
			return
		}
		webURL := strings.TrimSpace(in.WebURL)
		webKeyFromURL := ""
		if webURL != "" {
			webURL, webKeyFromURL, err = cloudmode.NormalizeURL(webURL)
			if err != nil {
				fail(rw, fmt.Errorf("web URL: %w", err))
				return
			}
		}
		sameHost := strings.EqualFold(norm, old.URL)
		cfg := cloudmode.Config{URL: norm, WebURL: webURL}
		sameWebHost := strings.EqualFold(cfg.EffectiveWebURL(), old.EffectiveWebURL())
		if k := strings.TrimSpace(in.AdminKey); k != "" {
			cfg.AdminKey = k
		} else if sameHost {
			cfg.AdminKey = old.AdminKey
		}
		if in.ClearAgentKey {
			cfg.AgentKey = ""
		} else if k := strings.TrimSpace(in.AgentKey); k != "" {
			cfg.AgentKey = k
		} else if sameHost {
			cfg.AgentKey = old.AgentKey
		}
		if in.ClearWebKey {
			cfg.WebKey = ""
		} else if k := strings.TrimSpace(in.WebKey); k != "" {
			cfg.WebKey = k
		} else if webKeyFromURL != "" {
			cfg.WebKey = webKeyFromURL
		} else if extractedWebKey != "" {
			cfg.WebKey = extractedWebKey
		} else if sameHost {
			cfg.WebKey = old.WebKey
		}
		if !in.ClearWebBasic {
			u := strings.TrimSpace(in.WebBasicUser)
			cfg.WebBasicUser = u
			if in.WebBasicPass != "" {
				cfg.WebBasicPass = in.WebBasicPass
			} else if sameWebHost && u != "" && u == old.WebBasicUser {
				cfg.WebBasicPass = old.WebBasicPass
			}
		}
		if !cfg.Configured() {
			fail(rw, errors.New("API key is required"))
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		if _, err := provider.ProbeCloud(ctx, cfg.URL, cfg.AdminKey, cfg.AgentKey, cfg.WebKey); err != nil {
			fail(rw, err)
			return
		}
		if err := cloudmode.Save(cfg); err != nil {
			fail(rw, err)
			return
		}
		cloudState.clearCache()
		cloudState.resetWebSession()
		if _, err := provider.SyncCloudNow(ctx); err != nil {
			log.Printf("cloud: sync after save: %v", err)
		}
		if _, err := library.SyncCloudLibrary(ctx); err != nil && cfg.WebKey == "" {
			log.Printf("cloud: library sync after save: %v", err)
		}
		// Keep local agent catalogs updated to the newly configured cloud URL/key.
		go agent.SyncCatalog()
		writeJSON(rw, currentCloudStatus())
	})
	mux.HandleFunc("POST /api/cloud/sync", func(rw http.ResponseWriter, r *http.Request) {
		cloudState.clearCache()
		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()
		if _, err := provider.SyncCloudNow(ctx); err != nil {
			fail(rw, err)
			return
		}
		if cloudmode.Load().WebKey == "" {
			if _, err := library.SyncCloudLibrary(ctx); err != nil {
				log.Printf("cloud: library sync: %v", err)
			}
		}
		go agent.SyncCatalog()
		writeJSON(rw, currentCloudStatus())
	})
	mux.HandleFunc("POST /api/cloud/forget", func(rw http.ResponseWriter, r *http.Request) {
		if err := cloudmode.Save(cloudmode.Config{}); err != nil {
			fail(rw, err)
			return
		}
		cloudState.clearCache()
		cloudState.resetWebSession()
		provider.ResetCloudCatalog()
		writeJSON(rw, currentCloudStatus())
	})
}

const cloudWebProxy404Msg = "云端地址未将 /api/* 转发到 magpie web（收到 404）；如果 Web 面板在独立域名（如 https://magpie.example.com），请在「Web 地址」中填写"

const cloudWebBasicAuthMsg = "云端 Web 地址开启了 HTTP Basic 认证，请填写或检查 Basic 用户名和密码"

func isBasicAuthChallenge(resp *http.Response) bool {
	return resp.StatusCode == http.StatusUnauthorized &&
		strings.HasPrefix(strings.ToLower(strings.TrimSpace(resp.Header.Get("WWW-Authenticate"))), "basic")
}

func applyBasicAuth(req *http.Request, user, pass string) {
	if user != "" || pass != "" {
		req.SetBasicAuth(user, pass)
	}
}

func isProxyNotFound(status int, ct string, body []byte) bool {
	if status != http.StatusNotFound {
		return false
	}
	trimmed := bytes.ToLower(bytes.TrimSpace(body))
	return strings.Contains(strings.ToLower(ct), "text/html") || bytes.HasPrefix(trimmed, []byte("<"))
}

func writeProxy404(rw http.ResponseWriter) {
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(http.StatusBadGateway)
	_ = json.NewEncoder(rw).Encode(map[string]any{
		"code":  "cloud_web_proxy_404",
		"error": cloudWebProxy404Msg,
	})
}

func probeWebKey(ctx context.Context, baseURL, basicUser, basicPass, webKey string) error {
	cookies, err := exchangeWebCookie(ctx, baseURL, basicUser, basicPass, webKey)
	if err != nil {
		return err
	}
	if len(cookies) == 0 {
		return errors.New("cloud web page did not set a sign-in cookie")
	}
	cl := cloudmode.HTTPClient(10 * time.Second)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/api/state", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	applyBasicAuth(req, basicUser, basicPass)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	resp, err := cl.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if isBasicAuthChallenge(resp) {
		return errors.New(cloudWebBasicAuthMsg)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return errors.New("cloud rejected MAGPIE_WEB_KEY")
	}
	if isProxyNotFound(resp.StatusCode, resp.Header.Get("Content-Type"), snippet) {
		return errors.New(cloudWebProxy404Msg)
	}
	return nil
}

func exchangeWebCookie(ctx context.Context, baseURL, basicUser, basicPass, webKey string) ([]*http.Cookie, error) {
	u, err := url.Parse(strings.TrimRight(baseURL, "/") + "/api/hello")
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("k", webKey)
	u.RawQuery = q.Encode()
	cl := cloudmode.HTTPClient(10 * time.Second)
	cl.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	applyBasicAuth(req, basicUser, basicPass)
	resp, err := cl.Do(req)
	if err != nil {
		return nil, err
	}
	resp.Body.Close()
	var kept []*http.Cookie
	for _, c := range resp.Cookies() {
		if strings.HasPrefix(c.Name, "magpie_web_") {
			kept = append(kept, c)
		}
	}
	if isBasicAuthChallenge(resp) {
		return nil, errors.New(cloudWebBasicAuthMsg)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, errors.New("cloud rejected MAGPIE_WEB_KEY")
	}
	if len(kept) == 0 {
		return nil, fmt.Errorf("cloud web key check answered %d without sign-in cookie", resp.StatusCode)
	}
	return kept, nil
}

func (s *cloudProxyState) webCookies(ctx context.Context, baseURL, basicUser, basicPass, webKey string, refresh bool) ([]*http.Cookie, error) {
	s.mu.Lock()
	if !refresh && s.webURL == baseURL && s.webBasicUser == basicUser && s.webBasicPass == basicPass && s.webKey == webKey && len(s.cookies) > 0 {
		cs := append([]*http.Cookie(nil), s.cookies...)
		s.mu.Unlock()
		return cs, nil
	}
	s.mu.Unlock()
	cs, err := exchangeWebCookie(ctx, baseURL, basicUser, basicPass, webKey)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.webURL, s.webBasicUser, s.webBasicPass, s.webKey, s.cookies = baseURL, basicUser, basicPass, webKey, cs
	s.mu.Unlock()
	return cs, nil
}

type cloudRoute struct {
	target       string
	unwrapData   bool
	cacheTTL     time.Duration
	isWrite      bool
	syncAfter    bool
	rewriteGW    bool
	webOnly      bool
	icon404      bool
	mergeLibrary bool
}

// isCloudLibrarySubroute reports whether path under /api/library/ belongs to
// the 3 cloud-backed Library sections (MCP, Skills, Instructions). All other
// Library sections (hooks, env, subagents, commands, rules, plugins, projects,
// rtk, ctxmode, bili, omp, pi, native, etc.) stay strictly local.
func isCloudLibrarySubroute(path string) bool {
	if !strings.HasPrefix(path, "/api/library/") {
		return false
	}
	sub := strings.TrimPrefix(path, "/api/library/")
	switch {
	// Instructions
	case sub == "instr-preview" || strings.HasPrefix(sub, "instructions/"):
		return true
	// Skills
	case sub == "skill" || strings.HasPrefix(sub, "skills/") || sub == "check/skills" || sub == "market/skills":
		return true
	// MCP
	case strings.HasPrefix(sub, "servers/") || strings.HasPrefix(sub, "mcp/") ||
		sub == "mcp-signin" || strings.HasPrefix(sub, "mcp-signin/") ||
		sub == "mcp-account" || sub == "mcp-signout" ||
		sub == "mcp-icon" || strings.HasPrefix(sub, "mcp-icon/") ||
		sub == "check/servers" || sub == "market/servers":
		return true
	}
	return false
}

// cloudLibraryFields are the top-level keys of /api/library JSON owned by the
// cloud instance (Instructions, MCP, Skills). Local fields (agents, hooks,
// env, subagents, commands, rules, plugins, projects, etc.) are preserved.
var cloudLibraryFields = []string{
	// Instructions
	"instructions",
	// MCP
	"servers", "foundServers",
	"mcpHub", "hubPath", "hubNote", "hubName", "hubAllTools", "hubCode",
	// Skills
	"skills", "skillGroups", "foundSkills", "sameNameSkills",
	"newFoundSkills", "newSkills", "copySkills", "sharedSkills",
	"sharedDir", "autoUpdateSkills", "skillOwnWay",
	"skillRouter", "skillRouterName", "skillRouterNamed",
}

func matchCloudRoute(method, path string) (cloudRoute, bool) {
	if !strings.HasPrefix(path, "/api/") {
		return cloudRoute{}, false
	}
	// Strictly local routes (desktop shell, local agents, local profiles, cloud config).
	switch {
	case path == "/api/cloud" || strings.HasPrefix(path, "/api/cloud/"):
		return cloudRoute{}, false
	case path == "/api/state" || path == "/api/set" || path == "/api/drift":
		return cloudRoute{}, false
	case strings.HasPrefix(path, "/api/agents/"):
		return cloudRoute{}, false
	case strings.HasPrefix(path, "/api/profile/"):
		return cloudRoute{}, false
	case path == "/api/sessions" || strings.HasPrefix(path, "/api/sessions/"):
		// Local agent session transcripts live on this computer.
		return cloudRoute{}, false
	case path == "/api/library" && method == http.MethodGet:
		// Merge cloud Instructions, MCP, and Skills onto local Library view.
		return cloudRoute{webOnly: true, mergeLibrary: true}, true
	case isCloudLibrarySubroute(path):
		return cloudRoute{webOnly: true, mergeLibrary: true}, true
	case strings.HasPrefix(path, "/api/library/"):
		// All remaining Library items (hooks, env, subagents, commands, rules,
		// plugins, projects, rtk, ctxmode, bili, omp, pi, etc.) stay local.
		return cloudRoute{}, false
	case strings.HasPrefix(path, "/api/window/"):
		return cloudRoute{}, false
	case path == "/api/copy" || path == "/api/open" || path == "/api/quit" || path == "/api/quit/disconnect":
		return cloudRoute{}, false
	case path == "/api/cli" || path == "/api/cli-behind/quiet" || path == "/api/notices":
		return cloudRoute{}, false
	case strings.HasPrefix(path, "/api/appearance") || strings.HasPrefix(path, "/api/fonts"):
		return cloudRoute{}, false
	case path == "/api/omarchy" || path == "/api/feedback" || path == "/api/page-away":
		return cloudRoute{}, false
	case strings.HasPrefix(path, "/api/update") || strings.HasPrefix(path, "/api/whats-new"):
		return cloudRoute{}, false
	case strings.HasPrefix(path, "/api/uninstall") || strings.HasPrefix(path, "/api/data-folder"):
		return cloudRoute{}, false
	case strings.HasPrefix(path, "/api/usefor") || strings.HasPrefix(path, "/api/builtins"):
		return cloudRoute{}, false
	case strings.HasPrefix(path, "/api/remote") || strings.HasPrefix(path, "/api/web-page"):
		return cloudRoute{}, false
	case path == "/api/settings" || strings.HasPrefix(path, "/api/settings/"):
		// Keep settings local in cloud-only mode unless WebKey is configured for cloud-only tabs.
		return cloudRoute{}, false
	case path == "/api/sync":
		return cloudRoute{}, false
	case path == "/api/agent-models" || strings.HasPrefix(path, "/api/agent-models/") || path == "/api/agents-off":
		return cloudRoute{}, false
	case strings.HasPrefix(path, "/api/dev"):
		return cloudRoute{}, false
	}

	// Admin API routes (work with Gateway Admin Key alone — no MAGPIE_WEB_KEY required).
	switch {
	case method == http.MethodGet && path == "/api/providers":
		return cloudRoute{target: "/v1/magpie/admin/providers", cacheTTL: 4 * time.Second, rewriteGW: true}, true
	case method == http.MethodPost && strings.HasPrefix(path, "/api/provider/"):
		if path == "/api/provider/key" {
			return cloudRoute{webOnly: true}, true
		}
		return cloudRoute{target: "/v1/magpie/admin" + strings.TrimPrefix(path, "/api"), isWrite: true, syncAfter: true}, true
	case method == http.MethodPost && strings.HasPrefix(path, "/api/keys/"):
		return cloudRoute{target: "/v1/magpie/admin" + strings.TrimPrefix(path, "/api"), isWrite: true, syncAfter: true}, true
	case path == "/api/login/usage" || strings.HasPrefix(path, "/api/login/"):
		return cloudRoute{target: "/v1/magpie/admin" + strings.TrimPrefix(path, "/api"), isWrite: method == http.MethodPost, syncAfter: method == http.MethodPost}, true
	case path == "/api/signin" || strings.HasPrefix(path, "/api/signin/"):
		if path == "/api/signin/import" || path == "/api/signin/export" || path == "/api/signin/claude-token" {
			return cloudRoute{webOnly: true}, true
		}
		return cloudRoute{target: "/v1/magpie/admin" + strings.TrimPrefix(path, "/api"), isWrite: method == http.MethodPost, syncAfter: method == http.MethodPost}, true

	case method == http.MethodGet && path == "/api/groups":
		return cloudRoute{target: "/v1/magpie/admin/routing-groups", cacheTTL: 4 * time.Second}, true
	case method == http.MethodPost && strings.HasPrefix(path, "/api/groups/"):
		return cloudRoute{target: "/v1/magpie/admin/routing-groups/" + strings.TrimPrefix(path, "/api/groups/"), isWrite: true, syncAfter: true}, true

	case method == http.MethodGet && (path == "/api/caller-keys" || path == "/api/caller-keys/models" || path == "/api/caller-keys/account-windows" || path == "/api/caller-keys/mcp"):
		return cloudRoute{target: "/v1/magpie/admin/gateway-keys" + strings.TrimPrefix(path, "/api/caller-keys"), cacheTTL: 4 * time.Second}, true
	case method == http.MethodPost && strings.HasPrefix(path, "/api/caller-keys/"):
		if path == "/api/caller-keys/copy-key" {
			return cloudRoute{webOnly: true}, true
		}
		return cloudRoute{target: "/v1/magpie/admin/gateway-keys/" + strings.TrimPrefix(path, "/api/caller-keys/"), isWrite: true}, true

	case path == "/api/account-groups" || strings.HasPrefix(path, "/api/account-groups/"):
		return cloudRoute{target: "/v1/magpie/admin" + strings.TrimPrefix(path, "/api"), isWrite: method == http.MethodPost, cacheTTL: 4 * time.Second}, true

	// Gateway read endpoints (work with Gateway Key alone).
	case method == http.MethodGet && path == "/api/usage":
		return cloudRoute{target: "/v1/magpie/usage", cacheTTL: 8 * time.Second}, true
	case method == http.MethodGet && path == "/api/usage/requests":
		return cloudRoute{target: "/v1/magpie/usage/requests", cacheTTL: 4 * time.Second}, true
	case method == http.MethodGet && path == "/api/usage/quotas":
		return cloudRoute{target: "/v1/magpie/quotas/cards", unwrapData: true, cacheTTL: 10 * time.Second}, true
	case method == http.MethodPost && path == "/api/usage/quotas/refresh":
		return cloudRoute{target: "/v1/magpie/quotas/refresh", unwrapData: true, isWrite: true}, true
	case method == http.MethodGet && path == "/api/usage/quotas/history":
		return cloudRoute{target: "/v1/magpie/quotas/history", unwrapData: true, cacheTTL: 30 * time.Second}, true

	// Uploaded custom icons: use WebKey if available, else 404 so UI falls back gracefully.
	case method == http.MethodGet && strings.HasPrefix(path, "/api/icons/"):
		return cloudRoute{webOnly: true, icon404: true}, true

	// Features that only exist on cloud magpie web (require MAGPIE_WEB_KEY).
	case strings.HasPrefix(path, "/api/gateway/"):
		return cloudRoute{webOnly: true}, true
	case strings.HasPrefix(path, "/api/usage/"):
		return cloudRoute{webOnly: true}, true
	case strings.HasPrefix(path, "/api/context"):
		return cloudRoute{webOnly: true}, true
	case strings.HasPrefix(path, "/api/archive"):
		return cloudRoute{webOnly: true}, true
	case strings.HasPrefix(path, "/api/plugins"):
		return cloudRoute{webOnly: true}, true
	case strings.HasPrefix(path, "/api/memory"):
		return cloudRoute{webOnly: true}, true
	case strings.HasPrefix(path, "/api/masking"):
		return cloudRoute{webOnly: true}, true
	case strings.HasPrefix(path, "/api/backup") || strings.HasPrefix(path, "/api/davsync") || strings.HasPrefix(path, "/api/autobackup"):
		return cloudRoute{webOnly: true}, true
	}
	return cloudRoute{}, false
}

// cloudProxy intercepts cloud-managed /api/* routes before they touch local
// handlers. In this cloud-only build, unconfigured instances return a clear
// JSON error rather than falling back to local data.
func cloudProxy(next http.Handler) http.Handler {
	client := cloudmode.HTTPClient(45 * time.Second)
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if !CloudOnly {
			next.ServeHTTP(rw, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/api/page-away" && r.URL.Path != "/api/cloud" {
			cloudmode.MarkActive()
		}
		rt, ok := matchCloudRoute(r.Method, r.URL.Path)
		if !ok {
			next.ServeHTTP(rw, r)
			return
		}
		cfg := cloudmode.Load()
		if !cfg.Configured() {
			if rt.icon404 {
				http.NotFound(rw, r)
				return
			}
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusPreconditionRequired)
			_ = json.NewEncoder(rw).Encode(map[string]any{
				"code":  "cloud_not_configured",
				"error": "请先在 设置 → 网络与共享 → 云端服务器 中配置云端地址和 API Key",
			})
			return
		}

		// If the user configured MAGPIE_WEB_KEY, prefer proxying webOnly routes
		// straight to cloud `magpie web` with the sign-in cookie (and no Origin /
		// Sec-Fetch-* headers so webOwnPage passes cleanly).
		if rt.webOnly {
			if cfg.WebKey == "" {
				// Without MAGPIE_WEB_KEY, GET /api/library falls back cleanly to
				// the local Library (which already holds borrowed cloud Skills &
				// Instructions synced via Gateway Key /v1/magpie/library).
				if r.Method == http.MethodGet && r.URL.Path == "/api/library" {
					next.ServeHTTP(rw, r)
					return
				}
				if rt.icon404 {
					http.NotFound(rw, r)
					return
				}
				rw.Header().Set("Content-Type", "application/json")
				rw.WriteHeader(http.StatusNotImplemented)
				_ = json.NewEncoder(rw).Encode(map[string]any{
					"code":  "cloud_web_key_required",
					"error": "此功能需要云端 MAGPIE_WEB_KEY（在 设置 → 网络与共享 → 云端服务器 中选填）",
				})
				return
			}
			if rt.mergeLibrary {
				proxyMergedLibrary(rw, r, next, client, cfg)
				return
			}
			proxyToCloudWeb(rw, r, client, cfg)
			return
		}

		cacheKey := r.Method + " " + rt.target + "?" + r.URL.RawQuery
		if r.Method == http.MethodGet && rt.cacheTTL > 0 {
			if e, hit := cloudState.getCached(cacheKey); hit {
				if e.contentType != "" {
					rw.Header().Set("Content-Type", e.contentType)
				}
				rw.WriteHeader(e.status)
				_, _ = rw.Write(e.body)
				return
			}
			// Coalesce concurrent cache misses so opening Usage/Quotas/Providers
			// does not fan out duplicate 300KB-1MB requests to the cloud server.
			e, ferr := cloudState.doCoalesced(cacheKey, func() (cloudCacheEntry, error) {
				if hit, ok := cloudState.getCached(cacheKey); ok {
					return hit, nil
				}
				startGen := cloudState.gen()
				targetURL := cfg.URL + rt.target
				if r.URL.RawQuery != "" {
					targetURL += "?" + r.URL.RawQuery
				}
				// Use a detached timeout so one cancelled caller doesn't abort
				// other coalesced callers waiting on the same response.
				ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
				defer cancel()
				outReq, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
				if err != nil {
					return cloudCacheEntry{}, err
				}
				outReq.Header.Set("Authorization", "Bearer "+cfg.EffectiveAdminKey())
				outReq.Header.Set("Accept", "application/json")
				resp, err := client.Do(outReq)
				if err != nil {
					cloudmode.SetHealth(false, err.Error())
					return cloudCacheEntry{status: http.StatusBadGateway, contentType: "application/json"}, err
				}
				defer resp.Body.Close()
				body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
				if err != nil {
					return cloudCacheEntry{}, err
				}
				ct := resp.Header.Get("Content-Type")
				if ct == "" {
					ct = "application/json"
				}
				if resp.StatusCode == http.StatusOK {
					cloudmode.SetHealth(true, "")
					if rt.unwrapData {
						body = unwrapJSONData(body)
					}
					if rt.rewriteGW {
						body = rewriteCloudGatewayJSON(body, cfg.URL)
					}
					entry := cloudCacheEntry{
						status:      resp.StatusCode,
						contentType: ct,
						body:        body,
						expires:     time.Now().Add(rt.cacheTTL),
					}
					cloudState.putCachedIfGen(cacheKey, startGen, entry)
					return entry, nil
				}
				return cloudCacheEntry{status: resp.StatusCode, contentType: ct, body: body}, nil
			})
			if ferr != nil {
				if e.status == http.StatusBadGateway {
					rw.Header().Set("Content-Type", "application/json")
					rw.WriteHeader(http.StatusBadGateway)
					_ = json.NewEncoder(rw).Encode(map[string]any{"error": "云端请求失败: " + ferr.Error()})
					return
				}
				fail(rw, ferr)
				return
			}
			if e.contentType != "" {
				rw.Header().Set("Content-Type", e.contentType)
			}
			rw.WriteHeader(e.status)
			_, _ = rw.Write(e.body)
			return
		}

		targetURL := cfg.URL + rt.target
		if r.URL.RawQuery != "" {
			targetURL += "?" + r.URL.RawQuery
		}
		var reqBody []byte
		if r.Body != nil {
			reqBody, _ = io.ReadAll(io.LimitReader(r.Body, 8<<20))
		}
		outReq, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, bytes.NewReader(reqBody))
		if err != nil {
			fail(rw, err)
			return
		}
		outReq.Header.Set("Authorization", "Bearer "+cfg.EffectiveAdminKey())
		outReq.Header.Set("Accept", "application/json")
		if len(reqBody) > 0 {
			if ct := r.Header.Get("Content-Type"); ct != "" {
				outReq.Header.Set("Content-Type", ct)
			} else {
				outReq.Header.Set("Content-Type", "application/json")
			}
		}
		resp, err := client.Do(outReq)
		if err != nil {
			cloudmode.SetHealth(false, err.Error())
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(rw).Encode(map[string]any{"error": "云端请求失败: " + err.Error()})
			return
		}
		defer resp.Body.Close()

		body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		if err != nil {
			fail(rw, err)
			return
		}
		ct := resp.Header.Get("Content-Type")
		if ct == "" {
			ct = "application/json"
		}

		if resp.StatusCode == http.StatusOK {
			cloudmode.SetHealth(true, "")
			if rt.unwrapData {
				body = unwrapJSONData(body)
			}
			if rt.rewriteGW {
				body = rewriteCloudGatewayJSON(body, cfg.URL)
			}
		}
		if rt.isWrite {
			cloudState.clearCache()
			if rt.syncAfter && resp.StatusCode >= 200 && resp.StatusCode < 300 {
				provider.SyncCloudSoon()
			}
		}

		rw.Header().Set("Content-Type", ct)
		rw.WriteHeader(resp.StatusCode)
		_, _ = rw.Write(body)
	})
}

func proxyMergedLibrary(rw http.ResponseWriter, r *http.Request, next http.Handler, client *http.Client, cfg cloudmode.Config) {
	var reqBody []byte
	if r.Body != nil {
		reqBody, _ = io.ReadAll(io.LimitReader(r.Body, 16<<20))
	}
	webBase := cfg.EffectiveWebURL()
	do := func(refresh bool) (*http.Response, error) {
		cookies, err := cloudState.webCookies(r.Context(), webBase, cfg.WebBasicUser, cfg.WebBasicPass, cfg.WebKey, refresh)
		if err != nil {
			return nil, err
		}
		targetURL := webBase + r.URL.Path
		if r.URL.RawQuery != "" {
			targetURL += "?" + r.URL.RawQuery
		}
		outReq, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, bytes.NewReader(reqBody))
		if err != nil {
			return nil, err
		}
		if ct := r.Header.Get("Content-Type"); ct != "" {
			outReq.Header.Set("Content-Type", ct)
		}
		if acc := r.Header.Get("Accept"); acc != "" {
			outReq.Header.Set("Accept", acc)
		}
		applyBasicAuth(outReq, cfg.WebBasicUser, cfg.WebBasicPass)
		for _, c := range cookies {
			outReq.AddCookie(c)
		}
		return client.Do(outReq)
	}
	resp, err := do(false)
	if err == nil && resp.StatusCode == http.StatusUnauthorized && !isBasicAuthChallenge(resp) {
		resp.Body.Close()
		resp, err = do(true)
	}
	if err != nil {
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(rw).Encode(map[string]any{"error": "云端资源库请求失败: " + err.Error()})
		return
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		fail(rw, err)
		return
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/json"
	}
	if isProxyNotFound(resp.StatusCode, ct, body) {
		writeProxy404(rw)
		return
	}
	if resp.StatusCode == http.StatusOK && strings.Contains(ct, "json") {
		if merged, ok := mergeCloudLibraryView(r, next, body); ok {
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusOK)
			_, _ = rw.Write(merged)
			return
		}
	}
	rw.Header().Set("Content-Type", ct)
	rw.WriteHeader(resp.StatusCode)
	_, _ = rw.Write(body)
}

// mergeCloudLibraryView overlays cloud Instructions, MCP, and Skills fields
// onto the local GET /api/library JSON so local agents, hooks, env, subagents,
// commands, rules, plugins, and projects remain intact.
func mergeCloudLibraryView(r *http.Request, next http.Handler, cloudBody []byte) ([]byte, bool) {
	// Skip full JSON parsing for small sub-route responses that don't carry a library view.
	if !bytes.Contains(cloudBody, []byte(`"instructions"`)) {
		return nil, false
	}
	var cloudObj map[string]json.RawMessage
	if err := json.Unmarshal(cloudBody, &cloudObj); err != nil || cloudObj == nil {
		return nil, false
	}
	// Only merge full library view payloads; pass small sub-route responses straight through.
	if _, hasInstr := cloudObj["instructions"]; !hasInstr {
		return nil, false
	}
	_, hasServers := cloudObj["servers"]
	_, hasSkills := cloudObj["skills"]
	if !hasServers && !hasSkills {
		return nil, false
	}
	localReq := httptest.NewRequest(http.MethodGet, "/api/library", nil).WithContext(r.Context())
	rec := httptest.NewRecorder()
	next.ServeHTTP(rec, localReq)
	if rec.Code != http.StatusOK {
		return nil, false
	}
	var localObj map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &localObj); err != nil || localObj == nil {
		return nil, false
	}
	for _, k := range cloudLibraryFields {
		if v, ok := cloudObj[k]; ok {
			localObj[k] = v
		}
	}
	out, err := json.Marshal(localObj)
	if err != nil {
		return nil, false
	}
	return out, true
}

func proxyToCloudWeb(rw http.ResponseWriter, r *http.Request, client *http.Client, cfg cloudmode.Config) {
	var reqBody []byte
	if r.Body != nil {
		reqBody, _ = io.ReadAll(io.LimitReader(r.Body, 16<<20))
	}
	webBase := cfg.EffectiveWebURL()
	do := func(refresh bool) (*http.Response, error) {
		cookies, err := cloudState.webCookies(r.Context(), webBase, cfg.WebBasicUser, cfg.WebBasicPass, cfg.WebKey, refresh)
		if err != nil {
			return nil, err
		}
		targetURL := webBase + r.URL.Path
		if r.URL.RawQuery != "" {
			targetURL += "?" + r.URL.RawQuery
		}
		outReq, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, bytes.NewReader(reqBody))
		if err != nil {
			return nil, err
		}
		if ct := r.Header.Get("Content-Type"); ct != "" {
			outReq.Header.Set("Content-Type", ct)
		}
		if acc := r.Header.Get("Accept"); acc != "" {
			outReq.Header.Set("Accept", acc)
		}
		applyBasicAuth(outReq, cfg.WebBasicUser, cfg.WebBasicPass)
		for _, c := range cookies {
			outReq.AddCookie(c)
		}
		// Never forward Origin or Sec-Fetch-* headers so cloud webOwnPage allows it.
		return client.Do(outReq)
	}
	resp, err := do(false)
	if err == nil && resp.StatusCode == http.StatusUnauthorized && !isBasicAuthChallenge(resp) {
		resp.Body.Close()
		resp, err = do(true)
	}
	if err != nil {
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(rw).Encode(map[string]any{"error": "云端 Web 管理接口请求失败: " + err.Error()})
		return
	}
	defer resp.Body.Close()

	ct := resp.Header.Get("Content-Type")
	if resp.StatusCode == http.StatusNotFound {
		peek, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if isProxyNotFound(resp.StatusCode, ct, peek) {
			writeProxy404(rw)
			return
		}
		if ct != "" {
			rw.Header().Set("Content-Type", ct)
		}
		rw.WriteHeader(resp.StatusCode)
		_, _ = rw.Write(peek)
		_, _ = io.Copy(rw, resp.Body)
		return
	}
	if ct != "" {
		rw.Header().Set("Content-Type", ct)
	}
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		rw.Header().Set("Content-Disposition", cd)
	}
	if r.Method == http.MethodPost && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		cloudState.clearCache()
	}
	rw.WriteHeader(resp.StatusCode)
	fl, _ := rw.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			_, _ = rw.Write(buf[:n])
			if fl != nil {
				fl.Flush()
			}
		}
		if rerr != nil {
			break
		}
	}
}

func unwrapJSONData(body []byte) []byte {
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if json.Unmarshal(body, &env) == nil && len(env.Data) > 0 {
		return env.Data
	}
	return body
}

func rewriteCloudGatewayJSON(body []byte, cloudURL string) []byte {
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		return body
	}
	gw, ok := obj["gateway"].(map[string]any)
	if !ok {
		return body
	}
	gw["url"] = cloudURL
	gw["cloud"] = true
	gw["running"] = true
	gw["mine"] = false
	out, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return out
}
