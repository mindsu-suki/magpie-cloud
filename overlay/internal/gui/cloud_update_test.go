package gui

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/yetone/magpie/internal/update/delta"
)

func TestCloudUpdaterCheckAndDownload(t *testing.T) {
	payload := []byte("fake-magpie-cloud-exe-bytes")
	sum := sha256.Sum256(payload)
	hexSum := hex.EncodeToString(sum[:])

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/" + CloudReleaseRepo + "/releases/latest":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v9.9.9",
				"body":     "cloud update test notes",
				"html_url": srv.URL + "/release/v9.9.9",
				"assets": []map[string]any{
					{"name": cloudReleaseAsset, "browser_download_url": srv.URL + "/bin", "size": len(payload)},
					{"name": cloudSumsAsset, "browser_download_url": srv.URL + "/sums", "size": 100},
				},
			})
		case "/sums":
			fmt.Fprintf(w, "%s  %s\n", hexSum, cloudReleaseAsset)
		case "/bin":
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	oldAPI := cloudUpdateAPI
	oldVer := Version
	cloudUpdateAPI = srv.URL
	Version = "1.0.0"
	defer func() {
		cloudUpdateAPI = oldAPI
		Version = oldVer
	}()

	u := &cloudUpdater{}
	u.runCheck()
	j := u.json()
	wantState := "found"
	if runtime.GOOS != "windows" || runtime.GOARCH != "amd64" {
		wantState = "available"
	}
	if j.State != wantState || j.Latest != "9.9.9" {
		t.Fatalf("expected state=%s latest=9.9.9, got %+v", wantState, j)
	}
	if got := parseChecksumFor(fmt.Sprintf("%s  %s\n", hexSum, cloudReleaseAsset), cloudReleaseAsset); got != hexSum {
		t.Fatalf("parseChecksumFor mismatch: got %q want %q", got, hexSum)
	}
	_ = time.Second
}

func TestCloudUpdaterDeltaApply(t *testing.T) {
	base := bytes.Repeat([]byte("old-magpie-cloud-binary-content-"), 256)
	target := append(append([]byte{}, base[:4096]...), []byte("new-patch-bytes-here")...)
	target = append(target, base[4116:]...)

	var patchBuf bytes.Buffer
	enc, err := zstd.NewWriter(&patchBuf, zstd.WithEncoderDictRaw(0, base))
	if err != nil {
		t.Fatalf("zstd.NewWriter: %v", err)
	}
	if _, err := enc.Write(target); err != nil {
		t.Fatalf("enc.Write: %v", err)
	}
	if err := enc.Close(); err != nil {
		t.Fatalf("enc.Close: %v", err)
	}
	patchBytes := patchBuf.Bytes()

	hexOf := func(b []byte) string {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}
	baseSum, targetSum, patchSum := hexOf(base), hexOf(target), hexOf(patchBytes)
	patchName := delta.FileName(cloudReleaseAsset, "1.0.0")
	manifestBytes, err := json.Marshal(delta.Manifest{
		Version: "1.0.1",
		Patches: []delta.Patch{{
			Asset:  cloudReleaseAsset,
			From:   "1.0.0",
			File:   patchName,
			Base:   baseSum,
			Target: targetSum,
			Size:   int64(len(patchBytes)),
		}},
	})
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	manifestSum := hexOf(manifestBytes)
	sumsText := fmt.Sprintf("%s  %s\n%s  %s\n%s  %s\n", targetSum, cloudReleaseAsset, manifestSum, delta.ManifestName, patchSum, patchName)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/DELTAS.json":
			_, _ = w.Write(manifestBytes)
		case "/" + patchName:
			_, _ = w.Write(patchBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	exe := filepath.Join(dir, "magpie.exe")
	tmp := filepath.Join(dir, "magpie.update.exe")
	if err := os.WriteFile(exe, base, 0o755); err != nil {
		t.Fatalf("write base exe: %v", err)
	}
	u := &cloudUpdater{}
	err = u.tryDelta(&http.Client{Timeout: 10 * time.Second}, exe, tmp, srv.URL+"/DELTAS.json", map[string]string{
		patchName: srv.URL + "/" + patchName,
	}, sumsText, targetSum)
	if err != nil {
		t.Fatalf("tryDelta failed: %v", err)
	}
	got, err := os.ReadFile(tmp)
	if err != nil {
		t.Fatalf("read tmp: %v", err)
	}
	if !bytes.Equal(got, target) {
		t.Fatalf("reconstructed binary mismatch: got %d bytes, want %d bytes", len(got), len(target))
	}
}
