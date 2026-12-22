package cloudmode

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNormalizeURL(t *testing.T) {
	cases := []struct {
		raw     string
		want    string
		wantKey string
		wantErr bool
	}{
		{"https://api.example.com/", "https://api.example.com", "", false},
		{"api.example.com/v1", "https://api.example.com", "", false},
		{"https://api.example.com/v1/models", "https://api.example.com", "", false},
		{"https://api.example.com/?k=secret1234567890", "https://api.example.com", "secret1234567890", false},
		{"http://127.0.0.1:3425/v1", "http://127.0.0.1:3425", "", false},
		{"http://192.168.1.10:3430", "http://192.168.1.10:3430", "", false},
		{"http://box.ts.net:3430", "http://box.ts.net:3430", "", false},
		{"http://api.example.com", "", "", true},
		{"ftp://api.example.com", "", "", true},
		{"https://user:pass@api.example.com", "", "", true},
		{"", "", "", true},
	}
	for _, tc := range cases {
		got, key, err := NormalizeURL(tc.raw)
		if (err != nil) != tc.wantErr {
			t.Errorf("NormalizeURL(%q) err=%v wantErr=%v", tc.raw, err, tc.wantErr)
			continue
		}
		if got != tc.want || key != tc.wantKey {
			t.Errorf("NormalizeURL(%q) = (%q, %q), want (%q, %q)", tc.raw, got, key, tc.want, tc.wantKey)
		}
	}
}

func TestSaveLoadAndKeys(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("APPDATA", dir)
	t.Setenv("HOME", dir)

	cfg := Config{
		URL:      "https://api.example.com/v1/",
		AdminKey: "sk-admin-test",
	}
	if err := Save(cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if got := Load(); got.URL != "https://api.example.com" || got.EffectiveAgentKey() != "sk-admin-test" {
		t.Fatalf("unexpected loaded config: %+v", got)
	}
	if !IsTarget("https://api.example.com/v1/") {
		t.Fatalf("IsTarget should match normalized cloud URL")
	}
	if IsTarget("http://127.0.0.1:3425") {
		t.Fatalf("IsTarget must not match loopback")
	}
	if !IsCloudKey("sk-admin-test") || IsCloudKey("sk-other") {
		t.Fatalf("IsCloudKey mismatch")
	}
	cfg.AgentKey = "sk-agent-test"
	if err := Save(cfg); err != nil {
		t.Fatalf("Save agent key: %v", err)
	}
	if got := EffectiveAgentKey(); got != "sk-agent-test" {
		t.Fatalf("EffectiveAgentKey = %q, want sk-agent-test", got)
	}
	if got := Load().EffectiveWebURL(); got != "https://api.example.com" {
		t.Fatalf("EffectiveWebURL default = %q, want https://api.example.com", got)
	}
	cfg.WebURL = "https://web.example.com/?k=webkey-from-url"
	cfg.WebBasicUser = "admin"
	cfg.WebBasicPass = "s3cr3t"
	if err := Save(cfg); err != nil {
		t.Fatalf("Save web config: %v", err)
	}
	gotWeb := Load()
	if gotWeb.EffectiveWebURL() != "https://web.example.com" || gotWeb.WebKey != "webkey-from-url" || gotWeb.WebBasicUser != "admin" || gotWeb.WebBasicPass != "s3cr3t" {
		t.Fatalf("unexpected web config: %+v", gotWeb)
	}
	if !IsCloudKey("sk-admin-test") || !IsCloudKey("sk-agent-test") {
		t.Fatalf("both admin and agent keys should be recognized")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(File()), "cloud-mode.json")); err != nil {
		t.Fatalf("expected cloud-mode.json to exist: %v", err)
	}
	if err := Save(Config{}); err != nil {
		t.Fatalf("Save empty: %v", err)
	}
	if Configured() {
		t.Fatalf("expected Configured() == false after forget")
	}
}

func TestLoadFastPathAndPathSwitch(t *testing.T) {
	dir1 := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir1)
	t.Setenv("APPDATA", dir1)
	t.Setenv("HOME", dir1)
	if err := Save(Config{URL: "https://one.example.com", AdminKey: "sk-one"}); err != nil {
		t.Fatalf("Save dir1: %v", err)
	}
	if got := TargetURL(); got != "https://one.example.com" {
		t.Fatalf("got %q, want https://one.example.com", got)
	}
	// Switching config dir must immediately bypass the cached entry for dir1.
	dir2 := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir2)
	t.Setenv("APPDATA", dir2)
	t.Setenv("HOME", dir2)
	if got := TargetURL(); got != "" {
		t.Fatalf("switching to empty dir2 returned stale %q", got)
	}
	if err := Save(Config{URL: "https://two.example.com", AdminKey: "sk-two"}); err != nil {
		t.Fatalf("Save dir2: %v", err)
	}
	if got := TargetURL(); got != "https://two.example.com" {
		t.Fatalf("got %q, want https://two.example.com", got)
	}
	if Transport() == nil {
		t.Fatalf("Transport() must return shared pooled transport")
	}
}

func BenchmarkLoadCached(b *testing.B) {
	dir := b.TempDir()
	b.Setenv("XDG_CONFIG_HOME", dir)
	b.Setenv("APPDATA", dir)
	b.Setenv("HOME", dir)
	if err := Save(Config{URL: "https://bench.example.com", AdminKey: "sk-admin", AgentKey: "sk-agent"}); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	b.ReportAllocs()
	for b.Loop() {
		_ = Load()
	}
}
