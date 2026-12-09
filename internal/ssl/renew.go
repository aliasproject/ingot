package ssl

import (
	"fmt"

	"github.com/aliasproject/ingot/internal/config"
	"github.com/aliasproject/ingot/internal/utils"
)

// renewSuffix marks a certificate's old files while `ingot cert renew`
// issues new ones beside them.
const renewSuffix = ".renewing"

// The scripts below run in a throwaway alpine container with the
// ingot_certs volume at $CERTS and the domain in $DOMAIN, so a folder name
// never ends up inside the shell text.

// renewStashScript moves the domain's key, csr and crt aside, so the openssl
// image issues a new key and certificate instead of keeping the old ones.
const renewStashScript = `cd "$CERTS" && for f in "$DOMAIN.crt" "$DOMAIN.key" "$DOMAIN.csr"; do
	if [ -f "$f" ]; then mv -f "$f" "$f` + renewSuffix + `"; fi
done`

// renewRestoreScript puts the old files back after a failed renewal,
// dropping anything the failed run left half-written, so the vhost still
// has a certificate to load.
const renewRestoreScript = `cd "$CERTS" && for f in "$DOMAIN.crt" "$DOMAIN.key" "$DOMAIN.csr"; do
	rm -f "$f"
	if [ -f "$f` + renewSuffix + `" ]; then mv -f "$f` + renewSuffix + `" "$f"; fi
done`

// renewDiscardScript deletes the old files once the new ones are in place.
const renewDiscardScript = `cd "$CERTS" && rm -f "$DOMAIN.crt` + renewSuffix + `" "$DOMAIN.key` + renewSuffix + `" "$DOMAIN.csr` + renewSuffix + `"`

// renewRecoverScript finishes a renewal that was interrupted (Ctrl-C, a
// Docker crash) before its old files were restored or deleted. If a new
// key and certificate were both written, the old files are deleted;
// otherwise the old ones are put back, as renewRestoreScript does. With no
// old files left over it does nothing.
const renewRecoverScript = `cd "$CERTS" || exit 1
[ -f "$DOMAIN.crt` + renewSuffix + `" ] || [ -f "$DOMAIN.key` + renewSuffix + `" ] || exit 0
if [ -f "$DOMAIN.crt" ] && [ -f "$DOMAIN.key" ]; then
	` + renewDiscardScript + `
else
	` + renewRestoreScript + `
fi`

func (m *Manager) runCertScript(domain, script string) error {
	return m.docker.Run("run", "--rm",
		"-v", config.CertsVolume()+":/certificates",
		"-e", "CERTS=/certificates",
		"-e", "DOMAIN="+domain,
		"alpine:latest",
		"sh", "-c", script,
	)
}

// RecoverInterruptedRenewal puts domain's certificate back in order after
// a `cert renew` that stopped halfway, which left the vhost pointing at
// files that had been moved aside. Run it before checking whether the
// certificate exists.
func (m *Manager) RecoverInterruptedRenewal(domain string) error {
	return m.runCertScript(domain, renewRecoverScript)
}

// RenewCertificate replaces domain's certificate with a new key and a new
// certificate signed by the current Ingot CA, whatever state the old one
// is in. If issuing fails, the old certificate is put back, so Caddy can
// still load the vhost. Caddy isn't reloaded: the caller does that once,
// after every certificate is renewed.
func (m *Manager) RenewCertificate(domain string) error {
	if !m.caExistsInVolume() {
		return fmt.Errorf("CA certificate not found. Run 'ingot global start' first")
	}
	if err := m.runCertScript(domain, renewStashScript); err != nil {
		return fmt.Errorf("failed to move the old certificate aside: %w", err)
	}
	if err := m.GenerateCertificate(domain); err != nil {
		if restoreErr := m.runCertScript(domain, renewRestoreScript); restoreErr != nil {
			return fmt.Errorf("%w; restoring the old certificate also failed: %v", err, restoreErr)
		}
		return err
	}
	if !m.certificateExists(domain) {
		if restoreErr := m.runCertScript(domain, renewRestoreScript); restoreErr != nil {
			return fmt.Errorf("no new certificate was written for %s, and restoring the old one failed: %v", domain, restoreErr)
		}
		return fmt.Errorf("no new certificate was written for %s; the old one was kept", domain)
	}
	if err := m.runCertScript(domain, renewDiscardScript); err != nil {
		// The new certificate is in place; the leftovers are harmless.
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Couldn't delete the old certificate files for %s: %v\n", domain, err)
	}
	return nil
}
