package gui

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
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/yetone/magpie/internal/ghtoken"
	"github.com/yetone/magpie/internal/settings"
	"github.com/yetone/magpie/internal/update"
)

const (
	// CloudReleaseRepo is the GitHub repository whose Releases serve prebuilt
	// cloud-only Magpie Windows binaries (built automatically by Actions).
	CloudReleaseRepo  = "mindsu-suki/magpie-cloud"
	cloudReleaseAsset = "magpie-cloud-windows-amd64.exe"
	cloudSumsAsset    = "SHA256SUMS"
)

var (
	cloudUpdateAPI = "https://api.github.com"
	cloudUpdates   = &cloudUpdater{}
)

type cloudRelease struct {
	TagName     string `json:"tag_name"`
	Body        string `json:"body"`
	HTMLURL     string `json:"html_url"`
	PublishedAt string `json:"published_at"`
	Assets      []struct {
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
		Size               int64  `json:"size"`
	} `json:"assets"`
}

type cloudUpdater struct {
	mu       sync.Mutex
	started  bool
	state    string // "" | checking | latest | found | downloading | ready | error
	latest   string
	notes    string
	pageURL  string
	assetURL string
	sumsURL  string
	size     int64
	done     int64
	total    int64
	errMsg   string
	retry    bool
	staged   string // path to downloaded magpie.update.exe
	asked    time.Time
}

func (u *cloudUpdater) start() {
	u.mu.Lock()
	if u.started {
		u.mu.Unlock()
		return
	}
	u.started = true
	u.mu.Unlock()

	// Clean up any previous .exe~ left behind by an in-place Windows swap.
	if exe, err := os.Executable(); err == nil {
		_ = os.Remove(exe + "~")
		_ = os.Remove(filepath.Join(filepath.Dir(exe), "magpie.update.exe"))
	}

	go func() {
		time.Sleep(10 * time.Second)
		if !settings.Load().NoAutoUpdate {
			u.check()
		}
		t := time.NewTicker(6 * time.Hour)
		defer t.Stop()
		for {
			select {
			case <-backendCtx.Done():
				return
			case <-t.C:
				if !settings.Load().NoAutoUpdate {
					u.check()
				}
			}
		}
	}()
}

func (u *cloudUpdater) json() updateJSON {
	u.mu.Lock()
	defer u.mu.Unlock()
	j := updateJSON{
		State:   u.state,
		Current: Version,
		Latest:  u.latest,
		Notes:   u.notes,
		URL:     u.pageURL,
		Size:    u.size,
		Done:    u.done,
		Total:   u.total,
		Error:   u.errMsg,
		Retry:   u.retry,
		Run:     runStarted,
	}
	if j.URL == "" {
		j.URL = "https://github.com/" + CloudReleaseRepo + "/releases"
	}
	return j
}

func cloudGHRequest(ctx context.Context, method, rawURL, accept string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "magpie-cloud-client")
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	// Only send GitHub token to api.github.com (never to asset redirects).
	if strings.HasPrefix(rawURL, "https://api.github.com/") {
		if tok, _ := ghtoken.Token(); tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	return req, nil
}

func (u *cloudUpdater) check() {
	u.mu.Lock()
	if u.state == "checking" || u.state == "downloading" {
		u.mu.Unlock()
		return
	}
	if u.state == "ready" && u.staged != "" {
		u.mu.Unlock()
		return
	}
	u.state, u.errMsg, u.retry, u.asked = "checking", "", false, time.Now()
	u.mu.Unlock()

	go u.runCheck()
}

