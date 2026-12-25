package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yetone/magpie/internal/catalog"
	"github.com/yetone/magpie/internal/cloudmode"
	"github.com/yetone/magpie/internal/edit"
	"github.com/yetone/magpie/internal/settings"
)

// CloudOnly marks this build as a cloud-only client: local provider files,
// vendor list fetches, and local gateway execution are bypassed in favor of
// the configured cloud Magpie server's catalog and admin APIs.
const CloudOnly = true

const (
	cloudRefreshEvery = 60 * time.Second
	cloudIdleEvery    = 5 * time.Minute
	cloudIdleAfter    = 3 * time.Minute
	cloudCacheName    = "cloud-catalog.json"
)

type cloudModelsResp struct {
	Data []cloudModel `json:"data"`
}

type cloudModel struct {
	ID              string   `json:"id"`
	DisplayName     string   `json:"display_name"`
	OwnedBy         string   `json:"owned_by"`
	Kind            string   `json:"kind"`
	ContextWindow   int      `json:"context_window"`
	ContextLength   int      `json:"context_length"`
	MaxInputTokens  int      `json:"max_input_tokens"`
	MaxOutputTokens int      `json:"max_output_tokens"`
	Reasoning       bool     `json:"reasoning"`
	ReasoningLevels []string `json:"reasoning_levels"`
	SupportedLevels []struct {
		Effort string `json:"effort"`
	} `json:"supported_reasoning_levels"`
	Modalities struct {
		Input  []string `json:"input"`
		Output []string `json:"output"`
	} `json:"modalities"`
	Pricing map[string]any `json:"pricing"`
}

type cloudProvidersResp struct {
	Providers []cloudProviderRow `json:"providers"`
	Gateway   struct {
		Groups []cloudGatewayGroup `json:"groups"`
	} `json:"gateway"`
}

type cloudProviderRow struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Icon string `json:"icon"`
	Off  bool   `json:"off"`
}

type cloudGatewayGroup struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Icons     []string `json:"icons"`
	Providers []string `json:"providers"`
	Efforts   []string `json:"efforts"`
	Images    bool     `json:"images"`
	Inputs    []string `json:"inputs"`
	Context   int      `json:"context"`
	Output    int      `json:"output"`
	Members   []string `json:"members"`
}

type cloudGroupsResp struct {
	Groups []cloudRoutingGroup `json:"groups"`
}

type cloudRoutingGroup struct {
	ID      string   `json:"id"`
	Ref     string   `json:"ref"`
	Name    string   `json:"name"`
	Icons   []string `json:"icons"`
	Members []string `json:"members"`
	Off     []string `json:"off"`
}

type cloudCacheFile struct {
	URL       string              `json:"url"`
	UpdatedAt time.Time           `json:"updatedAt"`
	Models    []cloudModel        `json:"models"`
	Providers []cloudProviderRow  `json:"providers"`
	Groups    []cloudRoutingGroup `json:"groups"`
	GWGroups  []cloudGatewayGroup `json:"gwGroups"`
}

type cloudSnapshot struct {
	url         string
	hash        string
	catalogHash string
	providers   []Provider
	models      []Entry
	groups      []Entry
	counts      CloudCounts
	loaded      bool
}

type cloudEndpointState struct {
	etag string
	body []byte
}

type cloudSyncCache struct {
	url       string
	models    cloudEndpointState
	providers cloudEndpointState
	groups    cloudEndpointState
	rawHash   string
}

// CloudCounts summarizes the last synced cloud catalog.
type CloudCounts struct {
	Models    int       `json:"models"`
	Providers int       `json:"providers"`
	Groups    int       `json:"groups"`
	UpdatedAt time.Time `json:"updatedAt,omitempty"`
	Changed   bool      `json:"changed,omitempty"`
}

// CloudSyncResult holds a validated catalog fetched by FetchCloud. Call Apply
// after persisting config so Save & Sync needs only one wave of 3 GETs.
type CloudSyncResult struct {
	Counts CloudCounts
	cf     cloudCacheFile
	state  cloudSyncCache
}

var (
	cloudMu         sync.RWMutex
	cloudSnap       cloudSnapshot
	cloudSyncState  cloudSyncCache
	cloudDiskLoaded bool
	cloudSyncing    atomic.Bool
	cloudSyncDirty  atomic.Bool
	cloudSyncGen    atomic.Uint64
	cloudSoonMu     sync.Mutex
	cloudSoonAt     time.Time
)

