package utils

import (
	"strings"
	"testing"
)

func TestParseSystemdVersion(t *testing.T) {
	for out, want := range map[string]int{
		"systemd 263 (263-1-arch)\n+PAM +AUDIT -SELINUX\n": 263,
		"systemd 257 (257.9-1~deb13u1)\n+PAM":              257,
		"systemd 258~rc2 (258~rc2-1)\n":                    258,
		"systemd 255.4 (255.4-1ubuntu8)":                   255,
		"":                                                 0,
		"systemd":                                          0,
		"systemd unknown":                                  0,
		"resolvconf 263":                                   0,
	} {
		if got := parseSystemdVersion(out); got != want {
			t.Errorf("parseSystemdVersion(%q) = %d, want %d", out, got, want)
		}
	}
}

func TestResolvedConfig(t *testing.T) {
	for _, tc := range []struct {
		version              int
		path, section, stale string
	}{
		{0, resolvedDropIn, "[Resolve]", resolvedDelegate},
		{257, resolvedDropIn, "[Resolve]", resolvedDelegate},
		{258, resolvedDelegate, "[Delegate]", resolvedDropIn},
		{263, resolvedDelegate, "[Delegate]", resolvedDropIn},
	} {
		path, content, stale := resolvedConfig(tc.version, "15354")
		if path != tc.path || stale != tc.stale {
			t.Errorf("systemd %d: path %q, stale %q; want %q, %q", tc.version, path, stale, tc.path, tc.stale)
		}
		// ~test, not test: without the ~ it is also a search domain, and a
		// lookup of "foo" would try foo.test.
		want := tc.section + "\nDNS=127.0.0.1:15354\nDomains=~test\n"
		if content != want {
			t.Errorf("systemd %d: content %q, want %q", tc.version, content, want)
		}
	}
	// resolved ignores files with any other suffix.
	if !strings.HasSuffix(resolvedDelegate, ".dns-delegate") {
		t.Errorf("%s must end in .dns-delegate", resolvedDelegate)
	}
}
