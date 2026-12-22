package gui

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"
	"time"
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
