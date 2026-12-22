package plugin

import (
	"context"
	"strings"
	"testing"
)

func TestCloudDisablesPluginHostFromInit(t *testing.T) {
	if !DisableHost.Load() {
		t.Fatal("DisableHost must be true from init in cloud-only builds")
	}
	if !noBackgroundList.Load() {
		t.Fatal("noBackgroundList must be true from init in cloud-only builds")
	}
	if !noPageServices.Load() {
		t.Fatal("noPageServices must be true from init in cloud-only builds")
	}

	// CLI calls ListInBackground(true) and ServePages(true) before gui starts;
	// both must stay off when DisableHost is set.
	ListInBackground(true)
	if !noBackgroundList.Load() {
		t.Fatal("ListInBackground(true) must stay disabled when DisableHost is true")
	}
	ServePages(true)
	if !noPageServices.Load() {
		t.Fatal("ServePages(true) must stay disabled when DisableHost is true")
	}

	if err := Warm(context.Background()); err != nil {
		t.Fatalf("Warm returned unexpected error: %v", err)
	}
	if Running() {
		t.Fatal("plugin host must not be running after Warm")
	}
	if _, err := start(context.Background()); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("start err = %v, want disabled error", err)
	}
}