func cloudCachePath() string { return filepath.Join(settings.Dir(), cloudCacheName) }

func loadCloudSnap() cloudSnapshot {
	cloudMu.RLock()
	needDisk := !cloudDiskLoaded
	cloudMu.RUnlock()
	if needDisk {
		b, err := os.ReadFile(cloudCachePath())
		var cf cloudCacheFile
		var snap cloudSnapshot
		var ok bool
		if err == nil && json.Unmarshal(b, &cf) == nil && cf.URL != "" && strings.EqualFold(cf.URL, cloudmode.TargetURL()) {
			snap = buildCloudSnapshot(cf, "")
			ok = true
		}
		cloudMu.Lock()
		if !cloudDiskLoaded {
			cloudDiskLoaded = true
			if ok && !cloudSnap.loaded {
				cloudSnap = snap
			}
		}
		cloudMu.Unlock()
	}
	cloudMu.RLock()
	snap := cloudSnap
	cloudMu.RUnlock()
	if snap.url != "" && !strings.EqualFold(snap.url, cloudmode.TargetURL()) {
		return cloudSnapshot{}
	}
	return snap
}

// CloudCatalogCounts returns the counts of models, providers, and groups in
// the current cloud catalog snapshot.
func CloudCatalogCounts() CloudCounts {
	return loadCloudSnap().counts
}

// ResetCloudCatalog clears the in-memory and on-disk cloud catalog snapshot.
func ResetCloudCatalog() {
	cloudSyncGen.Add(1)
	cloudSyncDirty.Store(false)
	cloudSoonMu.Lock()
	cloudSoonAt = time.Time{}
	cloudSoonMu.Unlock()
	cloudMu.Lock()
	cloudSnap = cloudSnapshot{}
	cloudSyncState = cloudSyncCache{}
	cloudDiskLoaded = false
	cloudMu.Unlock()
	_ = os.Remove(cloudCachePath())
	Changed()
	catalog.Touched()
}

func cloudProviders() []Provider {
	if !CloudOnly {
		return nil
	}
	return slices.Clone(loadCloudSnap().providers)
}

func cloudModelEntries() []Entry {
	if !CloudOnly {
		return nil
	}
	return slices.Clone(loadCloudSnap().models)
}

func cloudGroupEntries() []Entry {
	if !CloudOnly {
		return nil
	}
	return slices.Clone(loadCloudSnap().groups)
}

func rawCloudHash(baseURL string, models, providers, groups []byte) string {
	h := sha256.New()
	_, _ = io.WriteString(h, baseURL)
	h.Write([]byte{0})
	h.Write(models)
	h.Write([]byte{0})
	h.Write(providers)
	h.Write([]byte{0})
	h.Write(groups)
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return hex.EncodeToString(sum[:8])
}

