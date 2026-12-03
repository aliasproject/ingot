package link

import (
	"strings"
	"testing"
)

func TestIsDesktopEngine(t *testing.T) {
	for os, want := range map[string]bool{"Docker Desktop": true, "OrbStack": true, "Arch Linux": false, "Ubuntu 24.04.1 LTS": false, "": false} {
		if got := isDesktopEngine(os); got != want {
			t.Errorf("isDesktopEngine(%q) = %v, want %v", os, got, want)
		}
	}
}

func TestRelayCaddyfile(t *testing.T) {
	cfg := relayCaddyfile("/vhosts/links/api.sock", "3000")
	for _, want := range []string{
		"bind unix//vhosts/links/api.sock",
		"reverse_proxy localhost:3000 {",
		"header_up X-Forwarded-Proto {http.request.header.X-Forwarded-Proto}",
		"header X-Ingot-Link down",
		"admin off",
	} {
		if !strings.Contains(cfg, want) {
			t.Errorf("relay config lacks %q:\n%s", want, cfg)
		}
	}
}

func TestValidProject(t *testing.T) {
	for name, ok := range map[string]bool{"api": true, "my-app_2": true, "My App": false, "a.b": false, "-x": false, "": false, "../x": false, strings.Repeat("a", 63): true, strings.Repeat("a", 64): false} {
		if (ValidateProject(name) == nil) != ok {
			t.Errorf("ValidateProject(%q) ok = %v, want %v", name, !ok, ok)
		}
	}
}
