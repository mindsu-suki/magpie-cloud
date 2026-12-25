package library

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yetone/magpie/internal/cloudmode"
	"github.com/yetone/magpie/internal/gateway"
)

const (
	// CloudBorrowID is the borrow source key used when merging the configured
	// cloud server's shared Library (/v1/magpie/library) into the local Library.
	CloudBorrowID = "cloud"

	cloudLibraryPath      = "/v1/magpie/library"
	cloudLibraryMax       = 48 << 20
	cloudLibraryWait      = 60 * time.Second
	cloudLibraryEvery     = 60 * time.Second
	cloudLibraryIdleEvery = 5 * time.Minute
	cloudLibraryIdleAfter = 3 * time.Minute
)

var (
	cloudWebMCPSync atomic.Pointer[func(context.Context) error]
	cloudMCPSyncMu  sync.Mutex
	cloudMCPHashMu  sync.Mutex
	cloudMCPLast    string
)

// SetCloudWebMCPSync registers the GUI-layer callback used by
// KeepCloudLibrarySynced when WebKey is configured so background polling
// keeps local agent MCP configs aligned with cloud MCP servers.
func SetCloudWebMCPSync(fn func(context.Context) error) {
	if fn == nil {
		cloudWebMCPSync.Store(nil)
		return
	}
	cloudWebMCPSync.Store(&fn)
}

// ResetCloudMCPState clears the cached cloud MCP sync hash so the next read
// or background tick reconciles local agent configs against the cloud server.
func ResetCloudMCPState() {
	cloudMCPHashMu.Lock()
	cloudMCPLast = ""
	cloudMCPHashMu.Unlock()
}

func cloudHostName(baseURL string) string {
	if u, err := url.Parse(baseURL); err == nil && u.Host != "" {
		return u.Host
	}
	return "cloud"
}

func cloudInternalMagpieURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	h := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	loopback := h == "localhost"
	if !loopback {
		if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
			loopback = true
		}
	}
	if !loopback {
		return false
	}
	return strings.HasPrefix(u.Path, "/mcp/magpie/") || strings.HasPrefix(u.Path, "/mcp/run/")
}

func cloudHostOnlyCommand(cmd string) bool {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return true
	}
	return runtime.GOOS == "windows" && strings.HasPrefix(cmd, "/")
}

// cloudDirectRunnable reports whether s from the cloud Library can safely be
// written as a direct MCP server entry in a local agent's config on this host.
func cloudDirectRunnable(s Server) bool {
	if s.Hidden || s.Name == "" || s.Plugin != "" || s.Bridge != "" {
		return false
	}
	switch s.Transport {
	case "http", "sse":
		return strings.TrimSpace(s.URL) != "" && !cloudInternalMagpieURL(s.URL)
	case "stdio":
		return !s.Local && strings.TrimSpace(s.Command) != "" && !ownServer(&s) && !cloudHostOnlyCommand(s.Command)
	default:
		return false
	}
}

func uniqueSortedStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := slices.Clone(in)
	slices.Sort(out)
	out = slices.Compact(out)
	return slices.DeleteFunc(out, func(s string) bool { return s == "" })
}

func cloneCloudServer(s Server) Server {
	c := s
	c.Args = slices.Clone(s.Args)
	c.Env = maps.Clone(s.Env)
	c.Headers = maps.Clone(s.Headers)
	c.Agents = uniqueSortedStrings(s.Agents)
	c.DisabledTools = slices.Clone(s.DisabledTools)
	if len(s.Accounts) > 0 {
		c.Accounts = make([]Account, len(s.Accounts))
		for i, a := range s.Accounts {
			c.Accounts[i] = Account{
				ID:      a.ID,
				Name:    a.Name,
				Headers: maps.Clone(a.Headers),
			}
		}
	}
	if s.OAuth != nil {
		oa := *s.OAuth
		c.OAuth = &oa
	}
	if s.Shared != nil {
		sh := Start{
			Command: s.Shared.Command,
			Args:    slices.Clone(s.Shared.Args),
			Env:     maps.Clone(s.Shared.Env),
		}
		c.Shared = &sh
	}
	c.Plugin = ""
	c.Bridge = ""
	c.Bundle = ""
	c.Hidden = false
	c.Paused = nil
	c.OwnIcon = ""
	return c
}