func canonicalCatalogHash(cf cloudCacheFile) string {
	raw, _ := json.Marshal(struct {
		URL       string              `json:"url"`
		Models    []cloudModel        `json:"models"`
		Providers []cloudProviderRow  `json:"providers"`
		Groups    []cloudRoutingGroup `json:"groups"`
		GWGroups  []cloudGatewayGroup `json:"gwGroups"`
	}{cf.URL, cf.Models, cf.Providers, cf.Groups, cf.GWGroups})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

func buildCloudSnapshot(cf cloudCacheFile, rawHash string) cloudSnapshot {
	base := strings.TrimRight(cf.URL, "/")
	provList := make([]Provider, 0, len(cf.Providers))
	provPtrs := make(map[string]*Provider, len(cf.Providers))

	for _, pr := range cf.Providers {
		if pr.ID == "" {
			continue
		}
		p := Provider{
			ID:        pr.ID,
			Name:      pr.Name,
			Icon:      pr.Icon,
			Off:       pr.Off,
			Key:       "cloud",
			Chat:      base + "/v1",
			Responses: base + "/v1",
			Anthropic: base,
		}
		if p.Name == "" {
			p.Name = pr.ID
		}
		provList = append(provList, p)
	}
	// Ensure pointers point to dedicated copies independent of the returned slice.
	for i := range provList {
		cp := provList[i]
		provPtrs[cp.ID] = &cp
	}

	// Synthetic fallback provider for models/groups whose owned_by isn't in providers.
	fallbackProv := &Provider{
		ID:        "cloud",
		Name:      "Cloud",
		Key:       "cloud",
		Chat:      base + "/v1",
		Responses: base + "/v1",
		Anthropic: base,
	}

	// Index routing-group metadata from both /v1/magpie/admin/providers.gateway.groups
	// and /v1/magpie/admin/routing-groups.
	gwGrpByID := make(map[string]cloudGatewayGroup, len(cf.GWGroups))
	for _, g := range cf.GWGroups {
		if g.ID != "" {
			gwGrpByID[g.ID] = g
		}
	}
	routeGrpByID := make(map[string]cloudRoutingGroup, len(cf.Groups))
	for _, g := range cf.Groups {
		if g.ID != "" {
			routeGrpByID[g.ID] = g
		}
		if g.Ref != "" {
			routeGrpByID[g.Ref] = g
		}
	}

	var modelEntries []Entry
	var groupEntries []Entry
	seen := make(map[string]bool, len(cf.Models))

	for _, m := range cf.Models {
		if m.ID == "" || seen[m.ID] {
			continue
		}
		// Keep chat models (and empty kind = chat) in the primary catalog;
		// non-chat kinds (image/video/embedding/rerank/speech/transcription/decision)
		// are ignored for standard chat agent pickers unless explicitly supported.
		if m.Kind != "" && m.Kind != "chat" {
			continue
		}
		seen[m.ID] = true

		efforts := m.ReasoningLevels
		if len(efforts) == 0 && len(m.SupportedLevels) > 0 {
			for _, lv := range m.SupportedLevels {
				if lv.Effort != "" {
					efforts = append(efforts, lv.Effort)
				}
			}
		}
		ctxWin := m.ContextWindow
		if ctxWin <= 0 {
			ctxWin = m.ContextLength
		}
		if ctxWin <= 0 {
			ctxWin = m.MaxInputTokens
		}
		images := slices.Contains(m.Modalities.Input, "image")
		name := m.DisplayName
		if name == "" {
			name = m.ID
		}

		isGroup := strings.HasPrefix(m.ID, "auto/") || strings.HasPrefix(m.ID, "group/")
		if _, ok := gwGrpByID[m.ID]; ok {
			isGroup = true
		}
		if _, ok := routeGrpByID[m.ID]; ok {
			isGroup = true
		}

		owner, modelPart, hasSlash := strings.Cut(m.ID, "/")
		if !hasSlash {
			owner, modelPart = m.OwnedBy, m.ID
		}
		p := provPtrs[owner]
		if p == nil && m.OwnedBy != "" {
			p = provPtrs[m.OwnedBy]
		}
		if p == nil {
			p = fallbackProv
		}

		e := Entry{
			ID:        m.ID,
			Model:     modelPart,
			Name:      name,
			Default:   name,
			Efforts:   slices.Clone(efforts),
			Provider:  p,
			Images:    images,
			Inputs:    slices.Clone(m.Modalities.Input),
			Outputs:   slices.Clone(m.Modalities.Output),
			Context:   ctxWin,
			Output:    m.MaxOutputTokens,
			Reasoning: m.Reasoning || len(efforts) > 0,
		}
		if images {
			b := true
			e.ImageInput = &b
		}
		if isGroup {
			e.Model = m.ID
			e.Group = m.ID
			e.Named = true
			if gg, ok := gwGrpByID[m.ID]; ok {
				if gg.Name != "" {
					e.Name, e.Default = gg.Name, gg.Name
				}
				if len(gg.Icons) > 0 {
					e.Icons = slices.Clone(gg.Icons)
				}
				if gg.Context > 0 && e.Context <= 0 {
					e.Context = gg.Context
				}
				if gg.Output > 0 && e.Output <= 0 {
					e.Output = gg.Output
				}
				if len(gg.Efforts) > 0 && len(e.Efforts) == 0 {
					e.Efforts = slices.Clone(gg.Efforts)
				}
				if gg.Images {
					e.Images = true
				}
			} else if rg, ok := routeGrpByID[m.ID]; ok {
				if rg.Name != "" {
					e.Name, e.Default = rg.Name, rg.Name
				}
				if len(rg.Icons) > 0 {
					e.Icons = slices.Clone(rg.Icons)
				}
			}
			// Derive icons from group's first provider if still empty.
			if len(e.Icons) == 0 && p.Icon != "" {
				e.Icons = []string{p.Icon}
			}
			groupEntries = append(groupEntries, e)
		} else {
			if p.ID != "cloud" {
				// Attach exposed model IDs to the synthetic provider copy too.
				p.Models = append(p.Models, modelPart)
			}
			modelEntries = append(modelEntries, e)
		}
	}

	catHash := canonicalCatalogHash(cf)

	return cloudSnapshot{
		url:         cf.URL,
		hash:        rawHash,
		catalogHash: catHash,
		providers:   provList,
		models:      modelEntries,
		groups:      groupEntries,
		counts: CloudCounts{
			Models:    len(modelEntries) + len(groupEntries),
			Providers: len(provList),
			Groups:    len(groupEntries),
			UpdatedAt: cf.UpdatedAt,
		},
		loaded: true,
	}
}

func cloudGetRaw(ctx context.Context, client *http.Client, baseURL, path, bearer string, extra map[string]string, ifNoneMatch string) (body []byte, etag string, notModified bool, err error) {
	req, err := cloudmode.NewRequest(ctx, http.MethodGet, baseURL, path, bearer)
	if err != nil {
		return nil, "", false, err
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified {
		return nil, ifNoneMatch, true, nil
	}
	body, err = io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, "", false, err
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(body))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return nil, "", false, fmt.Errorf("%s answered %d: %s", path, resp.StatusCode, msg)
	}
	return body, strings.TrimSpace(resp.Header.Get("ETag")), false, nil
}

