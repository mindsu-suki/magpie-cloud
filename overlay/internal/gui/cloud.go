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
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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

const (
	cloudCacheMaxEntries = 96
	cloudCacheMaxBytes   = 16 << 20
	cloudStaleKeep       = 5 * time.Minute
	cloudLibraryTTL      = 5 * time.Second
	cloudIconTTL         = 60 * time.Second
)

var cloudCopyBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 32*1024)
		return &b
	},
}

type cloudCacheEntry struct {
	status       int
	contentType  string
	etag         string
	lastModified string
	cacheControl string
	body         []byte
	expires      time.Time
	staleUntil   time.Time
	seq          uint64
}

type cloudFlight struct {
	wg  sync.WaitGroup
	res cloudCacheEntry
	err error
}

type cloudCookieFlight struct {
	wg      sync.WaitGroup
	cookies []*http.Cookie
	err     error
}

type cloudProxyState struct {
	mu           sync.Mutex
	cache        map[string]cloudCacheEntry
	cacheBytes   int64
	cacheGen     uint64
	cacheSeq     uint64
	flights      map[string]*cloudFlight
	cookieFlight map[string]*cloudCookieFlight
	webURL       string
	webKey       string
	webBasicUser string
	webBasicPass string
	cookies      []*http.Cookie
}

var cloudState = &cloudProxyState{
	cache:        make(map[string]cloudCacheEntry),
	flights:      make(map[string]*cloudFlight),
	cookieFlight: make(map[string]*cloudCookieFlight),
}

func init() {
	if CloudOnly {
		library.SetCloudWebMCPSync(func(ctx context.Context) error {
			cfg := cloudmode.Load()
			if !cfg.Configured() || cfg.WebKey == "" {
				return nil
			}
			return syncCloudWebMCP(ctx, cloudmode.HTTPClient(30*time.Second), cfg, false)
		})
	}
}

func (s *cloudProxyState) clearCache() {
	s.mu.Lock()
	s.cache = make(map[string]cloudCacheEntry)
	s.cacheBytes = 0
	s.cacheGen++
	s.mu.Unlock()
}

func (s *cloudProxyState) clearPrefix(prefix string) {
	s.mu.Lock()
	for k, v := range s.cache {
		if strings.HasPrefix(k, prefix) {
			s.cacheBytes -= int64(len(v.body))
			delete(s.cache, k)
		}
	}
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

func (s *cloudProxyState) lookupCached(key string) (fresh cloudCacheEntry, hit bool, stale cloudCacheEntry, hasStale bool) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.cache[key]
	if !ok {
		return cloudCacheEntry{}, false, cloudCacheEntry{}, false
	}
	if !now.After(e.expires) {
		return e, true, cloudCacheEntry{}, false
	}
	if e.etag != "" && !now.After(e.staleUntil) {
		return cloudCacheEntry{}, false, e, true
	}
	s.cacheBytes -= int64(len(e.body))
	delete(s.cache, key)
	return cloudCacheEntry{}, false, cloudCacheEntry{}, false
}

func (s *cloudProxyState) getCached(key string) (cloudCacheEntry, bool) {
	e, hit, _, _ := s.lookupCached(key)
	return e, hit
}