type cloudMCPHashServer struct {
	Name           string            `json:"name"`
	Transport      string            `json:"transport"`
	Command        string            `json:"command,omitempty"`
	Args           []string          `json:"args,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	URL            string            `json:"url,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"`
	Account        string            `json:"account,omitempty"`
	Accounts       []Account         `json:"accounts,omitempty"`
	Agents         []string          `json:"agents,omitempty"`
	DisabledTools  []string          `json:"disabledTools,omitempty"`
	StartupTimeout int               `json:"startupTimeout,omitempty"`
	CallTimeout    int               `json:"callTimeout,omitempty"`
	Local          bool              `json:"local,omitempty"`
	Hub            string            `json:"hub,omitempty"`
	Hidden         bool              `json:"hidden,omitempty"`
	Plugin         string            `json:"plugin,omitempty"`
	Bridge         string            `json:"bridge,omitempty"`
}

func cloudMCPCanonicalHash(cfg cloudmode.Config, mcpHub bool, servers []Server) string {
	items := make([]cloudMCPHashServer, 0, len(servers))
	for _, s := range servers {
		if s.Name == "" {
			continue
		}
		items = append(items, cloudMCPHashServer{
			Name:           s.Name,
			Transport:      s.Transport,
			Command:        s.Command,
			Args:           s.Args,
			Env:            s.Env,
			URL:            s.URL,
			Headers:        s.Headers,
			Account:        s.Account,
			Accounts:       s.Accounts,
			Agents:         uniqueSortedStrings(s.Agents),
			DisabledTools:  uniqueSortedStrings(s.DisabledTools),
			StartupTimeout: s.StartupTimeout,
			CallTimeout:    s.CallTimeout,
			Local:          s.Local,
			Hub:            s.Hub,
			Hidden:         s.Hidden,
			Plugin:         s.Plugin,
			Bridge:         s.Bridge,
		})
	}
	slices.SortFunc(items, func(a, b cloudMCPHashServer) int { return strings.Compare(a.Name, b.Name) })
	raw, _ := json.Marshal(struct {
		URL     string               `json:"url"`
		Key     string               `json:"key"`
		MCPHub  bool                 `json:"mcpHub"`
		Servers []cloudMCPHashServer `json:"servers"`
	}{
		URL:     cfg.URL,
		Key:     cfg.EffectiveAgentKey(),
		MCPHub:  mcpHub,
		Servers: items,
	})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

// CloudMCPNeedsSync reports whether the given cloud MCP router flag and server
// list differ from the last state synced into local agent MCP configs.
func CloudMCPNeedsSync(mcpHub bool, servers []Server) bool {
	cfg := cloudmode.Load()
	if !cfg.Configured() {
		return false
	}
	h := cloudMCPCanonicalHash(cfg, mcpHub, servers)
	cloudMCPHashMu.Lock()
	same := cloudMCPLast != "" && cloudMCPLast == h
	cloudMCPHashMu.Unlock()
	return !same
}

// SyncCloudMCPIfChanged reconciles local agent MCP configs with cloud MCP
// state only when the canonical cloud MCP hash changed since the last sync.
func SyncCloudMCPIfChanged(mcpHub bool, servers []Server) (*Result, error) {
	return syncCloudMCP(mcpHub, servers, false)
}

// SyncCloudMCP mirrors cloud MCP router state and locally runnable cloud MCP
// servers (such as direct HTTP/SSE servers like Figma) into local library.json
// and writes local agents' MCP configs via syncMCPOnly.
func SyncCloudMCP(mcpHub bool, servers []Server) (*Result, error) {
	return syncCloudMCP(mcpHub, servers, true)
}

func syncCloudMCP(mcpHub bool, servers []Server, force bool) (*Result, error) {
	cfg := cloudmode.Load()
	if !cfg.Configured() {
		return nil, nil
	}
	h := cloudMCPCanonicalHash(cfg, mcpHub, servers)
	if !force {
		cloudMCPHashMu.Lock()
		same := cloudMCPLast != "" && cloudMCPLast == h
		cloudMCPHashMu.Unlock()
		if same {
			return nil, nil
		}
	}

	cloudMCPSyncMu.Lock()
	defer cloudMCPSyncMu.Unlock()

	if !force {
		cloudMCPHashMu.Lock()
		same := cloudMCPLast != "" && cloudMCPLast == h
		cloudMCPHashMu.Unlock()
		if same {
			return nil, nil
		}
	}

	res, err := changeMCP(func(l *Library) error {
		targets := Targets()
		hubOK := map[string]bool{}
		if mcpHub {
			cloudHasMagpie := slices.ContainsFunc(servers, func(s Server) bool {
				return !s.Hidden && s.Name == HubEntry
			})
			if !cloudHasMagpie {
				probe := &Library{MCPHub: true, Applied: l.Applied}
				for _, t := range targets {
					if t.MCP == nil {
						continue
					}
					a := l.applied(t.Agent.ID)
					entries, err := t.MCP.entries()
					if err != nil {
						continue
					}
					hs := probe.hubServerFor(t)
					if probe.hubWhy(t, a, entries, hs) == "" {
						hubOK[t.Agent.ID] = true
					}
				}
			}
		}

		mirrored := make([]*Server, 0, len(servers))
		seen := make(map[string]bool, len(servers))
		hubBaseURL := strings.TrimRight(cfg.URL, "/") + gateway.HubMCPPath
		for _, s := range servers {
			if s.Name == "" || s.Hidden || seen[s.Name] {
				continue
			}
			seen[s.Name] = true
			agents := uniqueSortedStrings(s.Agents)

			switch {
			case s.Hub == HubDirect:
				if !cloudDirectRunnable(s) {
					continue
				}
				c := cloneCloudServer(s)
				c.Hub = HubDirect
				c.Agents = agents
				mirrored = append(mirrored, &c)

			case mcpHub:
				// Routed cloud servers are reached via the cloud MCP router
				// (https://<cloud>/mcp/magpie/hub/<agent>). Keep only local
				// hub-capable agents so syncMCP writes the router entry and
				// never writes cloud-only commands or internal URLs directly.
				var routed []string
				for _, id := range agents {
					if hubOK[id] {
						routed = append(routed, id)
					}
				}
				if len(routed) == 0 {
					continue
				}
				if ownServer(&s) && !usesWSLPaths(&s) {
					c := Server{
						Name:        s.Name,
						Transport:   "stdio",
						Command:     magpieCommand,
						Args:        slices.Clone(s.Args),
						Agents:      routed,
						CallTimeout: s.CallTimeout,
					}
					mirrored = append(mirrored, &c)
					continue
				}
				u := hubBaseURL
				if (s.Transport == "http" || s.Transport == "sse") && strings.TrimSpace(s.URL) != "" && !cloudInternalMagpieURL(s.URL) {
					u = s.URL
				}
				c := Server{
					Name:        s.Name,
					Transport:   "http",
					URL:         u,
					Agents:      routed,
					CallTimeout: s.CallTimeout,
				}
				mirrored = append(mirrored, &c)

			default:
				// Cloud MCP router is off: sync only servers directly runnable
				// from this computer.
				if !cloudDirectRunnable(s) {
					continue
				}
				c := cloneCloudServer(s)
				c.Hub = ""
				c.Agents = agents
				mirrored = append(mirrored, &c)
			}
		}

		l.MCPHub = mcpHub
		l.MCP = mirrored
		return nil
	})
	if err == nil && (res == nil || len(Failed(res.Problems)) == 0) {
		cloudMCPHashMu.Lock()
		cloudMCPLast = h
		cloudMCPHashMu.Unlock()
	}
	return res, err
}

// SyncCloudLibrary performs a read-only GET of <cloud>/v1/magpie/library (with
// ETag / If-None-Match support) and merges cloud-shared instruction sets and
// skills into the local Library through Borrow(). Existing local items with
// the same name or user edits are preserved untouched.
func SyncCloudLibrary(ctx context.Context) (*BorrowResult, error) {
	cfg := cloudmode.Load()
	if !cfg.Configured() {
		return nil, errors.New("cloud server not configured")
	}
	seen := seenBorrow(CloudBorrowID)
	tag := ""
	if !strings.HasPrefix(seen, "sum:") {
		tag = seen
	}

	req, err := cloudmode.NewRequest(ctx, http.MethodGet, cfg.URL, cloudLibraryPath, cfg.EffectiveAdminKey())
	if err != nil {
		return nil, err
	}
	if tag != "" {
		req.Header.Set("If-None-Match", tag)
	}
	client := cloudmode.HTTPClient(cloudLibraryWait)
	resp, err := client.Do(req)
	if err != nil {
		setBorrowNote(CloudBorrowID, err.Error())
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		return &BorrowResult{}, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, cloudLibraryMax))
	if err != nil {
		setBorrowNote(CloudBorrowID, err.Error())
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(body))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		err = fmt.Errorf("%s answered %d: %s", cloudLibraryPath, resp.StatusCode, msg)
		setBorrowNote(CloudBorrowID, err.Error())
		return nil, err
	}

	etag := strings.TrimSpace(resp.Header.Get("ETag"))
	now := etag
	if now == "" {
		h := sha256.Sum256(body)
		now = "sum:" + hex.EncodeToString(h[:16])
	}
	if now == seen {
		return &BorrowResult{}, nil
	}

	var b Bundle
	if err := json.Unmarshal(body, &b); err != nil {
		err = fmt.Errorf("cloud Library response is invalid JSON: %w", err)
		setBorrowNote(CloudBorrowID, err.Error())
		return nil, err
	}
	// Cloud MCP servers run on the cloud host, not locally.
	b.MCP = nil
	if !BorrowedOn()[CloudBorrowID] {
		if _, err := SetBorrow(CloudBorrowID, true); err != nil {
			setBorrowNote(CloudBorrowID, err.Error())
			return nil, err
		}
	}
	takenIn.Add(1)
	r, err := Borrow(CloudBorrowID, cloudHostName(cfg.URL), &b)
	if err != nil {
		setSeenBorrow(CloudBorrowID, "")
		setBorrowNote(CloudBorrowID, err.Error())
		return nil, err
	}
	setSeenBorrow(CloudBorrowID, now)
	note := ""
	if len(r.Kept) > 0 {
		note = "kept as yours: " + strings.Join(r.Kept, ", ")
	}
	setBorrowNote(CloudBorrowID, note)
	return r, nil
}

// KeepCloudLibrarySynced pulls cloud-shared skills and instructions as a
// read-only fallback when MAGPIE_WEB_KEY is not configured. When WebKey IS
// configured, GET /api/library merges live cloud MCP, Skills, and Instructions
// directly, and the registered cloudWebMCPSync callback keeps local agent MCP
// configs (including direct servers like Figma) aligned in the background.
func KeepCloudLibrarySynced(ctx context.Context) {
	syncIfNeeded := func() {
		cfg := cloudmode.Load()
		if !cfg.Configured() {
			return
		}
		if cfg.WebKey != "" {
			if fn := cloudWebMCPSync.Load(); fn != nil {
				cctx, cancel := context.WithTimeout(ctx, cloudLibraryWait)
				if err := (*fn)(cctx); err != nil {
					log.Printf("library: cloud mcp sync: %v", err)
				}
				cancel()
			}
			return
		}
		cctx, cancel := context.WithTimeout(ctx, cloudLibraryWait)
		if _, err := SyncCloudLibrary(cctx); err != nil {
			log.Printf("library: cloud sync: %v", err)
		}
		cancel()
	}
	syncIfNeeded()
	nextWait := func() time.Duration {
		if cloudmode.IdleFor() >= cloudLibraryIdleAfter {
			return cloudLibraryIdleEvery
		}
		return cloudLibraryEvery
	}
	timer := time.NewTimer(nextWait())
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			syncIfNeeded()
			timer.Reset(nextWait())
		}
	}
}