var cloudModelHeaders = map[string]string{
	DrawersHeader:     "1",
	VideomakersHeader: "1",
	ServingHeader:     "1",
	PricesHeader:      "1",
	DecidersHeader:    "1",
}

func fetchCloudTriple(ctx context.Context, client *http.Client, baseURL, adminKey, agentKey string, prev cloudSyncCache) (
	mBody, pBody, gBody []byte,
	mTag, pTag, gTag string,
	m304, p304, g304 bool,
	mErr, pErr, gErr error,
) {
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		mBody, mTag, m304, mErr = cloudGetRaw(ctx, client, baseURL, "/v1/models", agentKey, cloudModelHeaders, prev.models.etag)
	}()
	go func() {
		defer wg.Done()
		pBody, pTag, p304, pErr = cloudGetRaw(ctx, client, baseURL, "/v1/magpie/admin/providers", adminKey, nil, prev.providers.etag)
	}()
	go func() {
		defer wg.Done()
		gBody, gTag, g304, gErr = cloudGetRaw(ctx, client, baseURL, "/v1/magpie/admin/routing-groups", adminKey, nil, prev.groups.etag)
	}()
	wg.Wait()
	return
}

// FetchCloud validates baseURL/keys with a single parallel wave of 3 read-only
// GETs without touching local state or disk. Save & Sync calls Apply after
// saving cloud-mode.json so it never double-fetches the same 3 endpoints.
func FetchCloud(ctx context.Context, baseURL, adminKey, agentKey string) (*CloudSyncResult, error) {
	baseURL, _, err := cloudmode.NormalizeURL(baseURL)
	if err != nil {
		return nil, err
	}
	adminKey = strings.TrimSpace(adminKey)
	agentKey = strings.TrimSpace(agentKey)
	if adminKey == "" {
		adminKey = agentKey
	}
	if agentKey == "" {
		agentKey = adminKey
	}
	if adminKey == "" {
		return nil, errors.New("API key is required")
	}
	client := cloudmode.HTTPClient(20 * time.Second)
	mBody, pBody, gBody, mTag, pTag, gTag, _, _, _, mErr, pErr, gErr := fetchCloudTriple(ctx, client, baseURL, adminKey, agentKey, cloudSyncCache{})
	if mErr != nil {
		return nil, fmt.Errorf("model list (/v1/models): %w", mErr)
	}
	var mr cloudModelsResp
	if err := json.Unmarshal(mBody, &mr); err != nil {
		return nil, fmt.Errorf("model list (/v1/models): %w", err)
	}
	var pr cloudProvidersResp
	if pErr == nil {
		if err := json.Unmarshal(pBody, &pr); err != nil {
			log.Printf("cloud: admin providers parse skipped: %v", err)
			pBody, pTag = nil, ""
		}
	} else {
		log.Printf("cloud: admin providers read skipped: %v", pErr)
		pBody, pTag = nil, ""
	}
	var gr cloudGroupsResp
	if gErr == nil {
		if err := json.Unmarshal(gBody, &gr); err != nil {
			log.Printf("cloud: admin routing-groups parse skipped: %v", err)
			gBody, gTag = nil, ""
		}
	} else {
		log.Printf("cloud: admin routing-groups read skipped: %v", gErr)
		gBody, gTag = nil, ""
	}
	cf := cloudCacheFile{
		URL:       baseURL,
		UpdatedAt: time.Now(),
		Models:    mr.Data,
		Providers: pr.Providers,
		Groups:    gr.Groups,
		GWGroups:  pr.Gateway.Groups,
	}
	rawHash := rawCloudHash(baseURL, mBody, pBody, gBody)
	return &CloudSyncResult{
		Counts: CloudCounts{
			Models:    len(mr.Data),
			Providers: len(pr.Providers),
			Groups:    len(gr.Groups),
			UpdatedAt: cf.UpdatedAt,
		},
		cf: cf,
		state: cloudSyncCache{
			url:       baseURL,
			models:    cloudEndpointState{etag: mTag, body: mBody},
			providers: cloudEndpointState{etag: pTag, body: pBody},
			groups:    cloudEndpointState{etag: gTag, body: gBody},
			rawHash:   rawHash,
		},
	}, nil
}

