package ssl

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"testing"
)

// runRenewScript runs one of the renew scripts the way the alpine
// container does, against dir.
func runRenewScript(t *testing.T, dir, domain, script string) {
	t.Helper()
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = append(os.Environ(), "CERTS="+dir, "DOMAIN="+domain)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("script failed: %v\n%s", err, out)
	}
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func readDir(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := make(map[string]string)
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		got[e.Name()] = string(b)
	}
	return got
}

func assertFiles(t *testing.T, got, want map[string]string) {
	t.Helper()
	if len(got) != len(want) {
		var names []string
		for n := range got {
			names = append(names, n)
		}
		sort.Strings(names)
		t.Fatalf("files = %v, want %d files", names, len(want))
	}
	for name, content := range want {
		if got[name] != content {
			t.Errorf("%s = %q, want %q", name, got[name], content)
		}
	}
}

// The CA and other projects' files must never be touched.
var untouched = map[string]string{
	"IngotLocalCA.pem": "ca",
	"IngotLocalCA.key": "ca key",
	"other.test.crt":   "other crt",
	"other.test.key":   "other key",
}

func merged(a, b map[string]string) map[string]string {
	out := make(map[string]string)
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}

func TestRenewStashMovesOnlyTheDomainsFilesAside(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, merged(untouched, map[string]string{
		"blog.test.crt": "old crt",
		"blog.test.key": "old key",
		"blog.test.csr": "old csr",
	}))

	runRenewScript(t, dir, "blog.test", renewStashScript)

	assertFiles(t, readDir(t, dir), merged(untouched, map[string]string{
		"blog.test.crt.renewing": "old crt",
		"blog.test.key.renewing": "old key",
		"blog.test.csr.renewing": "old csr",
	}))
}

func TestRenewStashWithoutACSR(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"blog.test.crt": "old crt", "blog.test.key": "old key"})

	runRenewScript(t, dir, "blog.test", renewStashScript)

	assertFiles(t, readDir(t, dir), map[string]string{
		"blog.test.crt.renewing": "old crt",
		"blog.test.key.renewing": "old key",
	})
}

func TestRenewRestorePutsTheOldCertificateBack(t *testing.T) {
	dir := t.TempDir()
	// A failed run left a new key and csr but no certificate.
	writeFiles(t, dir, merged(untouched, map[string]string{
		"blog.test.crt.renewing": "old crt",
		"blog.test.key.renewing": "old key",
		"blog.test.key":          "half-done key",
		"blog.test.csr":          "half-done csr",
	}))

	runRenewScript(t, dir, "blog.test", renewRestoreScript)

	assertFiles(t, readDir(t, dir), merged(untouched, map[string]string{
		"blog.test.crt": "old crt",
		"blog.test.key": "old key",
	}))
}

func TestRenewDiscardKeepsTheNewCertificate(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, merged(untouched, map[string]string{
		"blog.test.crt.renewing": "old crt",
		"blog.test.key.renewing": "old key",
		"blog.test.csr.renewing": "old csr",
		"blog.test.crt":          "new crt",
		"blog.test.key":          "new key",
		"blog.test.csr":          "new csr",
	}))

	runRenewScript(t, dir, "blog.test", renewDiscardScript)

	assertFiles(t, readDir(t, dir), merged(untouched, map[string]string{
		"blog.test.crt": "new crt",
		"blog.test.key": "new key",
		"blog.test.csr": "new csr",
	}))
}

// The domain comes from a folder name and reaches the shell only as
// $DOMAIN, so shell syntax in it is just part of a filename.
func TestRenewScriptsDontRunTheDomain(t *testing.T) {
	dir := t.TempDir()
	domain := "x; touch pwned #.test"
	writeFiles(t, dir, map[string]string{domain + ".crt": "crt", domain + ".key": "key"})

	runRenewScript(t, dir, domain, renewStashScript)
	runRenewScript(t, dir, domain, renewRestoreScript)

	assertFiles(t, readDir(t, dir), map[string]string{domain + ".crt": "crt", domain + ".key": "key"})
}

// A renew interrupted after the old files were moved aside leaves the
// vhost pointing at files that aren't there. The next renew must put them
// back, or it reports the project as having no certificate.
func TestRenewRecoverRestoresAStashedCertificate(t *testing.T) {
	dir := t.TempDir()
	files := merged(untouched, map[string]string{
		"blog.test.crt": "old crt",
		"blog.test.key": "old key",
		"blog.test.csr": "old csr",
	})
	writeFiles(t, dir, files)
	runRenewScript(t, dir, "blog.test", renewStashScript)
	// Interrupted while issuing: a new key, no certificate yet.
	writeFiles(t, dir, map[string]string{"blog.test.key": "half-done key"})

	runRenewScript(t, dir, "blog.test", renewRecoverScript)

	assertFiles(t, readDir(t, dir), files)
}

func TestRenewRecoverKeepsAFinishedNewCertificate(t *testing.T) {
	dir := t.TempDir()
	// Interrupted after issuing, before the old files were deleted.
	writeFiles(t, dir, merged(untouched, map[string]string{
		"blog.test.crt.renewing": "old crt",
		"blog.test.key.renewing": "old key",
		"blog.test.crt":          "new crt",
		"blog.test.key":          "new key",
		"blog.test.csr":          "new csr",
	}))

	runRenewScript(t, dir, "blog.test", renewRecoverScript)

	assertFiles(t, readDir(t, dir), merged(untouched, map[string]string{
		"blog.test.crt": "new crt",
		"blog.test.key": "new key",
		"blog.test.csr": "new csr",
	}))
}

func TestRenewRecoverLeavesAnUninterruptedCertificateAlone(t *testing.T) {
	for _, files := range []map[string]string{
		merged(untouched, map[string]string{"blog.test.crt": "crt", "blog.test.key": "key"}),
		// No certificate at all (served over HTTP) stays that way.
		untouched,
	} {
		dir := t.TempDir()
		writeFiles(t, dir, files)

		runRenewScript(t, dir, "blog.test", renewRecoverScript)

		assertFiles(t, readDir(t, dir), files)
	}
}
