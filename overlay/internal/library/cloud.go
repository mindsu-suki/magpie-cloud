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
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/yetone/magpie/internal/cloudmode"
)

const (
	// CloudBorrowID is the borrow source key used when merging the configured
	// cloud server's shared Library (/v1/magpie/library) into the local Library.
	CloudBorrowID = "cloud"

	cloudLibraryPath   = "/v1/magpie/library"
	cloudLibraryMax    = 48 << 20
	cloudLibraryWait   = 60 * time.Second
	cloudLibraryEvery     = 60 * time.Second
	cloudLibraryIdleEvery = 5 * time.Minute
	cloudLibraryIdleAfter = 3 * time.Minute
)

func cloudHostName(baseURL string) string {
	if u, err := url.Parse(baseURL); err == nil && u.Host != "" {
		return u.Host
	}
	return "cloud"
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
// directly without duplicating them into local library.json.
func KeepCloudLibrarySynced(ctx context.Context) {
	syncIfNeeded := func() {
		cfg := cloudmode.Load()
		if !cfg.Configured() || cfg.WebKey != "" {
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