// Apply installs a result returned by FetchCloud into memory and disk.
func (r *CloudSyncResult) Apply() CloudCounts {
	if r == nil {
		return CloudCounts{}
	}
	prevSnap := loadCloudSnap()
	snap := buildCloudSnapshot(r.cf, r.state.rawHash)
	snapLoaded := prevSnap.loaded && strings.EqualFold(prevSnap.url, r.cf.URL)
	catalogChanged := !snapLoaded || snap.catalogHash != prevSnap.catalogHash

	cloudMu.Lock()
	cloudSnap = snap
	cloudSyncState = r.state
	cloudDiskLoaded = true
	cloudMu.Unlock()

	if catalogChanged || !fileExists(cloudCachePath()) {
		if b, err := json.Marshal(r.cf); err == nil {
			_ = os.MkdirAll(filepath.Dir(cloudCachePath()), 0o700)
			_ = edit.WriteAtomic(cloudCachePath(), b)
		}
	}
	cloudmode.SetHealth(true, "")
	if catalogChanged {
		Changed()
		catalog.Touched()
	}
	counts := snap.counts
	counts.Changed = catalogChanged
	return counts
}

// ProbeCloud checks connectivity against baseURL using parallel read-only GET
// requests without modifying local state or cloud data.
func ProbeCloud(ctx context.Context, baseURL, adminKey, agentKey, webKey string) (CloudCounts, error) {
	res, err := FetchCloud(ctx, baseURL, adminKey, agentKey)
	if err != nil {
		return CloudCounts{}, err
	}
	return res.Counts, nil
}

// SyncCloudNow fetches the cloud server's models, providers, and routing groups
// (strictly read-only GETs, with If-None-Match and raw-body hash short-circuits),
// updates snapshots only when changed, and notifies agents on changes.
func SyncCloudNow(ctx context.Context) (CloudCounts, error) {
	return syncCloudNow(ctx, false)
}

// ForceSyncCloudNow is SyncCloudNow without If-None-Match validators so an
// explicit user refresh always reads fresh bodies from the cloud server while
// still skipping disk writes and Changed notifications when bytes are identical.
func ForceSyncCloudNow(ctx context.Context) (CloudCounts, error) {
	return syncCloudNow(ctx, true)
}

func cloudListed() []Listed {
	snap := loadCloudSnap()
	counts := make(map[string]int, len(snap.providers))
	for _, e := range snap.models {
		if e.Provider != nil && e.Provider.ID != "" {
			counts[e.Provider.ID]++
		}
	}
	out := make([]Listed, 0, len(snap.providers))
	for _, p := range snap.providers {
		if p.Off {
			continue
		}
		name := p.Name
		if name == "" {
			name = p.ID
		}
		out = append(out, Listed{ID: p.ID, Name: name, Models: counts[p.ID]})
	}
	return out
}