func (u *cloudUpdater) runCheck() {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	endpoint := fmt.Sprintf("%s/repos/%s/releases/latest", strings.TrimRight(cloudUpdateAPI, "/"), CloudReleaseRepo)
	req, err := cloudGHRequest(ctx, http.MethodGet, endpoint, "application/vnd.github+json")
	if err != nil {
		u.setErr(err.Error(), false)
		return
	}
	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		u.setErr(err.Error(), false)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		u.mu.Lock()
		u.state, u.latest, u.errMsg = "latest", "", ""
		u.mu.Unlock()
		return
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		u.setErr(fmt.Sprintf("GitHub answered %d: %s", resp.StatusCode, strings.TrimSpace(string(b))), false)
		return
	}

	var rel cloudRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&rel); err != nil {
		u.setErr(err.Error(), false)
		return
	}
	latestVer := strings.TrimPrefix(strings.TrimSpace(rel.TagName), "v")
	curVer := strings.TrimPrefix(strings.TrimSpace(Version), "v")
	if latestVer == "" {
		u.setErr("release has no tag_name", false)
		return
	}

	var assetURL, sumsURL string
	var assetSize int64
	for _, a := range rel.Assets {
		switch a.Name {
		case cloudReleaseAsset:
			assetURL, assetSize = a.BrowserDownloadURL, a.Size
		case cloudSumsAsset:
			sumsURL = a.BrowserDownloadURL
		}
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	u.latest = latestVer
	u.notes = rel.Body
	u.pageURL = rel.HTMLURL
	u.assetURL = assetURL
	u.sumsURL = sumsURL
	u.size = assetSize
	u.errMsg = ""
	u.retry = false

	isNewer := curVer == "dev" || update.Newer(latestVer, curVer)
	if !isNewer {
		u.state = "latest"
		return
	}
	if runtime.GOOS != "windows" || runtime.GOARCH != "amd64" || assetURL == "" || sumsURL == "" {
		u.state = "available"
		return
	}
	u.state = "found"
}

func (u *cloudUpdater) setErr(msg string, retry bool) {
	u.mu.Lock()
	u.state, u.errMsg, u.retry = "error", msg, retry
	u.mu.Unlock()
}

func (u *cloudUpdater) download() {
	u.mu.Lock()
	if u.state == "downloading" || u.assetURL == "" || u.sumsURL == "" {
		u.mu.Unlock()
		return
	}
	assetURL, sumsURL, expectedSize := u.assetURL, u.sumsURL, u.size
	u.state, u.done, u.total, u.errMsg, u.retry, u.staged = "downloading", 0, expectedSize, "", false, ""
	u.mu.Unlock()

	go func() {
		exe, err := os.Executable()
		if err != nil {
			u.setErr(err.Error(), true)
			return
		}
		tmpPath := filepath.Join(filepath.Dir(exe), "magpie.update.exe")
		client := &http.Client{Timeout: 0}

		// 1. Fetch SHA256SUMS.
		ctxSums, cancelSums := context.WithTimeout(context.Background(), 30*time.Second)
		sumsReq, err := cloudGHRequest(ctxSums, http.MethodGet, sumsURL, "")
		if err != nil {
			cancelSums()
			u.setErr(err.Error(), true)
			return
		}
		sumsResp, err := client.Do(sumsReq)
		if err != nil {
			cancelSums()
			u.setErr(err.Error(), true)
			return
		}
		sumsBody, err := io.ReadAll(io.LimitReader(sumsResp.Body, 64<<10))
		sumsResp.Body.Close()
		cancelSums()
		if err != nil || sumsResp.StatusCode != http.StatusOK {
			u.setErr(fmt.Sprintf("SHA256SUMS download failed (%d): %v", sumsResp.StatusCode, err), true)
			return
		}
		wantSum := parseChecksumFor(string(sumsBody), cloudReleaseAsset)
		if wantSum == "" {
			u.setErr("SHA256SUMS does not contain "+cloudReleaseAsset, true)
			return
		}

		// 2. Download binary with progress and verify SHA-256.
		binReq, err := cloudGHRequest(context.Background(), http.MethodGet, assetURL, "")
		if err != nil {
			u.setErr(err.Error(), true)
			return
		}
		binResp, err := client.Do(binReq)
		if err != nil {
			u.setErr(err.Error(), true)
			return
		}
		defer binResp.Body.Close()
		if binResp.StatusCode != http.StatusOK {
			u.setErr(fmt.Sprintf("binary download answered %d", binResp.StatusCode), true)
			return
		}
		if binResp.ContentLength > 0 {
			u.mu.Lock()
			u.total = binResp.ContentLength
			u.mu.Unlock()
		}

		f, err := os.Create(tmpPath)
		if err != nil {
			u.setErr(err.Error(), true)
			return
		}
		h := sha256.New()
		mw := io.MultiWriter(f, h)
		buf := make([]byte, 64*1024)
		var written int64
		for {
			n, rerr := binResp.Body.Read(buf)
			if n > 0 {
				if _, werr := mw.Write(buf[:n]); werr != nil {
					f.Close()
					_ = os.Remove(tmpPath)
					u.setErr(werr.Error(), true)
					return
				}
				written += int64(n)
				u.mu.Lock()
				u.done = written
				u.mu.Unlock()
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				f.Close()
				_ = os.Remove(tmpPath)
				u.setErr(rerr.Error(), true)
				return
			}
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(tmpPath)
			u.setErr(err.Error(), true)
			return
		}
		gotSum := hex.EncodeToString(h.Sum(nil))
		if !strings.EqualFold(gotSum, wantSum) {
			_ = os.Remove(tmpPath)
			u.setErr("SHA-256 verification failed", true)
			return
		}

		u.mu.Lock()
		u.staged = tmpPath
		u.state = "ready"
		u.errMsg = ""
		u.mu.Unlock()
	}()
}

