// Package cloudmode holds the client-only cloud server configuration shared by
// gateway, provider, agent, and gui without introducing import cycles.
//
// In this build the local Magpie process never starts a listening gateway:
// every agent writes the configured cloud server URL and API key directly, and
// the desktop UI reads and edits the cloud instance through its APIs.
package cloudmode

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yetone/magpie/internal/edit"
	"github.com/yetone/magpie/internal/settings"
)

// Config is persisted in cloud-mode.json beside settings.json (mode 0600).
// It is never placed in settings.json so backups and sync cannot leak secrets.
type Config struct {
	URL          string `json:"url"`
	AdminKey     string `json:"adminKey,omitempty"`
	AgentKey     string `json:"agentKey,omitempty"`
	WebKey       string `json:"webKey,omitempty"`
	WebURL       string `json:"webUrl,omitempty"`
	WebBasicUser string `json:"webBasicUser,omitempty"`
	WebBasicPass string `json:"webBasicPass,omitempty"`
}

// EffectiveWebURL returns the cloud `magpie web` base URL: WebURL when set
// (e.g. a separate Web domain behind Basic Auth), otherwise URL.
func (c Config) EffectiveWebURL() string {
	if u := strings.TrimSpace(c.WebURL); u != "" {
		return u
	}
	return strings.TrimSpace(c.URL)
}

// EffectiveAgentKey returns the key written into local agent configs:
// AgentKey when set, otherwise AdminKey.
func (c Config) EffectiveAgentKey() string {
	if k := strings.TrimSpace(c.AgentKey); k != "" {
		return k
	}
	return strings.TrimSpace(c.AdminKey)
}

// EffectiveAdminKey returns the key used for cloud /v1/magpie/* and
// /v1/magpie/admin/* requests: AdminKey when set, otherwise AgentKey.
func (c Config) EffectiveAdminKey() string {
	if k := strings.TrimSpace(c.AdminKey); k != "" {
		return k
	}
	return strings.TrimSpace(c.AgentKey)
}

// Configured reports whether a cloud URL and at least one API key are set.
func (c Config) Configured() bool {
	return strings.TrimSpace(c.URL) != "" && (c.EffectiveAdminKey() != "" || c.EffectiveAgentKey() != "")
}

// File returns the path of cloud-mode.json.
func File() string { return filepath.Join(settings.Dir(), "cloud-mode.json") }

// loadStatEvery avoids calling os.Stat on every hot-path lookup (gateway.URL,
// agentKey, IsTarget, IsCloudKey, cloudProxy middleware). Save updates the
// cached entry immediately; external edits are picked up within a second.
const loadStatEvery = time.Second

type cachedConfig struct {
	path      string
	mod       time.Time
	size      int64
	checkedAt int64 // UnixNano of the last os.Stat check
	ok        bool
	cfg       Config
}

var (
	cacheMu  sync.Mutex
	cachePtr atomic.Pointer[cachedConfig]

	// lastHealthy records whether the most recent cloud sync/probe succeeded.
	lastHealthy atomic.Bool
	// lastError holds the most recent cloud error message ("" when ok).
	lastError atomic.Value // string
	// lastSync holds UnixNano of the last successful catalog sync.
	lastSync atomic.Int64
	// lastActive holds UnixNano of the most recent user/UI API activity.
	lastActive atomic.Int64
)

func init() {
	lastError.Store("")
	lastActive.Store(time.Now().UnixNano())
}

// MarkActive records recent UI activity so background cloud sync stays responsive
// while active and backs off when the window is idle/hidden.
func MarkActive() {
	lastActive.Store(time.Now().UnixNano())
}

// IdleFor returns how long has passed since MarkActive was last called.
func IdleFor() time.Duration {
	ns := lastActive.Load()
	if ns <= 0 {
		return 0
	}
	d := time.Since(time.Unix(0, ns))
	if d < 0 {
		return 0
	}
	return d
}

// SetHealth updates the cached runtime connectivity state shown in the UI.
func SetHealth(ok bool, errMsg string) {
	lastHealthy.Store(ok)
	lastError.Store(errMsg)
	if ok {
		lastSync.Store(time.Now().UnixNano())
	}
}

// Health returns whether the last cloud contact succeeded, its error text,
// and the time of the last successful sync.
func Health() (ok bool, errMsg string, at time.Time) {
	ok = lastHealthy.Load()
	errMsg, _ = lastError.Load().(string)
	if ns := lastSync.Load(); ns > 0 {
		at = time.Unix(0, ns)
	}
	return ok, errMsg, at
}

