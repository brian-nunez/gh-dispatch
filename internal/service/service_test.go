package service_test

import (
	"strings"
	"testing"

	"github.com/brian-nunez/gh-dispatch/internal/service"
)

func TestRenderUnits(t *testing.T) {
	t.Parallel()

	mac, err := service.RenderUnit(
		"darwin",
		"/usr/local/bin/gh-dispatch",
		"/Users/me/.config/gh-dispatch",
		"/Users/me/Library/Application Support/gh-dispatch",
	)
	if err != nil {
		t.Fatalf("darwin render failed: %v", err)
	}

	if !strings.Contains(mac, service.LaunchdLabel) ||
		!strings.Contains(mac, "<string>watch</string>") ||
		!strings.Contains(mac, "<key>PATH</key>") {
		t.Fatalf("unexpected plist:\n%s", mac)
	}

	lin, err := service.RenderUnit(
		"linux",
		"/usr/local/bin/gh-dispatch",
		"/home/me/.config/gh-dispatch",
		"/home/me/.local/state/gh-dispatch",
	)
	if err != nil {
		t.Fatalf("linux render failed: %v", err)
	}

	if !strings.Contains(lin, "ExecStart=") || !strings.Contains(lin, "watch") {
		t.Fatalf("unexpected unit:\n%s", lin)
	}
}
