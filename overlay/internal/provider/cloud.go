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
	ID              string `json:"id"`
	DisplayName     string `json:"display_name"`
	OwnedBy         string `json:"owned_by"`
	Kind            string `json:"kind"`
	ContextWindow   int    `json:"context_window"`
	ContextLength   int    `json:"context_length"`
	MaxInputTokens  int    `json:"max_input_tokens"`
	MaxOutputTokens int    `json:"max_output_tokens"`
	Reasoning       bool   `json:"reasoning"`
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
	Off     bool     `json:"off"`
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
	url       string
	hash      string
	providers []Provider
	models    []Entry
	groups    []Entry
	counts    CloudCounts
	loaded    bool
}

// CloudCounts summarizes the last synced cloud catalog.
type CloudCounts struct {
	Models    int       `json:"models"`
	Providers int       `json:"providers"`
	Groups    int       `json:"groups"`
	UpdatedAt time.Time `json:"updatedAt,omitempty"`
}

var (
	cloudMu       sync.RWMutex
	cloudSnap     cloudSnapshot
	cloudDiskOnce sync.Once
	cloudSyncing  atomic.Bool
	cloudSoonMu   sync.Mutex
	cloudSoonAt   time.Time
)

func cloudCachePath() string { return filepath.Join(settings.Dir(), cloudCacheName) }