func refreshCloudAll(ctx context.Context) ([]Listed, error) {
	if !cloudmode.Configured() {
		return nil, nil
	}
	if _, err := ForceSyncCloudNow(ctx); err != nil {
		return nil, err
	}
	return cloudListed(), nil
}

func refreshCloudLists(ctx context.Context) []Listed {
	if !cloudmode.Configured() {
		return nil
	}
	if _, err := ForceSyncCloudNow(ctx); err != nil {
		log.Printf("cloud: refresh lists: %v", err)
	}
	return cloudListed()
}

func syncCloudNow(ctx context.Context, force bool) (CloudCounts, error) {
	startGen := cloudSyncGen.Load()
	cfg := cloudmode.Load()
	if !cfg.Configured() {
		cloudmode.SetHealth(false, "cloud server not configured")
		return CloudCounts{}, errors.New("cloud server not configured")
	}

	prevSnap := loadCloudSnap()
	cloudMu.RLock()
	prev := cloudSyncState
	cloudMu.RUnlock()
	snapLoaded := prevSnap.loaded && strings.EqualFold(prevSnap.url, cfg.URL)
	snapCounts := prevSnap.counts
	snapRawHash := prevSnap.hash
	prevCatalogHash := prevSnap.catalogHash
	if !strings.EqualFold(prev.url, cfg.URL) {
		prev = cloudSyncCache{}
	}

	reqState := prev
	if force {
		reqState = cloudSyncCache{}
	}

	client := cloudmode.HTTPClient(20 * time.Second)
	mBody, pBody, gBody, mTag, pTag, gTag, m304, p304, g304, mErr, pErr, gErr := fetchCloudTriple(
		ctx, client, cfg.URL, cfg.EffectiveAdminKey(), cfg.EffectiveAgentKey(), reqState,
	)
	if mErr != nil {
		cloudmode.SetHealth(false, mErr.Error())
		return CloudCounts{}, mErr
	}
	if pErr != nil {
		log.Printf("cloud: admin providers read skipped: %v", pErr)
	}
	if gErr != nil {
		log.Printf("cloud: admin routing-groups read skipped: %v", gErr)
	}

	// Fast path: every endpoint returned 304 Not Modified and we already have a snapshot.
	if m304 && (p304 || pErr != nil) && (g304 || gErr != nil) && snapLoaded {
		cloudmode.SetHealth(true, "")
		return snapCounts, nil
	}

	nextState := cloudSyncCache{url: cfg.URL}
	if m304 {
		nextState.models = prev.models
	} else {
		nextState.models = cloudEndpointState{etag: mTag, body: mBody}
	}
	switch {
	case p304:
		nextState.providers = prev.providers
	case pErr != nil:
		nextState.providers = prev.providers
	default:
		nextState.providers = cloudEndpointState{etag: pTag, body: pBody}
	}
	switch {
	case g304:
		nextState.groups = prev.groups
	case gErr != nil:
		nextState.groups = prev.groups
	default:
		nextState.groups = cloudEndpointState{etag: gTag, body: gBody}
	}

	rawHash := rawCloudHash(cfg.URL, nextState.models.body, nextState.providers.body, nextState.groups.body)
	nextState.rawHash = rawHash

	// Second fast path: server returned 200 without ETag, but raw bytes are identical.
	if snapLoaded && snapRawHash != "" && rawHash == snapRawHash && fileExists(cloudCachePath()) {
		if cloudSyncGen.Load() != startGen {
			return CloudCounts{}, nil
		}
		cloudMu.Lock()
		cloudSyncState = nextState
		cloudMu.Unlock()
		cloudmode.SetHealth(true, "")
		return snapCounts, nil
	}

	var mr cloudModelsResp
	if len(nextState.models.body) > 0 {
		if err := json.Unmarshal(nextState.models.body, &mr); err != nil {
			cloudmode.SetHealth(false, err.Error())
			return CloudCounts{}, err
		}
	}
	var pr cloudProvidersResp
	if len(nextState.providers.body) > 0 {
		if err := json.Unmarshal(nextState.providers.body, &pr); err != nil {
			log.Printf("cloud: admin providers parse skipped: %v", err)
			nextState.providers = prev.providers
			if len(prev.providers.body) > 0 {
				_ = json.Unmarshal(prev.providers.body, &pr)
			}
		}
	}
	var gr cloudGroupsResp
	if len(nextState.groups.body) > 0 {
		if err := json.Unmarshal(nextState.groups.body, &gr); err != nil {
			log.Printf("cloud: admin routing-groups parse skipped: %v", err)
			nextState.groups = prev.groups
			if len(prev.groups.body) > 0 {
				_ = json.Unmarshal(prev.groups.body, &gr)
			}
		}
	}
	rawHash = rawCloudHash(cfg.URL, nextState.models.body, nextState.providers.body, nextState.groups.body)
	nextState.rawHash = rawHash

	cf := cloudCacheFile{
		URL:       cfg.URL,
		UpdatedAt: time.Now(),
		Models:    mr.Data,
		Providers: pr.Providers,
		Groups:    gr.Groups,
		GWGroups:  pr.Gateway.Groups,
	}
	snap := buildCloudSnapshot(cf, rawHash)

	if cloudSyncGen.Load() != startGen {
		return CloudCounts{}, nil
	}
	catalogChanged := !snapLoaded || snap.catalogHash != prevCatalogHash

	cloudMu.Lock()
	cloudSnap = snap
	cloudSyncState = nextState
	cloudDiskLoaded = true
	cloudMu.Unlock()

	if catalogChanged || !fileExists(cloudCachePath()) {
		if b, err := json.Marshal(cf); err == nil {
			_ = os.MkdirAll(filepath.Dir(cloudCachePath()), 0o700)
			_ = edit.WriteAtomic(cloudCachePath(), b)
		}
	}

	cloudmode.SetHealth(true, "")
	if catalogChanged {
		Changed()
		catalog.Touched()
	}
	counts := snap.counts
	counts.Changed = catalogChanged
	return counts, nil
}