func (s *cloudProxyState) putCachedIfGen(key string, gen uint64, e cloudCacheEntry) {
	if int64(len(e.body)) > cloudCacheMaxBytes/2 {
		return
	}
	now := time.Now()
	if e.staleUntil.IsZero() && e.etag != "" {
		e.staleUntil = now.Add(cloudStaleKeep)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cacheGen != gen {
		return
	}
	s.cacheSeq++
	e.seq = s.cacheSeq
	if prev, ok := s.cache[key]; ok {
		s.cacheBytes -= int64(len(prev.body))
	}
	s.cache[key] = e
	s.cacheBytes += int64(len(e.body))

	if len(s.cache) > cloudCacheMaxEntries || s.cacheBytes > cloudCacheMaxBytes {
		// Pass 1: drop entries past both fresh and stale lifetimes.
		for k, v := range s.cache {
			if k == key {
				continue
			}
			expired := now.After(v.expires) && (v.etag == "" || now.After(v.staleUntil))
			if expired {
				s.cacheBytes -= int64(len(v.body))
				delete(s.cache, k)
			}
		}
		// Pass 2: evict oldest entries until both count and byte budgets hold.
		for len(s.cache) > cloudCacheMaxEntries || s.cacheBytes > cloudCacheMaxBytes {
			var oldestKey string
			var oldestSeq uint64 = ^uint64(0)
			for k, v := range s.cache {
				if k == key {
					continue
				}
				if v.seq < oldestSeq {
					oldestSeq = v.seq
					oldestKey = k
				}
			}
			if oldestKey == "" {
				break
			}
			s.cacheBytes -= int64(len(s.cache[oldestKey].body))
			delete(s.cache, oldestKey)
		}
	}
}

func (s *cloudProxyState) refreshCachedIfGen(key string, gen uint64, ttl time.Duration) (cloudCacheEntry, bool) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cacheGen != gen {
		return cloudCacheEntry{}, false
	}
	e, ok := s.cache[key]
	if !ok {
		return cloudCacheEntry{}, false
	}
	s.cacheSeq++
	e.seq = s.cacheSeq
	e.expires = now.Add(ttl)
	e.staleUntil = now.Add(cloudStaleKeep)
	s.cache[key] = e
	return e, true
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
		var (
			counts provider.CloudCounts
			pErr   error
			webOK  bool
			webErr string
			wg     sync.WaitGroup
		)
		wg.Add(1)
		go func() {
			defer wg.Done()
			counts, pErr = provider.ProbeCloud(ctx, norm, adminKey, agentKey, webKey)
		}()
		if webKey != "" {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := probeWebKey(ctx, effectiveWebURL, webBasicUser, webBasicPass, webKey); err != nil {
					webErr = err.Error()
				} else {
					webOK = true
				}
			}()
		}
		wg.Wait()
		if pErr != nil {
			fail(rw, pErr)
			return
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
		fetched, err := provider.FetchCloud(ctx, cfg.URL, cfg.AdminKey, cfg.AgentKey)
		if err != nil {
			fail(rw, err)
			return
		}
		if err := cloudmode.Save(cfg); err != nil {
			fail(rw, err)
			return
		}
		cloudState.clearCache()
		cloudState.resetWebSession()
		library.ResetCloudMCPState()
		counts := fetched.Apply()
		if cfg.WebKey == "" {
			if _, err := library.SyncCloudLibrary(ctx); err != nil {
				log.Printf("cloud: library sync after save: %v", err)
			}
		}
		// Keep local agent catalogs updated when URL/key changed without a catalogHash change
		// (when counts.Changed is true, Apply already called catalog.Touched()).
		if !counts.Changed && (!strings.EqualFold(cfg.URL, old.URL) || cfg.EffectiveAgentKey() != old.EffectiveAgentKey()) {
			agent.SyncCatalogSoon()
		}
		writeJSON(rw, currentCloudStatus())
	})
	mux.HandleFunc("POST /api/cloud/sync", func(rw http.ResponseWriter, r *http.Request) {
		cloudState.clearCache()
		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()
		if _, err := provider.ForceSyncCloudNow(ctx); err != nil {
			fail(rw, err)
			return
		}
		cfg := cloudmode.Load()
		if cfg.WebKey == "" {
			if _, err := library.SyncCloudLibrary(ctx); err != nil {
				log.Printf("cloud: library sync: %v", err)
			}
		} else if err := syncCloudWebMCP(ctx, cloudmode.HTTPClient(25*time.Second), cfg, true); err != nil {
			log.Printf("cloud: web mcp sync: %v", err)
		}
		writeJSON(rw, currentCloudStatus())
	})
	mux.HandleFunc("POST /api/cloud/forget", func(rw http.ResponseWriter, r *http.Request) {
		if err := cloudmode.Save(cloudmode.Config{}); err != nil {
			fail(rw, err)
			return
		}
		cloudState.clearCache()
		cloudState.resetWebSession()
		library.ResetCloudMCPState()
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

func writeCachedEntry(rw http.ResponseWriter, r *http.Request, e cloudCacheEntry) {
	if e.etag != "" {
		rw.Header().Set("ETag", e.etag)
	}
	if e.lastModified != "" {
		rw.Header().Set("Last-Modified", e.lastModified)
	}
	if e.cacheControl != "" {
		rw.Header().Set("Cache-Control", e.cacheControl)
	}
	if e.status == http.StatusOK && e.etag != "" && etagMatches(r.Header.Get("If-None-Match"), e.etag) {
		rw.WriteHeader(http.StatusNotModified)
		return
	}
	if e.contentType != "" {
		rw.Header().Set("Content-Type", e.contentType)
	}
	rw.WriteHeader(e.status)
	_, _ = rw.Write(e.body)
}

func etagMatches(clientHeader, serverETag string) bool {
	if clientHeader == "" || serverETag == "" {
		return false
	}
	for _, part := range strings.Split(clientHeader, ",") {
		p := strings.TrimSpace(part)
		if p == "*" || p == serverETag {
			return true
		}
	}
	return false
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
	_, _ = io.CopyN(io.Discard, resp.Body, 4096)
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
	sessionKey := baseURL + "\x00" + basicUser + "\x00" + basicPass + "\x00" + webKey
	s.mu.Lock()
	if !refresh && s.webURL == baseURL && s.webBasicUser == basicUser && s.webBasicPass == basicPass && s.webKey == webKey && len(s.cookies) > 0 {
		cs := append([]*http.Cookie(nil), s.cookies...)
		s.mu.Unlock()
		return cs, nil
	}
	if f, ok := s.cookieFlight[sessionKey]; ok {
		s.mu.Unlock()
		f.wg.Wait()
		if f.err != nil {
			return nil, f.err
		}
		return append([]*http.Cookie(nil), f.cookies...), nil
	}
	f := &cloudCookieFlight{}
	f.wg.Add(1)
	s.cookieFlight[sessionKey] = f
	s.mu.Unlock()

	// Detached timeout so one cancelled caller cannot abort other coalesced callers.
	exCtx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	cs, err := exchangeWebCookie(exCtx, baseURL, basicUser, basicPass, webKey)
	cancel()

	f.cookies, f.err = cs, err
	s.mu.Lock()
	if err == nil {
		s.webURL, s.webBasicUser, s.webBasicPass, s.webKey, s.cookies = baseURL, basicUser, basicPass, webKey, cs
	}
	delete(s.cookieFlight, sessionKey)
	s.mu.Unlock()
	f.wg.Done()
	if err != nil {
		return nil, err
	}
	return append([]*http.Cookie(nil), cs...), nil
}

type cloudSyncPartly struct {
	Name   string `json:"name"`
	Unread int    `json:"unread"`
	Keys   int    `json:"keys"`
}

type cloudRoute struct {
	target            string
	unwrapData        bool
	cacheTTL          time.Duration
	isWrite           bool
	syncAfter         bool
	rewriteGW         bool
	webOnly           bool
	preferWeb         bool
	stripQuery        []string
	pluginAsset       bool
	emptyListFallback bool
	localPageImage    bool
	icon404           bool
	mergeLibrary      bool
	cloudSync         bool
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
	case sub == "skill" || strings.HasPrefix(sub, "skills/") || sub == "check/skills" ||
		sub == "market/skills" || sub == "market/skill":
		return true
	// MCP
	case strings.HasPrefix(sub, "servers/") || strings.HasPrefix(sub, "mcp/") ||
		sub == "mcp-signin" || strings.HasPrefix(sub, "mcp-signin/") ||
		sub == "mcp-account" || sub == "mcp-signout" ||
		sub == "mcp-icon" || strings.HasPrefix(sub, "mcp-icon/") ||
		sub == "check/servers" || sub == "market/servers" || sub == "market/server":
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
	"mcpHub", "mcpNoTrack", "hubPath", "hubNote", "hubName",
	"hubAllTools", "hubCode", "hubFindsItself", "hubOnDemandOver", "hubOnDemandQuery",
	// Skills
	"skills", "skillGroups", "foundSkills", "sameNameSkills",
	"newFoundSkills", "newSkills", "copySkills", "sharedSkills",
	"sharedDir", "autoUpdateSkills", "skillOwnWay",
	"skillRouter", "skillRouterName", "skillRouterNamed",
}

// localMCPPartFields are the keys inside a partial MCP response
// ({"part":"mcp","mcp":{...}}) that belong to this computer rather than the
// cloud host. Keeping them local prevents cloud's remote-agent views (e.g. Pi
// marked remote:true on Docker) from overwriting this computer's agents.
var localMCPPartFields = []string{"agents", "projects", "plugins"}

func matchCloudRoute(method, path string) (cloudRoute, bool) {
	if strings.HasPrefix(path, pluginPagePrefix) {
		return cloudRoute{webOnly: true, pluginAsset: true}, true
	}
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
	case path == "/api/plugin-pages/image" && method == http.MethodPost:
		// Copy/save PNGs drawn by cloud plugin pages on this computer.
		return cloudRoute{localPageImage: true}, true
	case (path == "/api/plugin-pages" || path == "/api/plugin-panels") && method == http.MethodGet:
		return cloudRoute{webOnly: true, emptyListFallback: true}, true
	case strings.HasPrefix(path, "/api/plugin-pages/"):
		return cloudRoute{webOnly: true}, true
	case path == "/api/plugin-signin" || strings.HasPrefix(path, "/api/plugin-signin/"):
		return cloudRoute{webOnly: true, syncAfter: method == http.MethodPost}, true
	case path == "/api/settings/plugin-option" || path == "/api/settings/plugin-wallet" || path == "/api/settings/plugin-checkin":
		return cloudRoute{webOnly: true, syncAfter: method == http.MethodPost}, true
	case path == "/api/library" && method == http.MethodGet:
		// Merge cloud Instructions, MCP, and Skills onto local Library view.
		return cloudRoute{webOnly: true, mergeLibrary: true, cacheTTL: cloudLibraryTTL}, true
	case isCloudLibrarySubroute(path):
		ttl := time.Duration(0)
		if method == http.MethodGet && (path == "/api/library/mcp-icon" || strings.HasPrefix(path, "/api/library/mcp-icon/")) {
			ttl = cloudIconTTL
		}
		return cloudRoute{webOnly: true, mergeLibrary: true, cacheTTL: ttl}, true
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
	case method == http.MethodPost && path == "/api/sync":
		return cloudRoute{cloudSync: true}, true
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
	case method == http.MethodPost && path == "/api/providers/arrange":
		return cloudRoute{target: "/v1/magpie/admin/provider/arrange", preferWeb: true, isWrite: true, syncAfter: true}, true
	case method == http.MethodPost && path == "/api/providers/delete":
		return cloudRoute{webOnly: true, isWrite: true, syncAfter: true}, true
	case method == http.MethodPost && strings.HasPrefix(path, "/api/provider/"):
		if path == "/api/provider/key" {
			return cloudRoute{webOnly: true}, true
		}
		return cloudRoute{target: "/v1/magpie/admin" + strings.TrimPrefix(path, "/api"), isWrite: true, syncAfter: true}, true
	case method == http.MethodPost && strings.HasPrefix(path, "/api/keys/"):
		return cloudRoute{target: "/v1/magpie/admin" + strings.TrimPrefix(path, "/api"), isWrite: true, syncAfter: true}, true
	case path == "/api/login/usage" || strings.HasPrefix(path, "/api/login/"):
		return cloudRoute{target: "/v1/magpie/admin" + strings.TrimPrefix(path, "/api"), isWrite: method == http.MethodPost, syncAfter: method == http.MethodPost}, true
	case path == "/api/signin" && method == http.MethodPost:
		return cloudRoute{webOnly: true, syncAfter: true}, true
	case strings.HasPrefix(path, "/api/signin/"):
		if path == "/api/signin/import" || path == "/api/signin/export" || path == "/api/signin/claude-token" {
			return cloudRoute{webOnly: true}, true
		}
		return cloudRoute{target: "/v1/magpie/admin" + strings.TrimPrefix(path, "/api"), preferWeb: true, isWrite: method == http.MethodPost, syncAfter: method == http.MethodPost}, true

	case method == http.MethodGet && path == "/api/groups":
		return cloudRoute{target: "/v1/magpie/admin/routing-groups", cacheTTL: 4 * time.Second}, true
	case method == http.MethodPost && strings.HasPrefix(path, "/api/groups/"):
		action := strings.TrimPrefix(path, "/api/groups/")
		write := !isCloudGroupReadAction(action)
		return cloudRoute{
			target:    "/v1/magpie/admin/routing-groups/" + action,
			preferWeb: true,
			isWrite:   write,
			syncAfter: write,
		}, true

	case method == http.MethodGet && (path == "/api/caller-keys" || path == "/api/caller-keys/models" || path == "/api/caller-keys/account-windows" || path == "/api/caller-keys/mcp"):
		return cloudRoute{target: "/v1/magpie/admin/gateway-keys" + strings.TrimPrefix(path, "/api/caller-keys"), cacheTTL: 4 * time.Second}, true
	case method == http.MethodPost && strings.HasPrefix(path, "/api/caller-keys/"):
		if path == "/api/caller-keys/copy-key" {
			return cloudRoute{webOnly: true}, true
		}
		return cloudRoute{target: "/v1/magpie/admin/gateway-keys/" + strings.TrimPrefix(path, "/api/caller-keys/"), isWrite: true}, true

	case path == "/api/account-groups" || strings.HasPrefix(path, "/api/account-groups/"):
		return cloudRoute{target: "/v1/magpie/admin" + strings.TrimPrefix(path, "/api"), isWrite: method == http.MethodPost, cacheTTL: 4 * time.Second}, true

	// Usage & quotas prefer cloud magpie web when WebKey is set so held gateway
	// keys and strict gateway query rules (#10921) never hide rows or error.
	case method == http.MethodGet && path == "/api/usage":
		return cloudRoute{target: "/v1/magpie/usage", preferWeb: true, cacheTTL: 3 * time.Second, stripQuery: []string{"tz", "via"}}, true
	case method == http.MethodGet && path == "/api/usage/requests":
		return cloudRoute{target: "/v1/magpie/usage/requests", preferWeb: true, cacheTTL: 2 * time.Second, stripQuery: []string{"tz"}}, true
	case method == http.MethodGet && path == "/api/usage/quotas":
		return cloudRoute{target: "/v1/magpie/quotas/cards", preferWeb: true, unwrapData: true, cacheTTL: 10 * time.Second}, true
	case method == http.MethodPost && path == "/api/usage/quotas/refresh":
		return cloudRoute{target: "/v1/magpie/quotas/refresh", preferWeb: true, unwrapData: true, isWrite: true}, true
	case method == http.MethodGet && path == "/api/usage/quotas/history":
		return cloudRoute{target: "/v1/magpie/quotas/history", preferWeb: true, unwrapData: true, cacheTTL: 30 * time.Second}, true

	// Uploaded custom icons: use WebKey if available, else 404 so UI falls back gracefully.
	case method == http.MethodGet && strings.HasPrefix(path, "/api/icons/"):
		return cloudRoute{webOnly: true, icon404: true, cacheTTL: cloudIconTTL}, true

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
		return cloudRoute{webOnly: true, syncAfter: method == http.MethodPost}, true
	case strings.HasPrefix(path, "/api/memory"):
		return cloudRoute{webOnly: true}, true
	case strings.HasPrefix(path, "/api/masking"):
		return cloudRoute{webOnly: true}, true
	case strings.HasPrefix(path, "/api/backup") || strings.HasPrefix(path, "/api/davsync") || strings.HasPrefix(path, "/api/autobackup"):
		return cloudRoute{webOnly: true}, true
	}
	return cloudRoute{}, false
}

func isCloudGroupReadAction(action string) bool {
	switch action {
	case "draft", "plan", "replay", "preview", "history", "community", "updates", "share", "public", "savings":
		return true
	}
	return false
}

var cloudLastFree atomic.Int64

// cloudReleaseMemorySoon returns freed Go heap pages to the OS when the main
// window hides in cloud-only mode, throttled to at most once every 30s.
func cloudReleaseMemorySoon() {
	now := time.Now().UnixNano()
	prev := cloudLastFree.Load()
	if prev > 0 && now-prev < int64(30*time.Second) {
		return
	}
	if !cloudLastFree.CompareAndSwap(prev, now) {
		return
	}
	go debug.FreeOSMemory()
}

func filterRawQuery(raw string, strip []string) string {
	if raw == "" || len(strip) == 0 {
		return raw
	}
	q, err := url.ParseQuery(raw)
	if err != nil {
		return raw
	}
	changed := false
	for _, k := range strip {
		if q.Has(k) {
			q.Del(k)
			changed = true
		}
	}
	if !changed {
		return raw
	}
	return q.Encode()
}

func writeEmptyJSONList(rw http.ResponseWriter) {
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(http.StatusOK)
	_, _ = rw.Write([]byte("[]"))
}

// cloudProxy intercepts cloud-managed /api/* and /_magpie/plugin/* routes
// before they touch local handlers. In this cloud-only build, unconfigured
// instances return a clear JSON error rather than falling back to local data.
func cloudProxy(next http.Handler) http.Handler {
	client := cloudmode.HTTPClient(45 * time.Second)
	assetClient := &http.Client{
		Timeout:       0,
		Transport:     cloudmode.Transport(),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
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
			if r.Method == http.MethodPost && r.URL.Path == "/api/agents/rescan" && cloudmode.Configured() {
				syncCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
				if counts, err := provider.ForceSyncCloudNow(syncCtx); err != nil {
					log.Printf("cloud: agents rescan catalog sync skipped: %v", err)
				} else if counts.Changed {
					cloudState.clearCache()
				}
				cancel()
			}
			next.ServeHTTP(rw, r)
			if r.Method != http.MethodGet && r.Method != http.MethodHead && strings.HasPrefix(r.URL.Path, "/api/library/") {
				cloudState.clearPrefix("LIB GET /api/library")
			}
			return
		}
		if rt.localPageImage {
			shareImage(rw, r, false)
			return
		}
		cfg := cloudmode.Load()
		if !cfg.Configured() {
			if rt.emptyListFallback {
				writeEmptyJSONList(rw)
				return
			}
			if rt.icon404 || rt.pluginAsset {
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
		if rt.cloudSync {
			handleCloudSync(rw, r, client, cfg)
			return
		}

		// If the user configured MAGPIE_WEB_KEY, proxy webOnly and preferWeb
		// routes straight to cloud `magpie web` with the sign-in cookie (and no
		// Origin / Sec-Fetch-* headers so webOwnPage passes cleanly).
		if rt.webOnly || (rt.preferWeb && cfg.WebKey != "") {
			if cfg.WebKey == "" {
				// Without MAGPIE_WEB_KEY, GET /api/library falls back cleanly to
				// the local Library (which already holds borrowed cloud Skills &
				// Instructions synced via Gateway Key /v1/magpie/library).
				if r.Method == http.MethodGet && r.URL.Path == "/api/library" {
					next.ServeHTTP(rw, r)
					return
				}
				if rt.emptyListFallback {
					writeEmptyJSONList(rw)
					return
				}
				if rt.icon404 || rt.pluginAsset {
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
				proxyMergedLibrary(rw, r, next, client, cfg, rt)
				return
			}
			if r.Method == http.MethodGet && rt.cacheTTL > 0 {
				proxyCachedCloudWeb(rw, r, client, cfg, rt)
				return
			}
			useClient := client
			if rt.pluginAsset {
				useClient = assetClient
			}
			proxyToCloudWeb(rw, r, useClient, cfg, rt)
			return
		}

		rawQuery := filterRawQuery(r.URL.RawQuery, rt.stripQuery)
		cacheKey := r.Method + " " + rt.target + "?" + rawQuery
		if r.Method == http.MethodGet && rt.cacheTTL > 0 {
			if e, hit := cloudState.getCached(cacheKey); hit {
				writeCachedEntry(rw, r, e)
				return
			}
			// Coalesce concurrent cache misses so opening Usage/Quotas/Providers
			// does not fan out duplicate 300KB-1MB requests to the cloud server.
			e, ferr := cloudState.doCoalesced(cacheKey, func() (cloudCacheEntry, error) {
				if hit, ok, stale, hasStale := cloudState.lookupCached(cacheKey); ok {
					return hit, nil
				} else {
					startGen := cloudState.gen()
					targetURL := cfg.URL + rt.target
					if rawQuery != "" {
						targetURL += "?" + rawQuery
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
					if hasStale && stale.etag != "" {
						outReq.Header.Set("If-None-Match", stale.etag)
					}
					resp, err := client.Do(outReq)
					if err != nil {
						cloudmode.SetHealth(false, err.Error())
						return cloudCacheEntry{status: http.StatusBadGateway, contentType: "application/json"}, err
					}
					defer resp.Body.Close()
					if hasStale && resp.StatusCode == http.StatusNotModified {
						cloudmode.SetHealth(true, "")
						if refreshed, ok := cloudState.refreshCachedIfGen(cacheKey, startGen, rt.cacheTTL); ok {
							return refreshed, nil
						}
						stale.expires = time.Now().Add(rt.cacheTTL)
						return stale, nil
					}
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
						now := time.Now()
						etag := strings.TrimSpace(resp.Header.Get("ETag"))
						var staleUntil time.Time
						if etag != "" {
							staleUntil = now.Add(cloudStaleKeep)
						}
						entry := cloudCacheEntry{
							status:      resp.StatusCode,
							contentType: ct,
							etag:        etag,
							body:        body,
							expires:     now.Add(rt.cacheTTL),
							staleUntil:  staleUntil,
						}
						cloudState.putCachedIfGen(cacheKey, startGen, entry)
						return entry, nil
					}
					return cloudCacheEntry{status: resp.StatusCode, contentType: ct, body: body}, nil
				}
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
			writeCachedEntry(rw, r, e)
			return
		}

		targetURL := cfg.URL + rt.target
		if rawQuery != "" {
			targetURL += "?" + rawQuery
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

func doCloudWebGET(ctx context.Context, client *http.Client, cfg cloudmode.Config, reqPath, rawQuery, accept, ifNoneMatch string) (*http.Response, error) {
	webBase := cfg.EffectiveWebURL()
	do := func(refresh bool) (*http.Response, error) {
		cookies, err := cloudState.webCookies(ctx, webBase, cfg.WebBasicUser, cfg.WebBasicPass, cfg.WebKey, refresh)
		if err != nil {
			return nil, err
		}
		targetURL := webBase + reqPath
		if rawQuery != "" {
			targetURL += "?" + rawQuery
		}
		outReq, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return nil, err
		}
		if accept != "" {
			outReq.Header.Set("Accept", accept)
		}
		if ifNoneMatch != "" {
			outReq.Header.Set("If-None-Match", ifNoneMatch)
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
	return resp, err
}

func proxyCachedCloudWeb(rw http.ResponseWriter, r *http.Request, client *http.Client, cfg cloudmode.Config, rt cloudRoute) {
	cacheKey := "WEB GET " + r.URL.Path + "?" + r.URL.RawQuery
	if e, hit := cloudState.getCached(cacheKey); hit {
		writeCachedEntry(rw, r, e)
		return
	}
	e, ferr := cloudState.doCoalesced(cacheKey, func() (cloudCacheEntry, error) {
		if hit, ok, stale, hasStale := cloudState.lookupCached(cacheKey); ok {
			return hit, nil
		} else {
			startGen := cloudState.gen()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			inm := ""
			if hasStale {
				inm = stale.etag
			}
			resp, err := doCloudWebGET(ctx, client, cfg, r.URL.Path, r.URL.RawQuery, r.Header.Get("Accept"), inm)
			if err != nil {
				return cloudCacheEntry{status: http.StatusBadGateway, contentType: "application/json"}, err
			}
			defer resp.Body.Close()
			if hasStale && resp.StatusCode == http.StatusNotModified {
				cloudmode.SetHealth(true, "")
				if refreshed, ok := cloudState.refreshCachedIfGen(cacheKey, startGen, rt.cacheTTL); ok {
					return refreshed, nil
				}
				stale.expires = time.Now().Add(rt.cacheTTL)
				return stale, nil
			}
			body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
			if err != nil {
				return cloudCacheEntry{}, err
			}
			ct := resp.Header.Get("Content-Type")
			if isProxyNotFound(resp.StatusCode, ct, body) {
				return cloudCacheEntry{status: http.StatusBadGateway, contentType: "application/json", body: []byte(`{"code":"cloud_web_proxy_404","error":"` + cloudWebProxy404Msg + `"}`)}, nil
			}
			entry := cloudCacheEntry{
				status:       resp.StatusCode,
				contentType:  ct,
				etag:         strings.TrimSpace(resp.Header.Get("ETag")),
				lastModified: resp.Header.Get("Last-Modified"),
				cacheControl: resp.Header.Get("Cache-Control"),
				body:         body,
			}
			if resp.StatusCode == http.StatusOK {
				cloudmode.SetHealth(true, "")
				now := time.Now()
				entry.expires = now.Add(rt.cacheTTL)
				if entry.etag != "" {
					entry.staleUntil = now.Add(cloudStaleKeep)
				}
				cloudState.putCachedIfGen(cacheKey, startGen, entry)
			}
			return entry, nil
		}
	})
	if ferr != nil {
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(rw).Encode(map[string]any{"error": "云端 Web 管理接口请求失败: " + ferr.Error()})
		return
	}
	writeCachedEntry(rw, r, e)
}

func localLibraryPath(rawQuery string) string {
	if rawQuery != "" {
		return "/api/library?" + rawQuery
	}
	return "/api/library"
}

func proxyMergedLibrary(rw http.ResponseWriter, r *http.Request, next http.Handler, client *http.Client, cfg cloudmode.Config, rt cloudRoute) {
	if r.Method == http.MethodGet && rt.cacheTTL > 0 {
		cacheKey := "LIB GET " + r.URL.Path + "?" + r.URL.RawQuery
		if e, hit := cloudState.getCached(cacheKey); hit {
			writeCachedEntry(rw, r, e)
			return
		}
		isRootLib := r.URL.Path == "/api/library"
		e, ferr := cloudState.doCoalesced(cacheKey, func() (cloudCacheEntry, error) {
			if hit, ok, _, _ := cloudState.lookupCached(cacheKey); ok {
				return hit, nil
			}
			startGen := cloudState.gen()
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()

			// Fetch cloud /api/library and local /api/library concurrently so the
			// merge doesn't pay both latencies back-to-back.
			var (
				localRec *httptest.ResponseRecorder
				localWG  sync.WaitGroup
			)
			if isRootLib {
				localWG.Add(1)
				go func() {
					defer localWG.Done()
					localReq := httptest.NewRequest(http.MethodGet, localLibraryPath(r.URL.RawQuery), nil).WithContext(ctx)
					rec := httptest.NewRecorder()
					next.ServeHTTP(rec, localReq)
					localRec = rec
				}()
			}
			resp, err := doCloudWebGET(ctx, client, cfg, r.URL.Path, r.URL.RawQuery, r.Header.Get("Accept"), "")
			if err != nil {
				localWG.Wait()
				return cloudCacheEntry{status: http.StatusBadGateway, contentType: "application/json"}, err
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
			localWG.Wait()
			if err != nil {
				return cloudCacheEntry{}, err
			}
			ct := resp.Header.Get("Content-Type")
			if ct == "" {
				ct = "application/json"
			}
			if isProxyNotFound(resp.StatusCode, ct, body) {
				return cloudCacheEntry{
					status:      http.StatusBadGateway,
					contentType: "application/json",
					body:        []byte(`{"code":"cloud_web_proxy_404","error":"` + cloudWebProxy404Msg + `"}`),
				}, nil
			}
			entry := cloudCacheEntry{
				status:       resp.StatusCode,
				contentType:  ct,
				etag:         strings.TrimSpace(resp.Header.Get("ETag")),
				lastModified: resp.Header.Get("Last-Modified"),
				cacheControl: resp.Header.Get("Cache-Control"),
				body:         body,
			}
			if resp.StatusCode == http.StatusOK && isRootLib && strings.Contains(ct, "json") && localRec != nil && localRec.Code == http.StatusOK {
				var localRes *library.Result
				if mcpHub, servers, ok := extractCloudMCPPayload(body); ok && library.CloudMCPNeedsSync(mcpHub, servers) {
					res, serr := library.SyncCloudMCPIfChanged(mcpHub, servers)
					if serr != nil {
						log.Printf("cloud: local mcp sync on library read: %v", serr)
					} else {
						localRes = res
						if res != nil && len(res.Changed) > 0 {
							localReq := httptest.NewRequest(http.MethodGet, localLibraryPath(r.URL.RawQuery), nil).WithContext(ctx)
							rec := httptest.NewRecorder()
							next.ServeHTTP(rec, localReq)
							if rec.Code == http.StatusOK {
								localRec = rec
							}
						}
					}
				}
				if merged, ok := mergeCloudLibraryBytes(localRec.Body.Bytes(), body, localRes); ok {
					entry.contentType = "application/json"
					entry.etag = ""
					entry.body = merged
				}
			}
			if resp.StatusCode == http.StatusOK {
				now := time.Now()
				entry.expires = now.Add(rt.cacheTTL)
				if entry.etag != "" {
					entry.staleUntil = now.Add(cloudStaleKeep)
				}
				cloudState.putCachedIfGen(cacheKey, startGen, entry)
			}
			return entry, nil
		})
		if ferr != nil {
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(rw).Encode(map[string]any{"error": "云端资源库请求失败: " + ferr.Error()})
			return
		}
		writeCachedEntry(rw, r, e)
		return
	}

	var reqBody []byte
	if r.Body != nil {
		reqBody, _ = io.ReadAll(io.LimitReader(r.Body, 16<<20))
	}
	// Installing a market skill into a local project folder (non-empty "dir")
	// touches the local filesystem and must stay local.
	if r.Method == http.MethodPost && r.URL.Path == "/api/library/market/skill" && hasLocalProjectDir(reqBody) {
		r2 := r.Clone(r.Context())
		r2.Body = io.NopCloser(bytes.NewReader(reqBody))
		next.ServeHTTP(rw, r2)
		cloudState.clearPrefix("LIB GET /api/library")
		return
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
	isWrite := r.Method != http.MethodGet && r.Method != http.MethodHead && resp.StatusCode >= 200 && resp.StatusCode < 300
	if isWrite {
		cloudState.clearCache()
	}
	if resp.StatusCode == http.StatusOK && strings.Contains(ct, "json") {
		var localRes *library.Result
		if isWrite {
			if mcpHub, servers, ok := extractCloudMCPPayload(body); ok {
				res, serr := library.SyncCloudMCP(mcpHub, servers)
				if serr != nil {
					log.Printf("cloud: local mcp sync after %s: %v", r.URL.Path, serr)
				} else {
					localRes = res
				}
			}
		}
		if merged, ok := mergeCloudLibraryView(r, next, body, localRes); ok {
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

func hasLocalProjectDir(reqBody []byte) bool {
	if !bytes.Contains(reqBody, []byte(`"dir"`)) {
		return false
	}
	var in struct {
		Dir string `json:"dir"`
	}
	return json.Unmarshal(reqBody, &in) == nil && strings.TrimSpace(in.Dir) != ""
}

func isFullLibraryPayload(cloudBody []byte) (map[string]json.RawMessage, bool) {
	if !bytes.Contains(cloudBody, []byte(`"instructions"`)) {
		return nil, false
	}
	var cloudObj map[string]json.RawMessage
	if err := json.Unmarshal(cloudBody, &cloudObj); err != nil || cloudObj == nil {
		return nil, false
	}
	if _, hasInstr := cloudObj["instructions"]; !hasInstr {
		return nil, false
	}
	_, hasServers := cloudObj["servers"]
	_, hasSkills := cloudObj["skills"]
	if !hasServers && !hasSkills {
		return nil, false
	}
	return cloudObj, true
}

func isMCPPartPayload(cloudBody []byte) (map[string]json.RawMessage, map[string]json.RawMessage, bool) {
	if !bytes.Contains(cloudBody, []byte(`"part"`)) || !bytes.Contains(cloudBody, []byte(`"mcp"`)) {
		return nil, nil, false
	}
	var cloudObj map[string]json.RawMessage
	if err := json.Unmarshal(cloudBody, &cloudObj); err != nil || cloudObj == nil {
		return nil, nil, false
	}
	var part string
	if err := json.Unmarshal(cloudObj["part"], &part); err != nil || part != "mcp" {
		return nil, nil, false
	}
	var mcpObj map[string]json.RawMessage
	if err := json.Unmarshal(cloudObj["mcp"], &mcpObj); err != nil || mcpObj == nil {
		return nil, nil, false
	}
	return cloudObj, mcpObj, true
}

func extractCloudMCPPayload(cloudBody []byte) (bool, []library.Server, bool) {
	var src map[string]json.RawMessage
	if _, mcpObj, ok := isMCPPartPayload(cloudBody); ok {
		src = mcpObj
	} else if fullObj, ok := isFullLibraryPayload(cloudBody); ok {
		src = fullObj
	} else {
		return false, nil, false
	}
	rawServers, ok := src["servers"]
	if !ok {
		return false, nil, false
	}
	trimmed := bytes.TrimSpace(rawServers)
	if !bytes.HasPrefix(trimmed, []byte("[")) {
		return false, nil, false
	}
	var servers []library.Server
	if err := json.Unmarshal(trimmed, &servers); err != nil {
		return false, nil, false
	}
	var mcpHub bool
	if rawHub, ok := src["mcpHub"]; ok {
		_ = json.Unmarshal(rawHub, &mcpHub)
	}
	return mcpHub, servers, true
}

func appendUniqueProblems(base, extra []library.Problem) []library.Problem {
	if len(extra) == 0 {
		return base
	}
	out := slices.Clone(base)
	for _, p := range extra {
		dup := slices.ContainsFunc(out, func(x library.Problem) bool {
			return x.Agent == p.Agent && x.What == p.What && x.Error == p.Error
		})
		if !dup {
			out = append(out, p)
		}
	}
	return out
}

func mergeLocalMCPResult(obj map[string]json.RawMessage, localRes *library.Result) {
	if localRes == nil || (len(localRes.Changed) == 0 && len(localRes.Problems) == 0) {
		return
	}
	var resObj map[string]json.RawMessage
	if raw, ok := obj["result"]; ok && len(raw) > 0 && string(bytes.TrimSpace(raw)) != "null" {
		_ = json.Unmarshal(raw, &resObj)
	}
	if resObj == nil {
		resObj = map[string]json.RawMessage{}
	}
	if len(localRes.Changed) > 0 {
		var changed []string
		if raw, ok := resObj["changed"]; ok {
			_ = json.Unmarshal(raw, &changed)
		}
		for _, id := range localRes.Changed {
			if !slices.Contains(changed, id) {
				changed = append(changed, id)
			}
		}
		if b, err := json.Marshal(changed); err == nil {
			resObj["changed"] = b
		}
	}
	if len(localRes.Problems) > 0 {
		var rProbs []library.Problem
		if raw, ok := resObj["problems"]; ok {
			_ = json.Unmarshal(raw, &rProbs)
		}
		rProbs = appendUniqueProblems(rProbs, localRes.Problems)
		if b, err := json.Marshal(rProbs); err == nil {
			resObj["problems"] = b
		}

		var topProbs []library.Problem
		if raw, ok := obj["problems"]; ok {
			_ = json.Unmarshal(raw, &topProbs)
		}
		topProbs = appendUniqueProblems(topProbs, localRes.Problems)
		if b, err := json.Marshal(topProbs); err == nil {
			obj["problems"] = b
		}
	}
	if b, err := json.Marshal(resObj); err == nil {
		obj["result"] = b
	}
}

func mergeMCPPartBytes(localBody, cloudBody []byte, localRes *library.Result) ([]byte, bool) {
	cloudObj, mcpObj, ok := isMCPPartPayload(cloudBody)
	if !ok {
		return nil, false
	}
	var localObj map[string]json.RawMessage
	if err := json.Unmarshal(localBody, &localObj); err != nil || localObj == nil {
		return nil, false
	}
	for _, k := range localMCPPartFields {
		if v, ok := localObj[k]; ok {
			mcpObj[k] = v
		}
	}
	mcpBytes, err := json.Marshal(mcpObj)
	if err != nil {
		return nil, false
	}
	cloudObj["mcp"] = mcpBytes
	mergeLocalMCPResult(cloudObj, localRes)
	out, err := json.Marshal(cloudObj)
	if err != nil {
		return nil, false
	}
	return out, true
}

func mergeCloudLibraryBytes(localBody, cloudBody []byte, localRes *library.Result) ([]byte, bool) {
	cloudObj, ok := isFullLibraryPayload(cloudBody)
	if !ok {
		return nil, false
	}
	var localObj map[string]json.RawMessage
	if err := json.Unmarshal(localBody, &localObj); err != nil || localObj == nil {
		return nil, false
	}
	for _, k := range cloudLibraryFields {
		if v, ok := cloudObj[k]; ok {
			localObj[k] = v
		}
	}
	if v, ok := cloudObj["result"]; ok {
		localObj["result"] = v
	}
	if v, ok := cloudObj["problems"]; ok {
		var cloudProbs, localProbs []library.Problem
		_ = json.Unmarshal(v, &cloudProbs)
		if lv, lok := localObj["problems"]; lok {
			_ = json.Unmarshal(lv, &localProbs)
		}
		if merged := appendUniqueProblems(localProbs, cloudProbs); len(merged) > 0 {
			if b, err := json.Marshal(merged); err == nil {
				localObj["problems"] = b
			}
		}
	}
	mergeLocalMCPResult(localObj, localRes)
	out, err := json.Marshal(localObj)
	if err != nil {
		return nil, false
	}
	return out, true
}

// mergeCloudLibraryView overlays cloud Instructions, MCP, and Skills fields
// onto the local GET /api/library JSON (or keeps local agents/projects/plugins
// inside a partial {"part":"mcp"} reply) so local agents, hooks, env,
// subagents, commands, rules, plugins, and projects remain intact.
func mergeCloudLibraryView(r *http.Request, next http.Handler, cloudBody []byte, localRes *library.Result) ([]byte, bool) {
	_, _, isMCPPart := isMCPPartPayload(cloudBody)
	_, isFull := isFullLibraryPayload(cloudBody)
	if !isMCPPart && !isFull {
		return nil, false
	}
	path := "/api/library"
	if isMCPPart {
		path = "/api/library?glance=1"
	}
	localReq := httptest.NewRequest(http.MethodGet, path, nil).WithContext(r.Context())
	rec := httptest.NewRecorder()
	next.ServeHTTP(rec, localReq)
	if rec.Code != http.StatusOK {
		return nil, false
	}
	if isMCPPart {
		return mergeMCPPartBytes(rec.Body.Bytes(), cloudBody, localRes)
	}
	return mergeCloudLibraryBytes(rec.Body.Bytes(), cloudBody, localRes)
}

func syncCloudWebMCP(ctx context.Context, client *http.Client, cfg cloudmode.Config, force bool) error {
	if !cfg.Configured() || cfg.WebKey == "" {
		return nil
	}
	resp, err := doCloudWebGET(ctx, client, cfg, "/api/library", "glance=1", "application/json", "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.CopyN(io.Discard, resp.Body, 4096)
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(body))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return fmt.Errorf("cloud web /api/library answered %d: %s", resp.StatusCode, msg)
	}
	mcpHub, servers, ok := extractCloudMCPPayload(body)
	if !ok {
		return nil
	}
	if force {
		_, err = library.SyncCloudMCP(mcpHub, servers)
		return err
	}
	_, err = library.SyncCloudMCPIfChanged(mcpHub, servers)
	return err
}

func proxyToCloudWeb(rw http.ResponseWriter, r *http.Request, client *http.Client, cfg cloudmode.Config, rt cloudRoute) {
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
		if inm := r.Header.Get("If-None-Match"); inm != "" {
			outReq.Header.Set("If-None-Match", inm)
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
		if strings.HasPrefix(r.URL.Path, "/api/") && isProxyNotFound(resp.StatusCode, ct, peek) {
			writeProxy404(rw)
			return
		}
		if ct != "" {
			rw.Header().Set("Content-Type", ct)
		}
		for _, v := range resp.Header.Values("Content-Security-Policy") {
			rw.Header().Add("Content-Security-Policy", v)
		}
		if xcto := resp.Header.Get("X-Content-Type-Options"); xcto != "" {
			rw.Header().Set("X-Content-Type-Options", xcto)
		}
		if rp := resp.Header.Get("Referrer-Policy"); rp != "" {
			rw.Header().Set("Referrer-Policy", rp)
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
	if et := resp.Header.Get("ETag"); et != "" {
		rw.Header().Set("ETag", et)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "" {
		rw.Header().Set("Cache-Control", cc)
	}
	if lm := resp.Header.Get("Last-Modified"); lm != "" {
		rw.Header().Set("Last-Modified", lm)
	}
	for _, v := range resp.Header.Values("Content-Security-Policy") {
		rw.Header().Add("Content-Security-Policy", v)
	}
	if xcto := resp.Header.Get("X-Content-Type-Options"); xcto != "" {
		rw.Header().Set("X-Content-Type-Options", xcto)
	}
	if rp := resp.Header.Get("Referrer-Policy"); rp != "" {
		rw.Header().Set("Referrer-Policy", rp)
	}
	if loc := resp.Header.Get("Location"); loc != "" {
		rw.Header().Set("Location", loc)
	}
	if xab := resp.Header.Get("X-Accel-Buffering"); xab != "" {
		rw.Header().Set("X-Accel-Buffering", xab)
	}
	if resp.ContentLength >= 0 {
		rw.Header().Set("Content-Length", fmt.Sprint(resp.ContentLength))
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		cloudState.clearCache()
		if rt.syncAfter {
			provider.SyncCloudSoon()
		}
	}
	rw.WriteHeader(resp.StatusCode)
	if resp.StatusCode == http.StatusNotModified {
		return
	}
	streaming := strings.Contains(strings.ToLower(ct), "text/event-stream") ||
		(resp.ContentLength < 0 && (strings.Contains(r.URL.Path, "trace") || strings.Contains(r.URL.Path, pageServicePath)))
	fl, _ := rw.(http.Flusher)
	bufPtr := cloudCopyBufPool.Get().(*[]byte)
	buf := *bufPtr
	defer cloudCopyBufPool.Put(bufPtr)
	if !streaming || fl == nil {
		_, _ = io.CopyBuffer(rw, resp.Body, buf)
		return
	}
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			_, _ = rw.Write(buf[:n])
			fl.Flush()
		}
		if rerr != nil {
			break
		}
	}
}

func cloudWebSync(ctx context.Context, client *http.Client, cfg cloudmode.Config) ([]string, []cloudSyncPartly, error) {
	webBase := cfg.EffectiveWebURL()
	do := func(refresh bool) (*http.Response, error) {
		cookies, err := cloudState.webCookies(ctx, webBase, cfg.WebBasicUser, cfg.WebBasicPass, cfg.WebKey, refresh)
		if err != nil {
			return nil, err
		}
		outReq, err := http.NewRequestWithContext(ctx, http.MethodPost, webBase+"/api/sync", bytes.NewReader([]byte("{}")))
		if err != nil {
			return nil, err
		}
		outReq.Header.Set("Content-Type", "application/json")
		outReq.Header.Set("Accept", "application/json")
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
		return nil, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(body))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return nil, nil, fmt.Errorf("cloud web /api/sync answered %d: %s", resp.StatusCode, msg)
	}
	var out struct {
		Unread []string          `json:"unread"`
		Partly []cloudSyncPartly `json:"partly"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, nil, err
	}
	return out.Unread, out.Partly, nil
}

func handleCloudSync(rw http.ResponseWriter, r *http.Request, client *http.Client, cfg cloudmode.Config) {
	cloudState.clearCache()
	var (
		unread []string
		partly []cloudSyncPartly
	)
	if cfg.WebKey != "" {
		webCtx, webCancel := context.WithTimeout(r.Context(), 35*time.Second)
		var err error
		unread, partly, err = cloudWebSync(webCtx, client, cfg)
		webCancel()
		if err != nil {
			log.Printf("cloud: web /api/sync skipped: %v", err)
		}
	}
	syncCtx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	if _, err := provider.ForceSyncCloudNow(syncCtx); err != nil {
		fail(rw, err)
		return
	}
	if cfg.WebKey == "" {
		if _, err := library.SyncCloudLibrary(syncCtx); err != nil {
			log.Printf("cloud: library sync: %v", err)
		}
	} else if err := syncCloudWebMCP(syncCtx, client, cfg, false); err != nil {
		log.Printf("cloud: web mcp sync: %v", err)
	}
	cloudState.clearCache()
	writeJSON(rw, struct {
		stateJSON
		Unread []string          `json:"unread,omitempty"`
		Partly []cloudSyncPartly `json:"partly,omitempty"`
	}{state(), unread, partly})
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

// rewriteCloudGatewayJSON rewrites only the small top-level "gateway" object
// using json.RawMessage so large "providers" arrays stay untouched and unparsed.
func rewriteCloudGatewayJSON(body []byte, cloudURL string) []byte {
	if !bytes.Contains(body, []byte(`"gateway"`)) {
		return body
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return body
	}
	rawGW, ok := obj["gateway"]
	if !ok || len(rawGW) == 0 {
		return body
	}
	var gw map[string]any
	if err := json.Unmarshal(rawGW, &gw); err != nil || gw == nil {
		return body
	}
	gw["url"] = cloudURL
	gw["cloud"] = true
	gw["running"] = true
	gw["mine"] = false
	newGW, err := json.Marshal(gw)
	if err != nil {
		return body
	}
	obj["gateway"] = newGW
	out, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return out
}