func parseChecksumFor(sums, name string) string {
	for _, line := range strings.Split(sums, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		file := strings.TrimPrefix(f[1], "*")
		if file == name && len(f[0]) == 64 {
			return strings.ToLower(f[0])
		}
	}
	return ""
}

func (u *cloudUpdater) applyAndRestart(w Windows, view string) error {
	u.mu.Lock()
	staged := u.staged
	u.mu.Unlock()
	if staged == "" {
		return errors.New("no staged update")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	old := exe + "~"
	_ = os.Remove(old)
	if err := os.Rename(exe, old); err != nil {
		return fmt.Errorf("move running binary aside: %w", err)
	}
	if err := os.Rename(staged, exe); err != nil {
		_ = os.Rename(old, exe)
		return fmt.Errorf("install updated binary: %w", err)
	}
	if err := relaunchBinary(exe, old, true, view); err != nil {
		log.Printf("cloud update: failed to relaunch %s: %v", exe, err)
		_ = os.Remove(exe)
		_ = os.Rename(old, exe)
		return err
	}
	restartArranged.Store(true)
	if w != nil {
		go leave(w.Quit)
	}
	return nil
}

func (u *cloudUpdater) routes(mux *http.ServeMux, w Windows) {
	mux.HandleFunc("POST /api/update/using", func(rw http.ResponseWriter, r *http.Request) {
		rw.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/update", func(rw http.ResponseWriter, r *http.Request) {
		writeJSON(rw, u.json())
	})
	mux.HandleFunc("GET /api/update/notes", func(rw http.ResponseWriter, r *http.Request) {
		j := u.json()
		releases := []update.Note{}
		if j.Latest != "" && strings.TrimSpace(j.Notes) != "" {
			releases = append(releases, update.Note{Version: j.Latest, Notes: j.Notes, URL: j.URL})
		}
		writeJSON(rw, map[string]any{"latest": j.Latest, "releases": releases})
	})
	mux.HandleFunc("POST /api/update/check", func(rw http.ResponseWriter, r *http.Request) {
		u.check()
		writeJSON(rw, u.json())
	})
	mux.HandleFunc("POST /api/update/install", func(rw http.ResponseWriter, r *http.Request) {
		var in struct {
			View string `json:"view"`
			When string `json:"when"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in.When == "cancel" {
			writeJSON(rw, u.json())
			return
		}
		j := u.json()
		switch {
		case j.State == "ready":
			if err := u.applyAndRestart(w, in.View); err != nil {
				u.setErr(err.Error(), false)
				fail(rw, err)
				return
			}
			rw.WriteHeader(http.StatusNoContent)
		case j.State == "found", j.State == "error" && j.Retry:
			u.download()
			writeJSON(rw, u.json())
		case j.State == "available" && j.URL != "":
			_ = w.OpenURL(j.URL)
			writeJSON(rw, u.json())
		default:
			u.check()
			writeJSON(rw, u.json())
		}
	})
}
