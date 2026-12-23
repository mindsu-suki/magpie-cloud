package gui

import (
	"bufio"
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
	"sync/atomic"
	"time"

	"github.com/yetone/magpie/internal/cloudmode"
	"github.com/yetone/magpie/internal/ghtoken"
	"github.com/yetone/magpie/internal/settings"
	"github.com/yetone/magpie/internal/update"
	"github.com/yetone/magpie/internal/update/delta"
)

const (
	// CloudReleaseRepo is the GitHub repository whose Releases serve prebuilt
	// cloud-only Magpie Windows binaries (built automatically by Actions).
	CloudReleaseRepo  = "mindsu-suki/magpie-cloud"
	cloudReleaseAsset = "magpie-cloud-windows-amd64.exe"
	cloudSumsAsset    = "SHA256SUMS"
	cloudIOBufSize    = 256 * 1024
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
	mu        sync.Mutex
	started   bool
	state     string // "" | checking | latest | found | downloading | ready | error
	latest    string
	notes     string
	pageURL   string
	assetURL  string
	sumsURL   string
	deltasURL string
	assets    map[string]string
	size      int64
	done      atomic.Int64
	total     atomic.Int64
	errMsg    string
	retry     bool
	staged    string // path to downloaded magpie.update.exe
	asked     time.Time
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
		Done:    u.done.Load(),
		Total:   u.total.Load(),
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
	client := cloudmode.HTTPClient(20 * time.Second)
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

	var assetURL, sumsURL, deltasURL string
	var assetSize int64
	assetMap := make(map[string]string, len(rel.Assets))
	for _, a := range rel.Assets {
		assetMap[a.Name] = a.BrowserDownloadURL
		switch a.Name {
		case cloudReleaseAsset:
			assetURL, assetSize = a.BrowserDownloadURL, a.Size
		case cloudSumsAsset:
			sumsURL = a.BrowserDownloadURL
		case delta.ManifestName:
			deltasURL = a.BrowserDownloadURL
		}
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	u.latest = latestVer
	u.notes = rel.Body
	u.pageURL = rel.HTMLURL
	u.assetURL = assetURL
	u.sumsURL = sumsURL
	u.deltasURL = deltasURL
	u.assets = assetMap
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

func fetchBytesWithTimeout(client *http.Client, rawURL string, limit int64, timeout time.Duration) ([]byte, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := cloudGHRequest(ctx, http.MethodGet, rawURL, "")
	if err != nil {
		return nil, 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	return body, resp.StatusCode, err
}

func (u *cloudUpdater) download() {
	u.mu.Lock()
	if u.state == "downloading" || u.assetURL == "" || u.sumsURL == "" {
		u.mu.Unlock()
		return
	}
	assetURL, sumsURL, deltasURL, expectedSize := u.assetURL, u.sumsURL, u.deltasURL, u.size
	assetMap := make(map[string]string, len(u.assets))
	for k, v := range u.assets {
		assetMap[k] = v
	}
	u.state, u.errMsg, u.retry, u.staged = "downloading", "", false, ""
	u.done.Store(0)
	u.total.Store(expectedSize)
	u.mu.Unlock()

	go func() {
		exe, err := os.Executable()
		if err != nil {
			u.setErr(err.Error(), true)
			return
		}
		tmpPath := filepath.Join(filepath.Dir(exe), "magpie.update.exe")
		client := &http.Client{Timeout: 0, Transport: cloudmode.Transport()}

		// 1. Fetch SHA256SUMS and DELTAS.json in parallel.
		var (
			sumsBody   []byte
			sumsCode   int
			sumsErr    error
			deltasBody []byte
			deltasCode int
			deltasErr  error
			wg         sync.WaitGroup
		)
		wg.Add(1)
		go func() {
			defer wg.Done()
			sumsBody, sumsCode, sumsErr = fetchBytesWithTimeout(client, sumsURL, 64<<10, 30*time.Second)
		}()
		if deltasURL != "" {
			wg.Add(1)
			go func() {
				defer wg.Done()
				deltasBody, deltasCode, deltasErr = fetchBytesWithTimeout(client, deltasURL, 1<<20, 30*time.Second)
			}()
		}
		wg.Wait()

		if sumsErr != nil || sumsCode != http.StatusOK {
			u.setErr(fmt.Sprintf("SHA256SUMS download failed (%d): %v", sumsCode, sumsErr), true)
			return
		}
		sumsText := string(sumsBody)
		wantSum := parseChecksumFor(sumsText, cloudReleaseAsset)
		if wantSum == "" {
			u.setErr("SHA256SUMS does not contain "+cloudReleaseAsset, true)
			return
		}

		// 2. Try delta patch first (typically ~3-9 MB instead of ~118 MB);
		// fall back seamlessly to the full binary on any mismatch or error.
		if deltasURL != "" {
			var err error
			if deltasErr != nil || deltasCode != http.StatusOK {
				err = fmt.Errorf("DELTAS.json fetch failed (%d): %v", deltasCode, deltasErr)
			} else {
				err = u.tryDeltaManifest(client, exe, tmpPath, deltasBody, assetMap, sumsText, wantSum)
			}
			if err == nil {
				u.mu.Lock()
				u.staged = tmpPath
				u.state = "ready"
				u.errMsg = ""
				u.mu.Unlock()
				return
			}
			log.Printf("cloud update: delta skipped (%v); falling back to full download", err)
			_ = os.Remove(tmpPath)
			u.done.Store(0)
			u.total.Store(expectedSize)
		}

		// 3. Download full binary with buffered writes, lock-free progress, and SHA-256 verification.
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
			u.total.Store(binResp.ContentLength)
		}

		f, err := os.Create(tmpPath)
		if err != nil {
			u.setErr(err.Error(), true)
			return
		}
		bw := bufio.NewWriterSize(f, cloudIOBufSize)
		h := sha256.New()
		mw := io.MultiWriter(bw, h)
		buf := make([]byte, cloudIOBufSize)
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
				u.done.Store(written)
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
		if err := bw.Flush(); err != nil {
			f.Close()
			_ = os.Remove(tmpPath)
			u.setErr(err.Error(), true)
			return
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

func (u *cloudUpdater) tryDelta(client *http.Client, exe, tmpPath, deltasURL string, assetMap map[string]string, sumsText, wantTargetSum string) error {
	mb, code, err := fetchBytesWithTimeout(client, deltasURL, 1<<20, 30*time.Second)
	if err != nil || code != http.StatusOK {
		return fmt.Errorf("DELTAS.json fetch failed (%d): %v", code, err)
	}
	return u.tryDeltaManifest(client, exe, tmpPath, mb, assetMap, sumsText, wantTargetSum)
}

func (u *cloudUpdater) tryDeltaManifest(client *http.Client, exe, tmpPath string, mb []byte, assetMap map[string]string, sumsText, wantTargetSum string) error {
	wantManifestSum := parseChecksumFor(sumsText, delta.ManifestName)
	if wantManifestSum == "" {
		return errors.New("DELTAS.json not listed in SHA256SUMS")
	}
	msum := sha256.Sum256(mb)
	if !strings.EqualFold(hex.EncodeToString(msum[:]), wantManifestSum) {
		return errors.New("DELTAS.json checksum mismatch")
	}
	var m delta.Manifest
	if err := json.Unmarshal(mb, &m); err != nil {
		return err
	}
	baseBytes, err := os.ReadFile(exe)
	if err != nil {
		return err
	}
	bsum := sha256.Sum256(baseBytes)
	baseHex := hex.EncodeToString(bsum[:])
	p, ok := m.Find(cloudReleaseAsset, baseHex)
	if !ok || p.Tree {
		return errors.New("no matching delta patch for current binary")
	}
	if !strings.EqualFold(p.Target, wantTargetSum) {
		return errors.New("delta target checksum mismatch")
	}
	wantPatchSum := parseChecksumFor(sumsText, p.File)
	if wantPatchSum == "" {
		return fmt.Errorf("patch %s not listed in SHA256SUMS", p.File)
	}
	patchURL := assetMap[p.File]
	if patchURL == "" {
		return fmt.Errorf("patch asset %s missing URL", p.File)
	}

	preq, err := cloudGHRequest(context.Background(), http.MethodGet, patchURL, "")
	if err != nil {
		return err
	}
	presp, err := client.Do(preq)
	if err != nil {
		return err
	}
	defer presp.Body.Close()
	if presp.StatusCode != http.StatusOK {
		return fmt.Errorf("patch download answered %d", presp.StatusCode)
	}
	if p.Size > 0 {
		u.total.Store(p.Size)
	} else if presp.ContentLength > 0 {
		u.total.Store(presp.ContentLength)
	}
	patchFile, err := os.CreateTemp(filepath.Dir(tmpPath), "magpie-patch-*.zst")
	if err != nil {
		return err
	}
	patchPath := patchFile.Name()
	defer func() {
		patchFile.Close()
		_ = os.Remove(patchPath)
	}()
	pbw := bufio.NewWriterSize(patchFile, cloudIOBufSize)
	ph := sha256.New()
	mw := io.MultiWriter(pbw, ph)
	buf := make([]byte, cloudIOBufSize)
	var written int64
	for {
		n, rerr := presp.Body.Read(buf)
		if n > 0 {
			if _, werr := mw.Write(buf[:n]); werr != nil {
				return werr
			}
			written += int64(n)
			u.done.Store(written)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	if err := pbw.Flush(); err != nil {
		return err
	}
	if !strings.EqualFold(hex.EncodeToString(ph.Sum(nil)), wantPatchSum) {
		return errors.New("patch SHA-256 verification failed")
	}
	if _, err := patchFile.Seek(0, io.SeekStart); err != nil {
		return err
	}

	out, err := os.Create(tmpPath)
	if err != nil {
		return err
	}
	obw := bufio.NewWriterSize(out, cloudIOBufSize)
	oh := sha256.New()
	if err := delta.Apply(baseBytes, bufio.NewReaderSize(patchFile, cloudIOBufSize), io.MultiWriter(obw, oh)); err != nil {
		out.Close()
		return fmt.Errorf("delta apply: %w", err)
	}
	if err := obw.Flush(); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if !strings.EqualFold(hex.EncodeToString(oh.Sum(nil)), wantTargetSum) {
		return errors.New("reconstructed binary SHA-256 mismatch")
	}
	return nil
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
