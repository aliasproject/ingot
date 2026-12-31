package utils

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// Variables, not constants, so tests can point them at a temporary directory.
var (
	// resolvedDropIn is where Ingot pointed systemd-resolved at ingot_dns
	// before it used delegates, and still does before systemd 258. DNS= there
	// adds a server for every lookup, not only .test: Domains=~test sends
	// .test to it but keeps nothing else away. So each name this machine looks
	// up also goes to ingot_dns, and resolved logs a stream of "degraded
	// feature set" warnings while the container is down (ALI-864).
	resolvedDropIn = "/etc/systemd/resolved.conf.d/ingot.conf"

	// resolvedDelegate sends only .test to ingot_dns (systemd.dns-delegate(5)).
	resolvedDelegate = "/etc/systemd/dns-delegate.d/ingot.dns-delegate"

	// dnsmasqDropIn does the same where dnsmasq is the resolver.
	dnsmasqDropIn = "/etc/dnsmasq.d/ingot.conf"
)

// delegateMinVersion is the first systemd that reads *.dns-delegate files.
const delegateMinVersion = 258

// parseSystemdVersion reads the major version from `resolvectl --version`,
// whose first line looks like "systemd 263 (263-1-arch)" or "systemd 258~rc2
// (...)". It returns 0 when there is none.
func parseSystemdVersion(out string) int {
	fields := strings.Fields(out)
	if len(fields) < 2 || fields[0] != "systemd" {
		return 0
	}
	digits := fields[1]
	if end := strings.IndexFunc(digits, func(r rune) bool { return r < '0' || r > '9' }); end >= 0 {
		digits = digits[:end]
	}
	version, err := strconv.Atoi(digits)
	if err != nil {
		return 0
	}
	return version
}

// systemdVersion returns the installed systemd's major version, or 0 when it
// can't tell, which callers treat as too old for delegates.
func systemdVersion() int {
	out, err := exec.Command("resolvectl", "--version").Output()
	if err != nil {
		return 0
	}
	return parseSystemdVersion(string(out))
}

// resolvedConfig returns the file that points this version of systemd-resolved
// at ingot_dns on port, its content, and the other version's file, which must
// not stay beside it.
func resolvedConfig(version int, port string) (path, content, stale string) {
	if version >= delegateMinVersion {
		return resolvedDelegate, "[Delegate]\nDNS=127.0.0.1:" + port + "\nDomains=~test\n", resolvedDropIn
	}
	return resolvedDropIn, "[Resolve]\nDNS=127.0.0.1:" + port + "\nDomains=~test\n", resolvedDelegate
}

// setupSystemdResolved configures systemd-resolved for .test domains
func setupSystemdResolved() error {
	path, content, stale := resolvedConfig(systemdVersion(), dnsPort())

	// Set the modes: sudo keeps a strict umask such as 077, and resolved,
	// which runs as its own user, would silently skip a file it can't read.
	if err := exec.Command("sudo", "install", "-d", "-m", "0755", filepath.Dir(path)).Run(); err != nil {
		return fmt.Errorf("failed to create %s: %w", filepath.Dir(path), err)
	}

	cmd := exec.Command("sudo", "tee", path)
	cmd.Stdin = strings.NewReader(content)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("failed to write %s: %w", path, err)
	}
	if err := exec.Command("sudo", "chmod", "0644", path).Run(); err != nil {
		return fmt.Errorf("failed to make %s readable: %w", path, err)
	}

	// No FileExists check first: it runs without sudo, so it would miss a
	// file in a directory only root can read.
	if err := exec.Command("sudo", "rm", "-f", stale).Run(); err != nil {
		return fmt.Errorf("failed to remove %s: %w", stale, err)
	}

	if err := exec.Command("sudo", "systemctl", "restart", "systemd-resolved").Run(); err != nil {
		return fmt.Errorf("failed to restart systemd-resolved: %w", err)
	}

	// Flush DNS cache
	if CommandExists("resolvectl") {
		exec.Command("sudo", "resolvectl", "flush-caches").Run()
	} else if CommandExists("systemd-resolve") {
		exec.Command("sudo", "systemd-resolve", "--flush-caches").Run()
	}

	return nil
}

// ResolverSendsAllLookups reports whether this machine still has the drop-in
// that sends every DNS lookup to ingot_dns although its systemd can send only
// .test. Running dns-setup again replaces it.
func ResolverSendsAllLookups() bool {
	return FileExists(resolvedDropIn) && systemdVersion() >= delegateMinVersion
}