const cloudSoonWait = 300 * time.Millisecond

// SyncCloudSoon triggers a debounced background catalog refresh after a cloud
// write (provider/group/key edit) so local agent pickers stay fresh. Writes
// arriving during the debounce window or an in-flight sync coalesce cleanly
// into one trailing ForceSyncCloudNow pass.
func SyncCloudSoon() {
	cloudSyncDirty.Store(true)
	if !cloudSyncing.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer cloudSyncing.Store(false)
		for {
			for cloudSyncDirty.Swap(false) {
				gen := cloudSyncGen.Load()
				cloudSoonMu.Lock()
				wait := cloudSoonWait - time.Since(cloudSoonAt)
				cloudSoonMu.Unlock()
				if wait > 0 {
					time.Sleep(wait)
					if cloudSyncGen.Load() != gen {
						continue
					}
					cloudSyncDirty.Store(false)
				}
				if cloudSyncGen.Load() != gen {
					continue
				}
				cloudSoonMu.Lock()
				cloudSoonAt = time.Now()
				cloudSoonMu.Unlock()
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				if _, err := ForceSyncCloudNow(ctx); err != nil {
					log.Printf("cloud: refresh after write: %v", err)
				}
				cancel()
			}
			cloudSyncing.Store(false)
			if !cloudSyncDirty.Load() || !cloudSyncing.CompareAndSwap(false, true) {
				return
			}
		}
	}()
}

// KeepCloudSynced refreshes the cloud catalog on startup and periodically,
// backing off when the desktop UI has been idle.
func KeepCloudSynced(ctx context.Context) {
	if cloudmode.Configured() {
		if _, err := SyncCloudNow(ctx); err != nil {
			log.Printf("cloud: initial sync: %v", err)
		}
	}
	nextWait := func() time.Duration {
		if cloudmode.IdleFor() >= cloudIdleAfter {
			return cloudIdleEvery
		}
		return cloudRefreshEvery
	}
	timer := time.NewTimer(nextWait())
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if cloudmode.Configured() {
				cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
				if _, err := SyncCloudNow(cctx); err != nil {
					log.Printf("cloud: periodic sync: %v", err)
				}
				cancel()
			}
			timer.Reset(nextWait())
		}
	}
}
