package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/catalog"
	"github.com/yetone/magpie/internal/cloudmode"
)

func TestCloudSyncAndCatalogInjection(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	t.Setenv("HOME", dir)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("expected GET, got %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer sk-test-admin" && r.Header.Get("Authorization") != "Bearer sk-test-agent" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{
						"id":                "auto/gpt-6.3-astra",
						"display_name":      "GPT-6.3 Astra",
						"owned_by":          "sub2api",
						"context_window":    1050000,
						"max_output_tokens": 128000,
						"reasoning":         true,
						"reasoning_levels":  []string{"low", "high"},
						"modalities":        map[string]any{"input": []string{"text", "image"}, "output": []string{"text"}},
					},
					{
						"id":              "copilot/claude-sonnet-5",
						"display_name":    "Claude Sonnet 5",
						"owned_by":        "copilot",
						"context_window":  200000,
						"max_output_tokens": 64000,
					},
				},
			})
		case "/v1/magpie/admin/providers":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"providers": []map[string]any{
					{"id": "copilot", "name": "Copilot", "icon": "githubcopilot"},
					{"id": "sub2api", "name": "Sub2API", "icon": "openai"},
				},
				"gateway": map[string]any{
					"groups": []map[string]any{
						{"id": "auto/gpt-6.3-astra", "name": "GPT-6.3 Astra", "icons": []string{"openai"}, "members": []string{"sub2api/gpt-6.3-astra"}},
					},
				},
			})
		case "/v1/magpie/admin/routing-groups":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"groups": []map[string]any{
					{"id": "gpt-6.3-astra", "ref": "auto/gpt-6.3-astra", "name": "GPT-6.3 Astra", "icons": []string{"openai"}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	if err := cloudmode.Save(cloudmode.Config{URL: srv.URL, AdminKey: "sk-test-admin", AgentKey: "sk-test-agent"}); err != nil {
		t.Fatalf("cloudmode.Save: %v", err)
	}
	defer ResetCloudCatalog()

	counts, err := SyncCloudNow(context.Background())
	if err != nil {
		t.Fatalf("SyncCloudNow: %v", err)
	}
	if counts.Models != 2 || counts.Providers != 2 || counts.Groups != 1 {
		t.Fatalf("unexpected counts: %+v", counts)
	}
	cat := Catalog()
	if len(cat) != 2 {
		t.Fatalf("Catalog() len = %d, want 2: %+v", len(cat), cat)
	}
	if cat[0].ID != "auto/gpt-6.3-astra" || cat[0].Group != "auto/gpt-6.3-astra" {
		t.Fatalf("expected group first, got %+v", cat[0])
	}
	if cat[1].ID != "copilot/claude-sonnet-5" || cat[1].Model != "claude-sonnet-5" {
		t.Fatalf("unexpected model entry: %+v", cat[1])
	}
	if p, model, ok := Resolve("copilot/claude-sonnet-5"); !ok || p.ID != "copilot" || model != "claude-sonnet-5" {
		t.Fatalf("Resolve failed: ok=%v p=%+v model=%q", ok, p, model)
	}
}

func TestCloudSyncETagAndRawHashShortCircuit(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	t.Setenv("HOME", dir)

	var useETag atomic.Bool
	useETag.Store(true)
	var models304, providers304, groups304 atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var tag, body string
		switch r.URL.Path {
		case "/v1/models":
			tag = `"m-v1"`
			body = `{"data":[{"id":"openai/gpt-5","display_name":"GPT-5","owned_by":"openai","context_window":200000,"max_output_tokens":32000}]}`
		case "/v1/magpie/admin/providers":
			tag = `"p-v1"`
			body = `{"providers":[{"id":"openai","name":"OpenAI","icon":"openai"}]}`
		case "/v1/magpie/admin/routing-groups":
			tag = `"g-v1"`
			body = `{"groups":[]}`
		default:
			http.NotFound(w, r)
			return
		}
		if useETag.Load() {
			if r.Header.Get("If-None-Match") == tag {
				switch r.URL.Path {
				case "/v1/models":
					models304.Add(1)
				case "/v1/magpie/admin/providers":
					providers304.Add(1)
				case "/v1/magpie/admin/routing-groups":
					groups304.Add(1)
				}
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", tag)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	if err := cloudmode.Save(cloudmode.Config{URL: srv.URL, AdminKey: "sk-admin"}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	defer ResetCloudCatalog()
	ResetCloudCatalog()

	// 1. Initial sync fetches all 3 bodies.
	c1, err := SyncCloudNow(context.Background())
	if err != nil || c1.Models != 1 || c1.Providers != 1 {
		t.Fatalf("initial sync failed: counts=%+v err=%v", c1, err)
	}
	ver1 := heldSeq.Load()

	// 2. Second sync sends If-None-Match and receives 304 on all 3 endpoints.
	c2, err := SyncCloudNow(context.Background())
	if err != nil || c2.Models != 1 {
		t.Fatalf("304 sync failed: counts=%+v err=%v", c2, err)
	}
	if models304.Load() != 1 || providers304.Load() != 1 || groups304.Load() != 1 {
		t.Fatalf("expected 304 on all 3 endpoints, got m=%d p=%d g=%d", models304.Load(), providers304.Load(), groups304.Load())
	}
	if heldSeq.Load() != ver1 {
		t.Fatalf("304 sync must not fire Changed()")
	}

	// 3. Server omits ETag, raw bodies match -> still short-circuits with no Changed().
	useETag.Store(false)
	c3, err := SyncCloudNow(context.Background())
	if err != nil || c3.Models != 1 || heldSeq.Load() != ver1 {
		t.Fatalf("raw-hash sync unexpected: counts=%+v err=%v changed=%d->%d", c3, err, ver1, heldSeq.Load())
	}
}

func TestCloudFetchParallelAndApply(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	t.Setenv("HOME", dir)

	var inFlight, maxInFlight atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := inFlight.Add(1)
		for {
			cur := maxInFlight.Load()
			if n <= cur || maxInFlight.CompareAndSwap(cur, n) {
				break
			}
		}
		time.Sleep(60 * time.Millisecond)
		inFlight.Add(-1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"ds/deepseek-v4","owned_by":"ds"}]}`))
		case "/v1/magpie/admin/providers":
			_, _ = w.Write([]byte(`{"providers":[{"id":"ds","name":"DeepSeek"}]}`))
		case "/v1/magpie/admin/routing-groups":
			_, _ = w.Write([]byte(`{"groups":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	defer ResetCloudCatalog()

	res, err := FetchCloud(context.Background(), srv.URL, "sk-admin", "")
	if err != nil {
		t.Fatalf("FetchCloud: %v", err)
	}
	if maxInFlight.Load() < 2 {
		t.Fatalf("expected FetchCloud to run 3 GETs in parallel, maxInFlight=%d", maxInFlight.Load())
	}
	if err := cloudmode.Save(cloudmode.Config{URL: srv.URL, AdminKey: "sk-admin"}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	counts := res.Apply()
	if counts.Models != 1 || counts.Providers != 1 {
		t.Fatalf("Apply counts = %+v, want 1 model and 1 provider", counts)
	}
}

func TestCloudRoutingGroupOffArray(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	t.Setenv("HOME", dir)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"group/fast","owned_by":"magpie","display_name":"Fast"}]}`))
		case "/v1/magpie/admin/providers":
			_, _ = w.Write([]byte(`{"providers":[{"id":"ds","name":"DeepSeek","off":false}]}`))
		case "/v1/magpie/admin/routing-groups":
			_, _ = w.Write([]byte(`{"groups":[{"id":"fast","ref":"group/fast","name":"Fast Team","icons":["deepseek"],"members":["ds/deepseek-v4","or/qwen"],"off":["or/qwen"]}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	defer ResetCloudCatalog()
	ResetCloudCatalog()

	res, err := FetchCloud(context.Background(), srv.URL, "sk-admin", "")
	if err != nil {
		t.Fatalf("FetchCloud: %v", err)
	}
	if len(res.cf.Groups) != 1 || res.cf.Groups[0].Name != "Fast Team" {
		t.Fatalf("FetchCloud groups = %+v, want Fast Team", res.cf.Groups)
	}
	if len(res.cf.Groups[0].Off) != 1 || res.cf.Groups[0].Off[0] != "or/qwen" {
		t.Fatalf("FetchCloud group.Off = %v, want [or/qwen]", res.cf.Groups[0].Off)
	}
	if err := cloudmode.Save(cloudmode.Config{URL: srv.URL, AdminKey: "sk-admin"}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	c, err := SyncCloudNow(context.Background())
	if err != nil {
		t.Fatalf("SyncCloudNow: %v", err)
	}
	if c.Groups != 1 {
		t.Fatalf("SyncCloudNow Groups = %d, want 1", c.Groups)
	}
	groups := cloudGroupEntries()
	if len(groups) != 1 || groups[0].Name != "Fast Team" {
		t.Fatalf("cloudGroupEntries = %+v, want Fast Team", groups)
	}
}

func TestCloudRefreshAllAndForceSync(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	t.Setenv("HOME", dir)

	var phase atomic.Int32
	phase.Store(1)
	var sawDummyAuth atomic.Bool
	var sawModelsINM atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer cloud" {
			sawDummyAuth.Store(true)
			http.Error(w, "unauthorized dummy cloud key", http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Authorization") != "Bearer sk-admin" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			if inm := r.Header.Get("If-None-Match"); inm != "" {
				sawModelsINM.Store(true)
				if inm == `"m-v1"` {
					w.WriteHeader(http.StatusNotModified)
					return
				}
			}
			if phase.Load() == 1 {
				w.Header().Set("ETag", `"m-v1"`)
				_, _ = w.Write([]byte(`{"data":[{"id":"openai/gpt-5","display_name":"GPT-5","owned_by":"openai"}]}`))
			} else {
				w.Header().Set("ETag", `"m-v2"`)
				_, _ = w.Write([]byte(`{"data":[{"id":"openai/gpt-5","display_name":"GPT-5","owned_by":"openai"},{"id":"openai/gpt-6","display_name":"GPT-6","owned_by":"openai"}]}`))
			}
		case "/v1/magpie/admin/providers":
			_, _ = w.Write([]byte(`{"providers":[{"id":"openai","name":"OpenAI"},{"id":"paused","name":"Paused","off":true}]}`))
		case "/v1/magpie/admin/routing-groups":
			_, _ = w.Write([]byte(`{"groups":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	if err := cloudmode.Save(cloudmode.Config{URL: srv.URL, AdminKey: "sk-admin"}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	ResetCloudCatalog()
	defer ResetCloudCatalog()

	// Initial sync caches ETag "m-v1".
	c1, err := SyncCloudNow(context.Background())
	if err != nil || c1.Models != 1 {
		t.Fatalf("initial SyncCloudNow = %+v, %v; want 1 model", c1, err)
	}

	// Server updates model list while still returning 304 for stale "m-v1".
	phase.Store(2)
	sawModelsINM.Store(false)

	c2, err := ForceSyncCloudNow(context.Background())
	if err != nil || c2.Models != 2 {
		t.Fatalf("ForceSyncCloudNow = %+v, %v; want 2 models", c2, err)
	}
	if sawModelsINM.Load() {
		t.Fatal("ForceSyncCloudNow must not send If-None-Match")
	}
	if len(Catalog()) != 2 || len(All()) != 2 {
		t.Fatalf("expected Catalog=2 All=2, got Catalog=%d All=%d", len(Catalog()), len(All()))
	}

	// RefreshAll and RefreshLists return enabled cloud providers without dummy "cloud" requests.
	lists, err := RefreshAll(context.Background())
	if err != nil {
		t.Fatalf("RefreshAll err = %v", err)
	}
	if len(lists) != 1 || lists[0].ID != "openai" || lists[0].Name != "OpenAI" || lists[0].Models != 2 || lists[0].Err != nil {
		t.Fatalf("RefreshAll lists = %+v, want single enabled openai with 2 models and nil err", lists)
	}

	lists2 := RefreshLists(context.Background())
	if len(lists2) != 1 || lists2[0].ID != "openai" || lists2[0].Models != 2 || lists2[0].Err != nil {
		t.Fatalf("RefreshLists = %+v, want single enabled openai with 2 models and nil err", lists2)
	}

	if sawDummyAuth.Load() {
		t.Fatal("cloud refresh must never send Authorization: Bearer cloud")
	}
}

func TestCloudCatalogHashSkipsUnchanged(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	t.Setenv("HOME", dir)

	var touched atomic.Int32
	prevChanged := catalog.Changed
	catalog.Changed = func() { touched.Add(1) }
	t.Cleanup(func() { catalog.Changed = prevChanged })

	var phase atomic.Int32
	phase.Store(1)
	var sawINM atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") != "" {
			sawINM.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			if phase.Load() < 3 {
				_, _ = w.Write([]byte(`{"data":[{"id":"openai/gpt-5","display_name":"GPT-5","owned_by":"openai"}]}`))
			} else {
				_, _ = w.Write([]byte(`{"data":[{"id":"openai/gpt-5","display_name":"GPT-5","owned_by":"openai"},{"id":"group/fast","display_name":"Fast","owned_by":"magpie"}]}`))
			}
		case "/v1/magpie/admin/providers":
			// Volatile fields like gateway.calls and timestamp change on phase 2 while
			// the provider/model list itself is unchanged.
			if phase.Load() == 1 {
				w.Header().Set("ETag", `"p-v1"`)
				_, _ = w.Write([]byte(`{"providers":[{"id":"openai","name":"OpenAI","icon":"openai"}],"gateway":{"calls":1,"at":"2026-12-25T00:00:00Z"}}`))
			} else {
				w.Header().Set("ETag", `"p-v2"`)
				_, _ = w.Write([]byte(`{"providers":[{"id":"openai","name":"OpenAI","icon":"openai"}],"gateway":{"calls":99,"at":"2026-12-25T01:00:00Z"}}`))
			}
		case "/v1/magpie/admin/routing-groups":
			if phase.Load() < 3 {
				_, _ = w.Write([]byte(`{"groups":[]}`))
			} else {
				_, _ = w.Write([]byte(`{"groups":[{"id":"fast","ref":"group/fast","name":"Fast","members":["openai/gpt-5"]}]}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	if err := cloudmode.Save(cloudmode.Config{URL: srv.URL, AdminKey: "sk-admin"}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	ResetCloudCatalog()
	defer ResetCloudCatalog()
	touched.Store(0)

	// 1. Initial sync marks Changed=true and triggers catalog.Changed once.
	c1, err := SyncCloudNow(context.Background())
	if err != nil || !c1.Changed || touched.Load() != 1 {
		t.Fatalf("initial sync: counts=%+v err=%v touched=%d; want Changed=true touched=1", c1, err, touched.Load())
	}

	// 2. Volatile fields (gateway.calls, timestamp, ETag) change while catalog stays identical.
	phase.Store(2)
	touched.Store(0)
	c2, err := ForceSyncCloudNow(context.Background())
	if err != nil || c2.Changed || touched.Load() != 0 {
		t.Fatalf("volatile-only sync: counts=%+v err=%v touched=%d; want Changed=false touched=0", c2, err, touched.Load())
	}

	// 3. Cold start from disk cache with identical catalog must report Changed=false.
	cloudMu.Lock()
	cloudSnap = cloudSnapshot{}
	cloudSyncState = cloudSyncCache{}
	cloudDiskLoaded = false
	cloudMu.Unlock()
	touched.Store(0)
	c3, err := SyncCloudNow(context.Background())
	if err != nil || c3.Changed || touched.Load() != 0 {
		t.Fatalf("cold-start identical sync: counts=%+v err=%v touched=%d; want Changed=false touched=0", c3, err, touched.Load())
	}

	// 4. SyncCloudSoon forces a fetch without If-None-Match and fires catalog.Changed when models change.
	phase.Store(3)
	sawINM.Store(false)
	touched.Store(0)
	SyncCloudSoon()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && touched.Load() == 0 {
		time.Sleep(25 * time.Millisecond)
	}
	if touched.Load() != 1 {
		t.Fatalf("SyncCloudSoon touched=%d, want 1", touched.Load())
	}
	if sawINM.Load() {
		t.Fatal("SyncCloudSoon must use ForceSyncCloudNow without If-None-Match")
	}
	if got := CloudCatalogCounts(); got.Models != 2 || got.Groups != 1 {
		t.Fatalf("after SyncCloudSoon counts=%+v, want Models=2 Groups=1", got)
	}
}