// Load reads cloud-mode.json with a lock-free atomic fast path and throttled
// stat checks so hot paths like gateway.URL() and agent key checks avoid
// repeated Windows filesystem syscalls.
func Load() Config {
	p := File()
	now := time.Now().UnixNano()
	if cur := cachePtr.Load(); cur != nil && cur.path == p {
		if now-cur.checkedAt < int64(loadStatEvery) {
			return cur.cfg
		}
	}

	fi, err := os.Stat(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			cacheMu.Lock()
			cachePtr.Store(&cachedConfig{path: p, checkedAt: now})
			cacheMu.Unlock()
			return Config{}
		}
		if cur := cachePtr.Load(); cur != nil && cur.path == p && cur.ok {
			return cur.cfg
		}
		return Config{}
	}
	if cur := cachePtr.Load(); cur != nil && cur.ok && cur.path == p && cur.mod.Equal(fi.ModTime()) && cur.size == fi.Size() {
		cachePtr.CompareAndSwap(cur, &cachedConfig{
			path:      cur.path,
			mod:       cur.mod,
			size:      cur.size,
			checkedAt: now,
			ok:        true,
			cfg:       cur.cfg,
		})
		return cur.cfg
	}

	cacheMu.Lock()
	defer cacheMu.Unlock()
	if cur := cachePtr.Load(); cur != nil && cur.ok && cur.path == p && cur.mod.Equal(fi.ModTime()) && cur.size == fi.Size() {
		return cur.cfg
	}

	b, err := os.ReadFile(p)
	if err != nil {
		if cur := cachePtr.Load(); cur != nil && cur.path == p && cur.ok {
			return cur.cfg
		}
		return Config{}
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		if cur := cachePtr.Load(); cur != nil && cur.path == p && cur.ok {
			return cur.cfg
		}
		return Config{}
	}
	c.URL = normalizeQuiet(c.URL)
	if c.WebURL != "" {
		c.WebURL = normalizeQuiet(c.WebURL)
	}
	c.AdminKey = strings.TrimSpace(c.AdminKey)
	c.AgentKey = strings.TrimSpace(c.AgentKey)
	c.WebKey = strings.TrimSpace(c.WebKey)
	c.WebBasicUser = strings.TrimSpace(c.WebBasicUser)

	cachePtr.Store(&cachedConfig{
		path:      p,
		mod:       fi.ModTime(),
		size:      fi.Size(),
		checkedAt: now,
		ok:        true,
		cfg:       c,
	})
	return c
}

// Save writes cloud-mode.json with 0600 permissions and refreshes the cache.
// Passing an empty URL removes cloud-mode.json.
func Save(c Config) error {
	p := File()
	c.AdminKey = strings.TrimSpace(c.AdminKey)
	c.AgentKey = strings.TrimSpace(c.AgentKey)
	c.WebKey = strings.TrimSpace(c.WebKey)
	c.WebURL = strings.TrimSpace(c.WebURL)
	c.WebBasicUser = strings.TrimSpace(c.WebBasicUser)
	if strings.TrimSpace(c.URL) == "" {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		cacheMu.Lock()
		cachePtr.Store(&cachedConfig{path: p, checkedAt: time.Now().UnixNano()})
		cacheMu.Unlock()
		SetHealth(false, "")
		return nil
	}
	norm, webKey, err := NormalizeURL(c.URL)
	if err != nil {
		return err
	}
	c.URL = norm
	if c.WebKey == "" && webKey != "" {
		c.WebKey = webKey
	}
	if c.WebURL != "" {
		wnorm, wkey, err := NormalizeURL(c.WebURL)
		if err != nil {
			return fmt.Errorf("web URL: %w", err)
		}
		c.WebURL = wnorm
		if c.WebKey == "" && wkey != "" {
			c.WebKey = wkey
		}
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	if f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600); err == nil {
		f.Close()
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	if err := edit.WriteAtomic(p, append(b, '\n')); err != nil {
		return err
	}
	_ = os.Chmod(p, 0o600)

	fi, _ := os.Stat(p)
	entry := &cachedConfig{
		path:      p,
		checkedAt: time.Now().UnixNano(),
		ok:        true,
		cfg:       c,
	}
	if fi != nil {
		entry.mod, entry.size = fi.ModTime(), fi.Size()
	}
	cacheMu.Lock()
	cachePtr.Store(entry)
	cacheMu.Unlock()
	return nil
}

// TargetURL returns the normalized cloud server base URL (without trailing
// slash) when configured, or "" when not configured yet.
func TargetURL() string {
	return Load().URL
}

// Configured reports whether cloud-mode.json has a cloud URL and key.
func Configured() bool {
	return Load().Configured()
}

// EffectiveAgentKey returns the API key written into local agent configs.
func EffectiveAgentKey() string {
	return Load().EffectiveAgentKey()
}

// EffectiveAdminKey returns the API key used for cloud management/read APIs.
func EffectiveAdminKey() string {
	return Load().EffectiveAdminKey()
}

// IsTarget reports whether raw points to the configured cloud server URL
// (ignoring trailing slashes and optional /v1 suffix).
func IsTarget(raw string) bool {
	target := TargetURL()
	if target == "" || strings.TrimSpace(raw) == "" {
		return false
	}
	return strings.EqualFold(stripBase(raw), target)
}

// IsCloudKey reports whether k equals the configured AdminKey or AgentKey.
func IsCloudKey(k string) bool {
	k = strings.TrimSpace(k)
	if k == "" {
		return false
	}
	c := Load()
	for _, want := range [2]string{c.AdminKey, c.AgentKey} {
		if want != "" && len(k) == len(want) && subtle.ConstantTimeCompare([]byte(k), []byte(want)) == 1 {
			return true
		}
	}
	return false
}

// NormalizeURL validates and normalizes a cloud server address. If the user
// pasted a `magpie web` link containing `?k=...`, the extracted key is
// returned separately as webKey. Plain http:// is allowed only for loopback,
// private LAN, .local, single-label hosts, or Tailscale addresses.
func NormalizeURL(raw string) (base, webKey string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", errors.New("cloud server URL is required")
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return "", "", fmt.Errorf("%q is not a valid URL such as https://magpie.example.com", raw)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", "", fmt.Errorf("cloud server URL must use http:// or https://, not %s://", u.Scheme)
	}
	if u.User != nil {
		return "", "", errors.New("cloud server URL must not contain credentials")
	}
	if u.Scheme == "http" && !allowPlainHTTP(u.Hostname()) {
		return "", "", fmt.Errorf("%s is not a local or private host: use https:// so keys are encrypted in transit", u.Hostname())
	}
	q := u.Query()
	webKey = strings.TrimSpace(q.Get("k"))
	u.RawQuery = ""
	u.Fragment = ""
	u.RawFragment = ""
	p := strings.TrimRight(u.Path, "/")
	for _, suf := range []string{
		"/v1/magpie/admin", "/v1/magpie",
		"/v1/models", "/v1/chat/completions", "/v1/responses", "/v1/messages",
		"/v1",
	} {
		if b, ok := strings.CutSuffix(p, suf); ok {
			p = b
			break
		}
	}
	u.Path = p
	return strings.TrimRight(u.String(), "/"), webKey, nil
}