func loadCloudSnap() cloudSnapshot {
	cloudDiskOnce.Do(func() {
		if b, err := os.ReadFile(cloudCachePath()); err == nil {
			var cf cloudCacheFile
			if json.Unmarshal(b, &cf) == nil && cf.URL != "" && strings.EqualFold(cf.URL, cloudmode.TargetURL()) {
				snap := buildCloudSnapshot(cf)
				cloudMu.Lock()
				if !cloudSnap.loaded {
					cloudSnap = snap
				}
				cloudMu.Unlock()
			}
		}
	})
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
	cloudMu.Lock()
	cloudSnap = cloudSnapshot{}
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

func buildCloudSnapshot(cf cloudCacheFile) cloudSnapshot {
	base := strings.TrimRight(cf.URL, "/")
	provByID := make(map[string]cloudProviderRow, len(cf.Providers))
	provList := make([]Provider, 0, len(cf.Providers))
	provPtrs := make(map[string]*Provider, len(cf.Providers))

	for _, pr := range cf.Providers {
		if pr.ID == "" {
			continue
		}
		provByID[pr.ID] = pr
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
	// Ensure pointers point to the stable slice elements (or dedicated copies).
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

	raw, _ := json.Marshal(struct {
		URL       string
		Models    []cloudModel
		Providers []cloudProviderRow
		Groups    []cloudRoutingGroup
	}{cf.URL, cf.Models, cf.Providers, cf.Groups})
	sum := sha256.Sum256(raw)

	return cloudSnapshot{
		url:       cf.URL,
		hash:      hex.EncodeToString(sum[:8]),
		providers: provList,
		models:    modelEntries,
		groups:    groupEntries,
		counts: CloudCounts{
			Models:    len(modelEntries) + len(groupEntries),
			Providers: len(provList),
			Groups:    len(groupEntries),
			UpdatedAt: cf.UpdatedAt,
		},
		loaded: true,
	}
}

func cloudGetJSON(ctx context.Context, client *http.Client, baseURL, path, bearer string, extra map[string]string, dst any) error {
	req, err := cloudmode.NewRequest(ctx, http.MethodGet, baseURL, path, bearer)
	if err != nil {
		return err
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(body))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return fmt.Errorf("%s answered %d: %s", path, resp.StatusCode, msg)
	}
	return json.Unmarshal(body, dst)
}

var cloudModelHeaders = map[string]string{
	DrawersHeader:     "1",
	VideomakersHeader: "1",
	ServingHeader:     "1",
	PricesHeader:      "1",
	DecidersHeader:    "1",
}

// ProbeCloud checks connectivity against baseURL using read-only GET requests
// without modifying local state or cloud data.
func ProbeCloud(ctx context.Context, baseURL, adminKey, agentKey, webKey string) (CloudCounts, error) {
	baseURL, _, err := cloudmode.NormalizeURL(baseURL)
	if err != nil {
		return CloudCounts{}, err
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
		return CloudCounts{}, errors.New("API key is required")
	}
	client := cloudmode.HTTPClient(15 * time.Second)
	var mr cloudModelsResp
	if err := cloudGetJSON(ctx, client, baseURL, "/v1/models", agentKey, cloudModelHeaders, &mr); err != nil {
		return CloudCounts{}, fmt.Errorf("model list (/v1/models): %w", err)
	}
	counts := CloudCounts{Models: len(mr.Data), UpdatedAt: time.Now()}
	var pr cloudProvidersResp
	if err := cloudGetJSON(ctx, client, baseURL, "/v1/magpie/admin/providers", adminKey, nil, &pr); err == nil {
		counts.Providers = len(pr.Providers)
	}
	var gr cloudGroupsResp
	if err := cloudGetJSON(ctx, client, baseURL, "/v1/magpie/admin/routing-groups", adminKey, nil, &gr); err == nil {
		counts.Groups = len(gr.Groups)
	}
	return counts, nil
}

// SyncCloudNow fetches the cloud server's models, providers, and routing groups
// (strictly read-only GETs), updates the in-memory and on-disk snapshots, and
// notifies agents when the catalog changes.
func SyncCloudNow(ctx context.Context) (CloudCounts, error) {
	cfg := cloudmode.Load()
	if !cfg.Configured() {
		cloudmode.SetHealth(false, "cloud server not configured")
		return CloudCounts{}, errors.New("cloud server not configured")
	}
	client := cloudmode.HTTPClient(20 * time.Second)

	var (
		mr    cloudModelsResp
		mrErr error
		pr    cloudProvidersResp
		prErr error
		gr    cloudGroupsResp
		grErr error
		wg    sync.WaitGroup
	)
	wg.Add(3)
	go func() {
		defer wg.Done()
		mrErr = cloudGetJSON(ctx, client, cfg.URL, "/v1/models", cfg.EffectiveAgentKey(), cloudModelHeaders, &mr)
	}()
	go func() {
		defer wg.Done()
		prErr = cloudGetJSON(ctx, client, cfg.URL, "/v1/magpie/admin/providers", cfg.EffectiveAdminKey(), nil, &pr)
	}()
	go func() {
		defer wg.Done()
		grErr = cloudGetJSON(ctx, client, cfg.URL, "/v1/magpie/admin/routing-groups", cfg.EffectiveAdminKey(), nil, &gr)
	}()
	wg.Wait()

	if mrErr != nil {
		cloudmode.SetHealth(false, mrErr.Error())
		return CloudCounts{}, mrErr
	}
	if prErr != nil {
		log.Printf("cloud: admin providers read skipped: %v", prErr)
	}
	if grErr != nil {
		log.Printf("cloud: admin routing-groups read skipped: %v", grErr)
	}

	cf := cloudCacheFile{
		URL:       cfg.URL,
		UpdatedAt: time.Now(),
		Models:    mr.Data,
		Providers: pr.Providers,
		Groups:    gr.Groups,
		GWGroups:  pr.Gateway.Groups,
	}
	snap := buildCloudSnapshot(cf)

	cloudMu.Lock()
	changed := snap.hash != cloudSnap.hash || !cloudSnap.loaded
	cloudSnap = snap
	cloudMu.Unlock()

	if changed || !fileExists(cloudCachePath()) {
		if b, err := json.Marshal(cf); err == nil {
			_ = os.MkdirAll(filepath.Dir(cloudCachePath()), 0o700)
			_ = edit.WriteAtomic(cloudCachePath(), b)
		}
	}

	cloudmode.SetHealth(true, "")
	if changed {
		Changed()
		catalog.Touched()
	}
	return snap.counts, nil
}

// SyncCloudSoon triggers a debounced background catalog refresh after a cloud
// write (provider/group/key edit) so local agent pickers stay fresh.
func SyncCloudSoon() {
	cloudSoonMu.Lock()
	if time.Since(cloudSoonAt) < 800*time.Millisecond {
		cloudSoonMu.Unlock()
		return
	}
	cloudSoonAt = time.Now()
	cloudSoonMu.Unlock()

	if !cloudSyncing.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer cloudSyncing.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if _, err := SyncCloudNow(ctx); err != nil {
			log.Printf("cloud: refresh after write: %v", err)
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
