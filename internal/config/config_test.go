package config

import "testing"

func TestNormalizeShareDomain(t *testing.T) {
	for in, want := range map[string]string{
		"acme-dev.com":          "acme-dev.com",
		" *.acme-dev.com ":      "acme-dev.com",
		"https://acme-dev.com/": "acme-dev.com",
		".Acme-Dev.com":         "acme-dev.com",
	} {
		if got := normalizeShareDomain(in); got != want {
			t.Errorf("normalizeShareDomain(%q) = %q, want %q", in, got, want)
		}
	}
}

// The port is only in the address when Caddy isn't on the usual one.
func TestSiteURL(t *testing.T) {
	usual := &Config{HTTPPort: "80", HTTPSPort: "443"}
	moved := &Config{HTTPPort: "8080", HTTPSPort: "8443"}
	for _, c := range []struct {
		cfg   *Config
		https bool
		want  string
	}{
		{&Config{}, true, "https://blog.test"},
		{usual, true, "https://blog.test"},
		{usual, false, "http://blog.test"},
		{moved, true, "https://blog.test:8443"},
		{moved, false, "http://blog.test:8080"},
	} {
		if got := c.cfg.SiteURL("blog", c.https); got != c.want {
			t.Errorf("SiteURL(https=%v) on ports %q/%q = %q, want %q", c.https, c.cfg.HTTPPort, c.cfg.HTTPSPort, got, c.want)
		}
	}
}
