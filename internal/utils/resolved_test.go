package utils

import (
	"os"
	"path/filepath"
	"runtime"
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

// fakeResolved points the resolver files at a temporary directory and puts
// stand-ins for sudo, systemctl and resolvectl first on PATH, so nothing
// reaches this machine's resolver. sudo runs its command under umask 077.
func fakeResolved(t *testing.T, version string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("systemd-resolved is Linux only")
	}
	root, bin := t.TempDir(), t.TempDir()
	oldDropIn, oldDelegate, oldDnsmasq := resolvedDropIn, resolvedDelegate, dnsmasqDropIn
	t.Cleanup(func() { resolvedDropIn, resolvedDelegate, dnsmasqDropIn = oldDropIn, oldDelegate, oldDnsmasq })
	resolvedDropIn = filepath.Join(root, "resolved.conf.d", "ingot.conf")
	resolvedDelegate = filepath.Join(root, "dns-delegate.d", "ingot.dns-delegate")
	dnsmasqDropIn = filepath.Join(root, "dnsmasq.d", "ingot.conf")

	// The stand-in sudo runs nothing that names /etc: it notes it here, and
	// the test fails, since cleanup ignores errors.
	refused := filepath.Join(bin, "refused")
	t.Cleanup(func() {
		if out, err := os.ReadFile(refused); err == nil {
			t.Errorf("tried to change this machine: %s", out)
		}
	})
	for name, script := range map[string]string{
		"sudo":       "case \"$*\" in */etc/*) echo \"$*\" >>'" + refused + "'; exit 1;; esac\numask 077\nexec \"$@\"",
		"systemctl":  "exit 0",
		"resolvectl": "[ \"$1\" = --version ] && echo 'systemd " + version + " (test)'\nexit 0",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func writeFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSetupSystemdResolvedReplacesTheOtherFile(t *testing.T) {
	for _, tc := range []struct {
		version  string
		delegate bool
	}{{"263", true}, {"257", false}} {
		t.Run(tc.version, func(t *testing.T) {
			fakeResolved(t, tc.version)
			want, stale := resolvedDropIn, resolvedDelegate
			if tc.delegate {
				want, stale = resolvedDelegate, resolvedDropIn
			}
			writeFile(t, stale)
			if got := ResolverSendsAllLookups(); got != tc.delegate {
				t.Errorf("before setup: ResolverSendsAllLookups() = %v, want %v", got, tc.delegate)
			}

			if err := setupSystemdResolved(); err != nil {
				t.Fatal(err)
			}
			if FileExists(stale) {
				t.Errorf("%s is still there", stale)
			}
			// resolved runs as its own user, so others must be able to read it.
			for path, mode := range map[string]os.FileMode{filepath.Dir(want): 0o755, want: 0o644} {
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode().Perm() != mode {
					t.Errorf("%s has mode %o, want %o", path, info.Mode().Perm(), mode)
				}
			}
			if ResolverSendsAllLookups() {
				t.Error("after setup: ResolverSendsAllLookups() = true")
			}
			if ok, detail := TestDomainResolverStatus(); !ok || detail != want {
				t.Errorf("status = %v, %q; want true, %q", ok, detail, want)
			}

			writeFile(t, dnsmasqDropIn)
			if err := cleanupDNSLinux(); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{want, dnsmasqDropIn} {
				if FileExists(path) {
					t.Errorf("cleanup left %s", path)
				}
			}
		})
	}
}

// After a downgrade the delegate is still there, but nothing reads it.
func TestDelegateDoesNotCountBeforeSystemd258(t *testing.T) {
	fakeResolved(t, "257")
	writeFile(t, resolvedDelegate)
	if ok, detail := TestDomainResolverStatus(); ok && detail == resolvedDelegate {
		t.Error("the delegate counts as configured on systemd 257")
	}
}
