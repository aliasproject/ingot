package e2e

import (
	"maps"
	"os"
	"path/filepath"
	"testing"
)

func TestCheckSettings(t *testing.T) {
	binary := func(name, content string) string {
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	good := map[string]string{
		"INGOT_NAMESPACE":      "ci",
		"INGOT_HTTP_PORT":      "8080",
		"INGOT_HTTPS_PORT":     "8443",
		"INGOT_DNS_PORT":       "15354",
		"INGOT_MAIL_SMTP_PORT": "11025",
		"INGOT_MAIL_UI_PORT":   "18025",
		"INGOT_DATABASE_PORT":  "13306",
		"INGOT_IDLE_IMAGE":     "ingot-idle:ci",
		"INGOT_E2E_BIN":        binary("ingot", "\x7fELF INGOT_NAMESPACE"),
	}
	check := func(env map[string]string) error {
		return checkSettings(func(name string) string { return env[name] })
	}
	if err := check(good); err != nil {
		t.Fatalf("CI's settings: %v", err)
	}
	for name, values := range map[string][]string{
		// ingot trims spaces, so " " is no namespace at all.
		"INGOT_NAMESPACE":      {"", " ", "ci ", "CI", "a_b"},
		"INGOT_HTTP_PORT":      {"", "80", " 80", "080", "x", "0", "8443"},
		"INGOT_HTTPS_PORT":     {"", "443", "443 "},
		"INGOT_DNS_PORT":       {"", "5354"},
		"INGOT_MAIL_SMTP_PORT": {"", "1025"},
		"INGOT_MAIL_UI_PORT":   {"", "8025"},
		"INGOT_DATABASE_PORT":  {"", "3306", "5432"},
		"INGOT_IDLE_IMAGE":     {"", " "},
		"INGOT_E2E_BIN":        {"", "ingot", "/nonexistent/ingot", binary("old", "\x7fELF INGOT_HTTP_PORT")},
	} {
		for _, value := range values {
			env := maps.Clone(good)
			env[name] = value
			if check(env) == nil {
				t.Errorf("%s=%q accepted", name, value)
			}
		}
	}
}