func normalizeQuiet(raw string) string {
	b, _, err := NormalizeURL(raw)
	if err != nil {
		return strings.TrimRight(strings.TrimSpace(raw), "/")
	}
	return b
}

func stripBase(raw string) string {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	for _, suf := range []string{"/v1/models", "/v1/chat/completions", "/v1/responses", "/v1/messages", "/v1"} {
		if b, ok := strings.CutSuffix(raw, suf); ok {
			raw = b
			break
		}
	}
	return strings.TrimRight(raw, "/")
}

var tailnetNets = []*net.IPNet{
	{IP: net.IPv4(100, 64, 0, 0).To4(), Mask: net.CIDRMask(10, 32)},
	{IP: net.ParseIP("fd7a:115c:a1e0::"), Mask: net.CIDRMask(48, 128)},
}

func allowPlainHTTP(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	if h == "localhost" || strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".ts.net") || (!strings.Contains(h, ".") && net.ParseIP(h) == nil) {
		return true
	}
	ip := net.ParseIP(h)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() {
		return true
	}
	for _, n := range tailnetNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// sharedTransport is reused across all cloud HTTP clients (including updater
// requests) so TLS and HTTP/2 connections stay pooled instead of re-handshaking
// on every poll. Larger socket buffers reduce syscall overhead on big payloads.
var sharedTransport = &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	MaxIdleConns:          32,
	MaxIdleConnsPerHost:   16,
	IdleConnTimeout:       90 * time.Second,
	TLSHandshakeTimeout:   10 * time.Second,
	ExpectContinueTimeout: time.Second,
	ReadBufferSize:        64 << 10,
	WriteBufferSize:       64 << 10,
	ForceAttemptHTTP2:     true,
}

// Transport returns the shared pooled HTTP/2 transport for callers that need
// custom client settings such as Timeout: 0 (large downloads) or CheckRedirect.
func Transport() *http.Transport {
	return sharedTransport
}

// HTTPClient returns an HTTP client for cloud requests sharing the pooled
// HTTP/2 transport. It deliberately does not send Origin or Sec-Fetch-* headers
// so Magpie's admin API and web guard accept calls from the desktop backend.
func HTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: sharedTransport,
	}
}

// NewRequest builds an authenticated request to the cloud API endpoint path
// using the given bearer key.
func NewRequest(ctx context.Context, method, baseURL, path, bearer string) (*http.Request, error) {
	u := strings.TrimRight(baseURL, "/") + "/" + strings.TrimLeft(path, "/")
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	req.Header.Set("Accept", "application/json")
	return req, nil
}
