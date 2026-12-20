package ssl

import (
	"fmt"
	"github.com/aliasproject/ingot/internal/utils"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/aliasproject/ingot/internal/config"
	"github.com/aliasproject/ingot/internal/docker"
	"github.com/aliasproject/ingot/internal/idle"
)

// Manager handles SSL certificate operations
type Manager struct {
	docker *docker.Client
	config *config.Config
}

// NewManager creates a new SSL manager
func NewManager(dockerClient *docker.Client, cfg *config.Config) *Manager {
	return &Manager{
		docker: dockerClient,
		config: cfg,
	}
}

// SetupSSL sets up the SSL infrastructure
func (m *Manager) SetupSSL() error {
	fmt.Println("🔒 Setting up SSL certificates...")

	// Create certificates volume
	if err := m.docker.CreateVolume(config.CertsVolume()); err != nil {
		return fmt.Errorf("failed to create certificates volume: %w", err)
	}

	// Check if CA certificate already exists
	if !m.caExistsInVolume() {
		fmt.Println(utils.Colorize("[AUTH]", utils.ColorBlue) + " Generating CA certificate...")
		if err := m.generateCA(); err != nil {
			return fmt.Errorf("failed to generate CA certificate: %w", err)
		}
	}

	// CA certificate is now handled via temporary files during installation
	// No need to copy to host directory

	fmt.Println(utils.Colorize("[SUCCESS]", utils.ColorGreen) + " SSL setup complete")
	return nil
}

// CACertFile and CAKeyFile are the CA's filenames inside the ingot_certs
// volume, and CAName is its common name, which is how the OS trust stores
// and NSS databases find it. All three are set by openssl/entrypoint.sh.
const (
	CACertFile = "IngotLocalCA.pem"
	CAKeyFile  = "IngotLocalCA.key"
	CAName     = "Ingot Local CA"
)

// linuxCAFile is where the CA is installed on distros without p11-kit's
// `trust` (Debian/Ubuntu). IsCertificateInstalled can only check that the
// file exists, so the name is tied to the CA's: the "Alias Project" CA was
// installed as ingot-ca.crt, and finding that file must not count as
// trusting this one.
const linuxCAFile = "/usr/local/share/ca-certificates/ingot-local-ca.crt"

// PrepareCAForCaddy makes sure the CA exists and that Caddy's non-root user
// can read its private key. The reverse proxy's catch-all site issues
// on-demand certs signed by this CA (see services.baseCaddyfile), and Caddy
// loads the key at startup, so services.Manager.Start calls this before
// bringing the container up. The openssl image writes the key 0600
// root:root; like fixCertPermissions does for project keys, this opens it to
// group 0, which Caddy's appuser runs as.
func (m *Manager) PrepareCAForCaddy() error {
	if !m.caExistsInVolume() {
		fmt.Println(utils.Colorize("[AUTH]", utils.ColorBlue) + " Generating CA certificate...")
		if err := m.generateCA(); err != nil {
			return fmt.Errorf("failed to generate CA certificate: %w", err)
		}
	}
	return m.docker.Run("run", "--rm",
		"-v", config.CertsVolume()+":/certificates",
		"alpine:latest",
		"sh", "-c", "chgrp 0 /certificates/"+CAKeyFile+" && chmod 640 /certificates/"+CAKeyFile,
	)
}

// SetupProjectSSL generates SSL certificate for a project
func (m *Manager) SetupProjectSSL(projectName string) error {
	domain := projectName + ".test"

	fmt.Printf("  Generating SSL certificate for %s...\n", domain)

	// Check if CA certificate exists first
	if !m.caExistsInVolume() {
		return fmt.Errorf("CA certificate not found. Run 'ingot global start' first")
	}

	// Check if Caddy is running
	if !m.docker.ContainerExists(config.ProxyContainer()) {
		return fmt.Errorf("Caddy container not found. Run 'ingot global start' first")
	}

	// Check Caddy container is actually running
	info, err := m.docker.InspectContainer(config.ProxyContainer())
	if err != nil {
		return fmt.Errorf("failed to inspect Caddy container: %w", err)
	}
	if info.State != "running" {
		return fmt.Errorf("Caddy container is not running. Run 'ingot global start' first")
	}

	// Generate certificate for domain
	if err := m.GenerateCertificate(domain); err != nil {
		return fmt.Errorf("failed to generate certificate for %s: %w", domain, err)
	}

	// Verify certificate was created
	if !m.certificateExists(domain) {
		return fmt.Errorf("certificate generation failed - files not found for %s", domain)
	}

	// Create Caddy vhost configuration
	// Called by `ingot start`, so the project wakes on visits again even if
	// it was stopped with `ingot stop`.
	if err := m.createCaddyVhost(projectName, domain, false); err != nil {
		return fmt.Errorf("failed to create Caddy vhost: %w", err)
	}

	// Reload Caddy
	if err := m.reloadCaddy(); err != nil {
		return fmt.Errorf("failed to reload Caddy: %w", err)
	}

	fmt.Printf("  [SUCCESS] SSL certificate configured for %s\n", domain)
	return nil
}

// RepairVhosts regenerates the certificate (if missing) and Caddy vhost
// configuration for each of the given project names, without starting or
// otherwise touching their project containers, and without requiring Caddy to
// currently be running. Useful for applying a vhost template change to
// already-configured projects, including ones that are deliberately stopped.
// It does not reload/restart Caddy itself - the caller does that once, after
// every vhost has been rewritten. Returns the number of projects repaired
// successfully; per-project failures are collected but do not stop the rest.
func (m *Manager) RepairVhosts(projectNames []string) (int, error) {
	if !m.caExistsInVolume() {
		return 0, fmt.Errorf("CA certificate not found. Run 'ingot global start' first")
	}

	// Keep projects stopped with `ingot stop` stopped: a repair only fixes
	// configuration, it shouldn't make a visit start them again.
	stopped, err := m.StoppedProjects()
	if err != nil {
		return 0, fmt.Errorf("failed to read which projects are stopped: %w", err)
	}

	var errs []string
	repaired := 0

	for _, name := range projectNames {
		domain := name + ".test"

		if !m.certificateExists(domain) {
			if err := m.GenerateCertificate(domain); err != nil {
				errs = append(errs, fmt.Sprintf("%s: failed to generate certificate: %v", name, err))
				continue
			}
		} else if err := m.fixCertPermissions(domain); err != nil {
			// Heals certs generated before fixCertPermissions existed, or
			// whose permissions drifted some other way - repair should fix
			// exactly this kind of thing, not just missing files.
			errs = append(errs, fmt.Sprintf("%s: failed to fix certificate permissions: %v", name, err))
			continue
		}

		if err := m.createCaddyVhost(name, domain, stopped[name]); err != nil {
			errs = append(errs, fmt.Sprintf("%s: failed to write vhost: %v", name, err))
			continue
		}

		repaired++
	}

	if len(errs) > 0 {
		return repaired, fmt.Errorf("failed to repair %d project(s):\n  %s", len(errs), strings.Join(errs, "\n  "))
	}

	return repaired, nil
}

// RestartCaddy restarts the Caddy container so it picks up on-disk vhost
// changes even if it's currently crash-looping (unlike reloadCaddy, which
// requires Caddy to already be in a running state to accept `docker exec`).
func (m *Manager) RestartCaddy() error {
	return m.docker.Run("restart", config.ProxyContainer())
}

// ReloadCaddy makes the running reverse proxy re-read /etc/caddy/Caddyfile
// (and everything it imports) without dropping connections.
func (m *Manager) ReloadCaddy() error {
	return m.reloadCaddy()
}

// EnsureCertificate generates the certificate for domain if it doesn't
// exist yet, or makes sure Caddy can read it if it does. The CA must exist.
func (m *Manager) EnsureCertificate(domain string) error {
	if !m.caExistsInVolume() {
		return fmt.Errorf("CA certificate not found. Run 'ingot global start' first")
	}
	if m.certificateExists(domain) {
		return m.fixCertPermissions(domain)
	}
	return m.GenerateCertificate(domain)
}

// RemoveCertificate deletes domain's certificate files from the ingot_certs
// volume, .csr included so nothing of it is left behind. It works whether
// or not Caddy is running.
func (m *Manager) RemoveCertificate(domain string) error {
	return m.docker.Run("run", "--rm", "-v", config.CertsVolume()+":/certs", "alpine:latest",
		"sh", "-c", fmt.Sprintf("rm -f /certs/%s.crt /certs/%s.key /certs/%s.csr", domain, domain, domain))
}

// RemoveProjectSSL removes SSL configuration for a project
func (m *Manager) RemoveProjectSSL(projectName string) error {
	domain := projectName + ".test"

	if err := m.RemoveCertificate(domain); err != nil {
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Failed to remove certificate files: %v\n", err)
	}

	// Update vhost to use HTTP instead of HTTPS
	if err := m.updateVhostToHTTP(projectName); err != nil {
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Failed to update vhost to HTTP: %v\n", err)
	}

	return nil
}

// RemoveProjectVhost removes the Caddy vhost configuration for a project
func (m *Manager) RemoveProjectVhost(projectName string) error {
	// Remove vhost file directly from ingot_vhosts volume
	// This works regardless of Caddy container state
	if err := m.docker.Run("run", "--rm", "-v", config.VhostsVolume()+":/vhosts", "alpine:latest",
		"rm", "-f", fmt.Sprintf("/vhosts/%s.caddyfile", projectName)); err != nil {
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Failed to remove vhost configuration: %v\n", err)
	}

	// Reload Caddy to apply configuration changes if it's running
	if m.docker.ContainerExists(config.ProxyContainer()) && m.docker.IsContainerRunning(config.ProxyContainer()) {
		if err := m.reloadCaddy(); err != nil {
			fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Failed to reload Caddy: %v\n", err)
		}
	}

	return nil
}

// updateVhostToHTTP updates a project's vhost configuration to use HTTP instead of HTTPS
func (m *Manager) updateVhostToHTTP(projectName string) error {
	// Keep an `ingot stop`: removing the certificate shouldn't make a visit
	// start the project again.
	current, err := m.docker.ReadFileFromVolume(config.VhostsVolume(), projectName+".caddyfile")
	stopped := err == nil && strings.Contains(current, stoppedImport+projectName)

	up, err := m.ProjectUpstream(projectName)
	if err != nil {
		return err
	}

	// Write HTTP vhost configuration to volume
	if err := m.docker.WriteFileToVolume(config.VhostsVolume(), projectName+".caddyfile", []byte(httpVhost(projectName, up, stopped))); err != nil {
		return fmt.Errorf("failed to write HTTP vhost configuration: %w", err)
	}

	// Reload Caddy to apply configuration changes if it's running
	if m.docker.ContainerExists(config.ProxyContainer()) && m.docker.IsContainerRunning(config.ProxyContainer()) {
		if err := m.reloadCaddy(); err != nil {
			fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Failed to reload Caddy: %v\n", err)
		}
	}

	return nil
}

// GenerateCertificate generates a certificate for a domain
func (m *Manager) GenerateCertificate(domain string) error {
	// Through the client, so a namespaced certs volume it creates gets
	// the namespace label, and tests reach the fake docker.
	if _, err := m.docker.RunWithOutput("run", "--rm",
		"-e", "DOMAIN="+domain,
		"-v", config.CertsVolume()+":/certificates",
		config.OpensslImage); err != nil {
		return fmt.Errorf("certificate generation failed: %w", err)
	}

	if err := m.fixCertPermissions(domain); err != nil {
		return fmt.Errorf("failed to fix certificate permissions: %w", err)
	}

	return nil
}

// fixCertPermissions makes domain.key group-readable by group 0 (root),
// matching the group Caddy's non-root "appuser" runs as (see docker-caddy's
// Dockerfile: USER ${APP_UID}:0). The openssl image runs as root and writes
// the key 0600 root:root, which Caddy's container otherwise can't read at
// all when loading the tls directive.
func (m *Manager) fixCertPermissions(domain string) error {
	return m.docker.Run("run", "--rm",
		"-v", config.CertsVolume()+":/certificates",
		"alpine:latest",
		"sh", "-c", fmt.Sprintf("chgrp 0 /certificates/%s.key && chmod 640 /certificates/%s.key", domain, domain),
	)
}

// InstallCertificate installs the CA certificate to the system
func (m *Manager) InstallCertificate() error {
	if err := config.RefuseHostChange("cert install"); err != nil {
		return err
	}
	// Create temporary file for CA certificate
	tmpFile, err := os.CreateTemp("", "ingot-ca-*.pem")
	if err != nil {
		return fmt.Errorf("failed to create temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	tmpFile.Close()
	defer os.Remove(tmpPath) // Clean up temp file

	// Copy CA certificate from Docker volume to temp file
	if err := m.copyCAToTempFile(tmpPath); err != nil {
		return fmt.Errorf("failed to copy CA certificate: %w", err)
	}

	fmt.Println(utils.Colorize("[AUTH]", utils.ColorBlue) + " Installing CA certificate to system...")

	switch runtime.GOOS {
	case "darwin":
		if err := m.installCertMacOS(tmpPath); err != nil {
			return err
		}
	case "linux":
		if err := m.installCertLinux(tmpPath); err != nil {
			return err
		}
	case "windows":
		if err := m.installCertWindows(tmpPath); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unsupported operating system: %s", runtime.GOOS)
	}

	fmt.Println(utils.Colorize("[SUCCESS]", utils.ColorGreen) + " Certificate installed successfully")
	fmt.Println(utils.Colorize("[RESTARTING]", utils.ColorCyan) + " Please restart your browser for the changes to take effect")
	return nil
}

// VerifyCertificate checks if the CA certificate is installed
func (m *Manager) VerifyCertificate() error {
	installed := m.IsCertificateInstalled()

	if installed {
		fmt.Println(utils.Colorize("[SUCCESS]", utils.ColorGreen) + " CA certificate is installed in the system")
	} else {
		fmt.Println(utils.Colorize("[ERROR]", utils.ColorRed) + " CA certificate is not installed")
		fmt.Println("Run 'ingot cert install' to install it")
	}

	// System trust (checked above) doesn't imply Chrome/Firefox trust it too
	// on Linux - they read their own NSS databases instead, which some
	// distros never populate from the system store (see
	// installCertIntoNSSDatabases). Report it separately so that gap is
	// visible here instead of only as an unexplained browser warning.
	if runtime.GOOS == "linux" {
		if m.isCertificateInstalledInChromeNSSDB() {
			fmt.Println(utils.Colorize("[SUCCESS]", utils.ColorGreen) + " CA certificate is trusted by Chrome/Chromium (NSS)")
		} else {
			fmt.Println(utils.Colorize("[ERROR]", utils.ColorRed) + " CA certificate is not trusted by Chrome/Chromium (NSS) - it may still show as untrusted in the browser even though the system trusts it")
			fmt.Println("Run 'ingot cert install' to fix it")
		}
	}

	// Check if CA certificate exists in Docker volume
	if m.caExistsInVolume() {
		fmt.Println(utils.Colorize("[SUCCESS]", utils.ColorGreen) + " CA certificate exists in Docker volume")
	} else {
		fmt.Println(utils.Colorize("[ERROR]", utils.ColorRed) + " CA certificate not found in Docker volume")
		fmt.Println("Run 'ingot global start' to generate it")
	}

	return nil
}

// DebugCertificate provides detailed certificate debugging information
func (m *Manager) DebugCertificate() error {
	fmt.Println("🔍 Certificate Debug Information")
	fmt.Println(strings.Repeat("-", 50))

	// Check CA certificate in Docker volume
	fmt.Println("CA Certificate:")
	if m.caExistsInVolume() {
		fmt.Println("  [SUCCESS] Exists in Docker volume")
	} else {
		fmt.Println("  [ERROR] Not found in Docker volume")
	}

	// Check system installation
	fmt.Printf("\nSystem Installation: ")
	if m.IsCertificateInstalled() {
		fmt.Println(utils.Colorize("[SUCCESS]", utils.ColorGreen) + " Installed")
		m.showSystemCertificateInfo()
	} else {
		fmt.Println(utils.Colorize("[ERROR]", utils.ColorRed) + " Not installed")
	}

	// Check Docker volume
	fmt.Println("\nDocker Volume:")
	if m.caExistsInVolume() {
		fmt.Println("  [SUCCESS] CA exists in volume")
	} else {
		fmt.Println("  [ERROR] CA not found in volume")
	}

	// Check Caddy container
	fmt.Println("\nCaddy Container:")
	if m.docker.IsContainerRunning(config.ProxyContainer()) {
		fmt.Println("  [SUCCESS] Running")

		// List certificates in Caddy
		output, err := m.docker.RunWithOutput("exec", config.ProxyContainer(), "ls", "-la", "/etc/caddy/ssl/")
		if err == nil {
			fmt.Println("  Certificates:")
			lines := strings.Split(output, "\n")
			for _, line := range lines {
				if strings.Contains(line, ".crt") || strings.Contains(line, ".key") {
					fmt.Printf("    %s\n", line)
				}
			}
		}
	} else {
		fmt.Println("  [ERROR] Not running")
	}

	return nil
}

// CAExists reports whether the CA certificate has already been generated
// (i.e. SetupSSL has completed at least once). Used to tell a fully-finished
// installation apart from one that stopped partway through.
func (m *Manager) CAExists() bool {
	return m.caExistsInVolume()
}

// Private helper methods

// caExistsInVolume checks if CA certificate exists in volume
func (m *Manager) caExistsInVolume() bool {
	err := m.docker.Run("run", "--rm",
		"-v", config.CertsVolume()+":/certificates",
		"alpine:latest",
		"test", "-f", "/certificates/"+CACertFile,
	)
	return err == nil
}

// certificateExists checks if a domain certificate exists in volume
func (m *Manager) certificateExists(domain string) bool {
	// Check for both certificate and key
	certCheck := m.docker.Run("run", "--rm",
		"-v", config.CertsVolume()+":/certificates",
		"alpine:latest",
		"test", "-f", fmt.Sprintf("/certificates/%s.crt", domain),
	)

	keyCheck := m.docker.Run("run", "--rm",
		"-v", config.CertsVolume()+":/certificates",
		"alpine:latest",
		"test", "-f", fmt.Sprintf("/certificates/%s.key", domain),
	)

	return certCheck == nil && keyCheck == nil
}

func (m *Manager) generateCA() error {
	return m.docker.Run("run", "--rm",
		"-v", config.CertsVolume()+":/certificates",
		config.OpensslImage,
	)
}

// copyCAToTempFile copies the CA certificate from Docker volume to a temporary file
func (m *Manager) copyCAToTempFile(tmpPath string) error {
	// Copy CA from volume to temporary file
	return m.docker.Run("run", "--rm",
		"-v", config.CertsVolume()+":/source",
		"-v", filepath.Dir(tmpPath)+":/dest",
		"alpine:latest",
		"cp", "/source/"+CACertFile, "/dest/"+filepath.Base(tmpPath),
	)
}

// createCaddyVhost writes the per-project Caddy site block for domain, using
// an explicit tls directive pointing at the self-signed cert this manager
// already generates via the openssl image. .test domains are IANA-reserved
// (RFC 2606) and never publicly resolvable, so Caddy's automatic HTTPS/ACME
// has no way to obtain a certificate for them - unlike production, which
// relies on Let's Encrypt against real hostnames. Caddy resolves the target
// container by name on the shared Docker network natively, and reverse_proxy
// handles WebSocket upgrade automatically, so neither needs the manual
// resolver/upgrade-header wiring the old nginx vhost required.
func (m *Manager) createCaddyVhost(projectName, domain string, stopped bool) error {
	up, err := m.ProjectUpstream(projectName)
	if err != nil {
		return err
	}
	vhostConfig := caddyVhost(projectName, domain, up, stopped)

	// Write directly to the ingot_vhosts volume rather than docker exec-ing into
	// the Caddy container, so vhosts can be written/repaired even when Caddy isn't
	// currently running (e.g. it's down because a stale vhost is crash-looping it).
	// The volume is mounted at /etc/caddy in the Caddy container (see
	// services.Manager.generateComposeConfig), alongside the base Caddyfile that
	// imports every *.caddyfile written here.
	return m.docker.WriteFileToVolume(config.VhostsVolume(), projectName+".caddyfile", []byte(vhostConfig))
}

// Upstream is what a vhost needs to know about the project it proxies to.
type Upstream struct {
	// Port the project's server listens on in its container.
	Port string
	// App is set for a project that runs from its own image
	// (project.RuntimeApp). Its vhosts don't swap an empty 500 for Ingot's
	// page, which talks about PHP: an app's API can send one on purpose.
	App bool
	// Linked is set for an app running on the host (`ingot link`; see Link).
	// Ingot doesn't run it, so its vhosts can't wake it.
	Linked bool
	// Dial is the reverse_proxy target. Empty means the project's
	// container, <Container>:<Port>.
	Dial string
	// Container is the project container's name. Empty means the current
	// name, ingot_project_<project>; a container not yet renamed from
	// ingot_php_<project> keeps its old name until `global refresh`.
	Container string
}

// Target is the reverse_proxy upstream for the project.
func (u Upstream) Target(project string) string {
	if u.Dial != "" {
		return u.Dial
	}
	return u.ContainerName(project) + ":" + u.Port
}

// ContainerName is the name of the project's container.
func (u Upstream) ContainerName(project string) string {
	if u.Container != "" {
		return u.Container
	}
	return idle.ContainerName(project)
}

// ShowsEmpty500Page reports whether the project's vhosts swap an empty 500
// for Ingot's page, which is written for PHP apps Ingot runs.
func (u Upstream) ShowsEmpty500Page() bool {
	return !u.App && !u.Linked
}

// ProjectUpstream reads a project's Upstream from the labels
// createContainer writes. A project without a port label (PHP, Laravel for
// Rust, or one created before ports existed) listens on 80. A name with no
// container is a linked app if it has a link vhost, and otherwise gets 80
// too, since its vhost has nothing to reach anyway. Any other failure to
// read the container is an error: guessing 80 would silently break an app
// on another port.
func (m *Manager) ProjectUpstream(projectName string) (Upstream, error) {
	var info *docker.ContainerInfo
	var err error
	var container string
	for _, container = range idle.ContainerNames(projectName) {
		if info, err = m.docker.InspectContainer(container); err != docker.ErrContainerNotFound {
			break
		}
	}
	if err == docker.ErrContainerNotFound {
		link, err := m.ReadLink(projectName)
		if err != nil {
			return Upstream{}, err
		}
		if link != nil {
			return link.Upstream(), nil
		}
		return Upstream{Port: "80"}, nil
	}
	if err != nil {
		return Upstream{}, fmt.Errorf("failed to read the project's port: %w", err)
	}
	up := Upstream{Port: info.Labels[idle.PortLabel], App: info.Labels[idle.RuntimeLabel] == "app"}
	if container != idle.ContainerName(projectName) {
		up.Container = container
	}
	if up.Port == "" {
		up.Port = "80"
	}
	return up, nil
}

// Empty500Block is the end of a project's reverse_proxy block in project
// and share vhosts: the Empty500Import line, or nothing for an app.
func Empty500Block(projectName string, app bool) string {
	if app {
		return ""
	}
	return "\n\n        " + Empty500Import + projectName
}

// caddyVhost renders the site block createCaddyVhost writes.
func caddyVhost(projectName, domain string, up Upstream, stopped bool) string {
	ending := wakeImport
	if stopped {
		ending = stoppedImport
	}

	return fmt.Sprintf(`%s {
    tls /etc/caddy/ssl/%s.crt /etc/caddy/ssl/%s.key

    reverse_proxy %s {
        header_up Host {host}
        header_up X-Real-IP {remote}
        header_up X-Forwarded-For {remote}
        header_up X-Forwarded-Proto {scheme}%s
    }

    `+ending+`%s
}
`, domain, domain, domain, up.ContainerName(projectName)+":"+up.Port, Empty500Block(projectName, up.App), projectName)
}

// httpVhost renders the HTTP-only site block updateVhostToHTTP writes: no tls
// directive, so Caddy serves it in plaintext instead of attempting automatic
// HTTPS (which can't work for .test domains anyway; see createCaddyVhost).
func httpVhost(projectName string, up Upstream, stopped bool) string {
	ending := wakeImport
	if stopped {
		ending = stoppedImport
	}

	return fmt.Sprintf(`http://%s.test {
    reverse_proxy %s {
        header_up Host {host}
        header_up X-Real-IP {remote}
        header_up X-Forwarded-For {remote}
        header_up X-Forwarded-Proto {scheme}%s
    }
    `+ending+`%s
}
`, projectName, up.ContainerName(projectName)+":"+up.Port, Empty500Block(projectName, up.App), projectName)
}

// Each project vhost ends with exactly one of these lines; see the
// ingot_wake and ingot_stopped snippets in services.baseCaddyfile.
const (
	wakeImport    = "import ingot_wake "
	stoppedImport = "import ingot_stopped "
)

// Empty500Import goes inside a project's reverse_proxy block, in project and
// share vhosts alike: it swaps an empty 500 from the app for a page that
// points at the logs (the ingot_empty_500 snippet in services.baseCaddyfile).
// App projects leave it out; see Upstream.App.
const Empty500Import = "import ingot_empty_500 "

// SetProjectStopped switches a project's vhost between waking it on a visit
// (asleep) and answering that it's stopped (stopped with `ingot stop`). The
// vhost is the record of which: like a share, it's routing state that lives
// where Caddy reads it, with no label or file of its own. A project without
// a vhost, or with one from before scale to zero, is left alone.
func (m *Manager) SetProjectStopped(projectName string, stopped bool) error {
	file := projectName + ".caddyfile"
	content, err := m.docker.ReadFileFromVolume(config.VhostsVolume(), file)
	if err == docker.ErrFileNotFound {
		return nil
	}
	if err != nil {
		return err
	}

	updated, changed := swapVhostEnding(content, projectName, stopped)
	if !changed {
		return nil
	}
	if err := m.docker.WriteFileToVolume(config.VhostsVolume(), file, []byte(updated)); err != nil {
		return err
	}
	if m.docker.IsContainerRunning(config.ProxyContainer()) {
		if err := m.reloadCaddy(); err != nil {
			// Caddy keeps its old config, but the file it would load on
			// its next start is the one it just rejected: put it back.
			m.docker.WriteFileToVolume(config.VhostsVolume(), file, []byte(content+"\n"))
			return fmt.Errorf("Caddy rejected the change: %w", err)
		}
	}
	return nil
}

// RetargetPort points the project's vhost, HTTPS or HTTP-only, at the port
// its server now listens on (`ingot port`), keeping everything else in it,
// including an `ingot stop`. A project without a vhost is left alone.
func (m *Manager) RetargetPort(projectName, port string) error {
	file := projectName + ".caddyfile"
	content, err := m.docker.ReadFileFromVolume(config.VhostsVolume(), file)
	if err == docker.ErrFileNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	updated := RetargetUpstream(content, projectName, port)
	if updated == content {
		return nil
	}
	if err := m.docker.WriteFileToVolume(config.VhostsVolume(), file, []byte(updated)); err != nil {
		return err
	}
	if m.docker.IsContainerRunning(config.ProxyContainer()) {
		if err := m.reloadCaddy(); err != nil {
			if restoreErr := m.docker.WriteFileToVolume(config.VhostsVolume(), file, []byte(content)); restoreErr != nil {
				return fmt.Errorf("Caddy rejected the change (%v), and restoring the old vhost failed: %w", err, restoreErr)
			}
			return fmt.Errorf("Caddy rejected the change: %w", err)
		}
	}
	return nil
}

// VhostRepointer returns a function that points a project's vhosts at
// its container's new name (project.Manager.RenameOldContainers): its own
// vhost and its share vhost, the files named <project>.*. The vhosts are
// listed once, here. The caller reloads Caddy.
func (m *Manager) VhostRepointer() (func(project string) error, error) {
	files, err := m.docker.ListVolumeFiles(config.VhostsVolume(), "*.caddyfile")
	if err != nil {
		return nil, fmt.Errorf("failed to list the vhosts: %w", err)
	}
	// All of a project's vhosts change, or none: on a failure the ones
	// already written are put back, so they still match the old name the
	// caller renames the container back to.
	return func(project string) error {
		written := map[string]string{} // file -> original content
		// undo returns err, with any vhost it couldn't put back.
		undo := func(err error) error {
			for file, original := range written {
				if werr := m.docker.WriteFileToVolume(config.VhostsVolume(), file, []byte(original)); werr != nil {
					err = fmt.Errorf("%w; and %s couldn't be put back, so it may name the new container: %v", err, file, werr)
				}
			}
			return err
		}
		for _, file := range files {
			if !strings.HasPrefix(file, project+".") {
				continue
			}
			content, err := m.docker.ReadFileFromVolume(config.VhostsVolume(), file)
			if err != nil {
				return undo(fmt.Errorf("failed to read %s: %w", file, err))
			}
			if updated := RepointUpstream(content, project); updated != content {
				// Recorded first: a failed write may leave the file cut short.
				written[file] = content
				if err := m.docker.WriteFileToVolume(config.VhostsVolume(), file, []byte(updated)); err != nil {
					return undo(fmt.Errorf("failed to write %s: %w", file, err))
				}
			}
		}
		return nil
	}, nil
}

// RepointUpstream changes a vhost's reverse_proxy upstream from the
// project's old container name to its new one. The ":" after the name
// means another project whose name starts with this one's can't match.
func RepointUpstream(vhost, projectName string) string {
	return strings.ReplaceAll(vhost,
		"reverse_proxy "+idle.LegacyContainerName(projectName)+":",
		"reverse_proxy "+idle.ContainerName(projectName)+":")
}

// RetargetUpstream rewrites the port of a project's reverse_proxy upstream
// in a project or share vhost. The ":" right after the name means another
// project whose name starts with this one's can't match.
func RetargetUpstream(vhost, projectName, port string) string {
	re := regexp.MustCompile(`(reverse_proxy (?:` + idle.ContainerPrefix() + `|` + idle.LegacyContainerPrefix() + `)` + regexp.QuoteMeta(projectName) + `):\d+(\s)`)
	return re.ReplaceAllString(vhost, "${1}:"+port+"${2}")
}

// swapVhostEnding switches a vhost's final import between ingot_wake and
// ingot_stopped. It matches the whole line, so a vhost that merely mentions
// another project whose name starts with this one's can't be changed.
func swapVhostEnding(content, projectName string, stopped bool) (string, bool) {
	from, to := wakeImport+projectName, stoppedImport+projectName
	if !stopped {
		from, to = to, from
	}
	lines := strings.Split(strings.TrimRight(content, "\n"), "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) == from {
			lines[i] = strings.Replace(line, from, to, 1)
			return strings.Join(lines, "\n") + "\n", true
		}
	}
	return content, false
}

// StoppedProjects returns the projects stopped with `ingot stop`, read from
// every vhost with one throwaway container.
func (m *Manager) StoppedProjects() (map[string]bool, error) {
	output, err := m.docker.RunWithOutput("run", "--rm", "-v", config.VhostsVolume()+":/vhosts:ro", "alpine:latest",
		"sh", "-c", "cd /vhosts && grep -l '"+strings.TrimSpace(stoppedImport)+"' *.caddyfile 2>/dev/null; true")
	if err != nil {
		return nil, err
	}
	stopped := make(map[string]bool)
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasSuffix(line, ".caddyfile") && !strings.HasSuffix(line, ".share.caddyfile") {
			stopped[strings.TrimSuffix(line, ".caddyfile")] = true
		}
	}
	return stopped, nil
}

// HTTPOnlyProjects returns the projects served over plain HTTP since `ingot
// cert remove`, read from every vhost with one throwaway container. Links
// aren't in it: each records its own (Link.HTTPS).
func (m *Manager) HTTPOnlyProjects() (map[string]bool, error) {
	output, err := m.docker.RunWithOutput("run", "--rm", "-v", config.VhostsVolume()+":/vhosts:ro", "alpine:latest",
		"sh", "-c", `cd /vhosts && for f in *.caddyfile; do [ -f "$f" ] && printf '%s\t%s\n' "$f" "$(head -n 1 "$f")"; done; true`)
	if err != nil {
		return nil, fmt.Errorf("failed to read which projects are served over HTTP: %w", err)
	}
	return parseHTTPOnly(output), nil
}

// parseHTTPOnly reads HTTPOnlyProjects' "<file>\t<first line>" output.
// Other lines (docker's own pull messages) are skipped. A share's vhost is
// always http://, as its tunnel speaks HTTP to Caddy, and isn't the
// project's own.
func parseHTTPOnly(output string) map[string]bool {
	httpOnly := make(map[string]bool)
	for _, line := range strings.Split(output, "\n") {
		file, first, ok := strings.Cut(line, "\t")
		if !ok || !strings.HasSuffix(file, ".caddyfile") || strings.HasSuffix(file, ".share.caddyfile") || strings.HasSuffix(file, LinkVhostSuffix) {
			continue
		}
		if IsHTTPOnlyVhost(first) {
			httpOnly[strings.TrimSuffix(file, ".caddyfile")] = true
		}
	}
	return httpOnly
}

// IsHTTPOnlyVhost reports whether a project's vhost (or its first line) is
// the plain HTTP one (httpVhost).
func IsHTTPOnlyVhost(vhost string) bool {
	return strings.HasPrefix(vhost, "http://")
}

// reloadCaddy uses --force because Caddy skips a reload whose config text
// is unchanged, and a reissued certificate keeps the same file paths: without
// it Caddy would go on serving the old certificate from memory.
func (m *Manager) reloadCaddy() error {
	return m.docker.Run("exec", config.ProxyContainer(), "caddy", "reload", "--force", "--config", "/etc/caddy/Caddyfile")
}

func (m *Manager) installCertMacOS(caPath string) error {
	// Remove old certificate if exists
	exec.Command("sudo", "security", "delete-certificate", "-c", CAName, "/Library/Keychains/System.keychain").Run()

	// Add new certificate
	cmd := exec.Command("sudo", "security", "add-trusted-cert",
		"-d",              // Add to admin trust store
		"-r", "trustRoot", // Trust root certificate
		"-p", "ssl", // Trust for SSL
		"-p", "basic", // Trust for basic X.509
		"-k", "/Library/Keychains/System.keychain",
		caPath,
	)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("failed to install certificate: %w", err)
	}

	return nil
}

// installCertLinux trusts the CA two separate ways: the system-wide anchor
// store (openssl/curl/GnuTLS-based tools honor this) and, directly, any NSS
// certificate databases on the machine. These are NOT the same trust store:
// Chrome/Chromium and Firefox on Linux verify server certificates against
// NSS's own databases (~/.pki/nssdb for Chrome, a profile's cert9.db for
// Firefox), not the system anchor store. Some distros (Fedora/RHEL via
// update-ca-trust) run an extraction hook that propagates the system store
// into NSS automatically; Arch's ca-certificates-utils does not - trust
// anchor succeeds there and every openssl-based tool trusts the result, but
// Chrome still shows it as untrusted. mkcert works around exactly this by
// importing into NSS directly instead of relying on the system store, so we
// do the same rather than assume the two are in sync.
func (m *Manager) installCertLinux(caPath string) error {
	fmt.Println("Installing certificate on Linux...")
	fmt.Println(caPath)

	// Check if 'trust' is available
	_, err := exec.LookPath("trust")
	if err == nil {
		if err := exec.Command("sudo", "trust", "anchor", caPath).Run(); err != nil {
			return err
		}
	} else {
		// Copy to system certificate store
		destPath := linuxCAFile

		cmd := exec.Command("sudo", "cp", caPath, destPath)
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("failed to copy certificate: %w", err)
		}

		// Update certificate store
		cmd = exec.Command("sudo", "update-ca-certificates")
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr

		if err := cmd.Run(); err != nil {
			return fmt.Errorf("failed to update certificates: %w", err)
		}
	}

	m.installCertIntoNSSDatabases(caPath)

	return nil
}

// installCertIntoNSSDatabases imports the CA into Chrome's default NSS
// database and every Firefox profile that has one, so those browsers trust
// it independently of the system-wide anchor store. Best-effort: this runs
// after the system store install already succeeded, so a missing certutil
// or an individual import failure is reported but doesn't fail
// InstallCertificate - the CA is still correctly trusted by non-NSS tools.
func (m *Manager) installCertIntoNSSDatabases(caPath string) {
	certutilPath, err := exec.LookPath("certutil")
	if err != nil {
		fmt.Println(utils.Colorize("[WARNING]", utils.ColorYellow) + " certutil not found (part of the 'nss' package) - skipping Chrome/Firefox certificate trust store. Those browsers may still show this certificate as untrusted even though it's trusted system-wide.")
		return
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return
	}

	chromeDB := filepath.Join(home, ".pki", "nssdb")
	if _, err := os.Stat(filepath.Join(chromeDB, "cert9.db")); os.IsNotExist(err) {
		// Doesn't exist until Chrome first runs, or until we create it here
		// (mkcert does the same for the same reason).
		if err := os.MkdirAll(chromeDB, 0700); err == nil {
			exec.Command(certutilPath, "-d", "sql:"+chromeDB, "-N", "--empty-password").Run()
		}
	}

	for _, dir := range append([]string{chromeDB}, firefoxProfileDirs(home)...) {
		if _, err := os.Stat(filepath.Join(dir, "cert9.db")); err != nil {
			continue
		}

		cmd := exec.Command(certutilPath, "-d", "sql:"+dir, "-A",
			"-t", "C,,",
			"-n", CAName,
			"-i", caPath)
		if output, err := cmd.CombinedOutput(); err != nil {
			fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: failed to trust certificate in %s: %v\n%s\n", dir, err, output)
		}
	}
}

// firefoxProfileDirs returns every Firefox profile directory under
// ~/.mozilla/firefox that has its own NSS certificate database.
func firefoxProfileDirs(home string) []string {
	base := filepath.Join(home, ".mozilla", "firefox")
	entries, err := os.ReadDir(base)
	if err != nil {
		return nil
	}

	var dirs []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		profileDir := filepath.Join(base, e.Name())
		if _, err := os.Stat(filepath.Join(profileDir, "cert9.db")); err == nil {
			dirs = append(dirs, profileDir)
		}
	}
	return dirs
}

func (m *Manager) installCertWindows(caPath string) error {
	// Use PowerShell to import certificate
	script := fmt.Sprintf(`Import-Certificate -FilePath "%s" -CertStoreLocation "Cert:\LocalMachine\Root"`, caPath)

	cmd := exec.Command("powershell", "-Command", script)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("failed to install certificate: %w", err)
	}

	return nil
}

// IsCertificateInstalled reports whether the CA certificate is trusted on
// this host - distinct from CAExists, which only checks that the CA file
// has been generated into the ingot_certs volume. A CA can exist without
// being trusted (e.g. the user declined the install prompt, or a prior
// `ingot install` was interrupted between generating it and trusting it),
// in which case every certificate it signs still shows as untrusted in the
// browser even though every other setup step succeeded.
func (m *Manager) IsCertificateInstalled() bool {
	switch runtime.GOOS {
	case "darwin":
		cmd := exec.Command("security", "find-certificate", "-c", CAName, "/Library/Keychains/System.keychain")
		return cmd.Run() == nil
	case "linux":
		// installCertLinux uses `trust anchor` when available (Arch, Fedora,
		// and most modern distros) and only falls back to the Debian-style
		// update-ca-certificates file when it isn't - check whichever path
		// was actually used, or this reports "not installed" right after a
		// successful trust-anchor install.
		if _, err := exec.LookPath("trust"); err == nil {
			return m.isCertificateInstalledViaTrust()
		}
		return fileExists(linuxCAFile)
	case "windows":
		// A pipeline that matches nothing still exits 0, so set the exit
		// code from whether anything matched.
		cmd := exec.Command("powershell", "-NoProfile", "-Command",
			"if (Get-ChildItem -Path Cert:\\LocalMachine\\Root | Where-Object { $_.Subject -like '*CN="+CAName+"*' }) { exit 0 } else { exit 1 }")
		return cmd.Run() == nil
	default:
		return false
	}
}

// isCertificateInstalledViaTrust checks the p11-kit trust store for the CA
// anchor installCertLinux adds via `trust anchor` (no sudo needed to list,
// only to add/remove). p11-kit's own pretty-printer splits the cert's CN
// into space-separated words for display, so match with whitespace stripped
// rather than an exact substring.
func (m *Manager) isCertificateInstalledViaTrust() bool {
	output, err := exec.Command("trust", "list", "--filter=ca-anchors").CombinedOutput()
	if err != nil {
		return false
	}
	normalized := strings.ToLower(strings.Join(strings.Fields(string(output)), ""))
	return strings.Contains(normalized, strings.ToLower(strings.ReplaceAll(CAName, " ", "")))
}

// isCertificateInstalledInChromeNSSDB checks Chrome/Chromium's default NSS
// certificate database (~/.pki/nssdb) directly, since that - not the
// system-wide trust anchor store - is what Chrome on Linux actually
// consults. See installCertIntoNSSDatabases for why the two can disagree.
// ChromeNSSDBStatus reports whether Chrome/Chromium's per-user NSS database
// exists on this machine (Linux only; needs certutil to inspect) and, if so,
// whether the ingot CA is in it. Chrome on Linux trusts this database, not
// the system anchor store, so `cert verify` passing is not enough for it.
//
// Returns present=false when there is no database to check (non-Linux, or
// Chrome has never run for this user). checkable=false with present=true
// means the database exists but certutil (package nss) isn't installed to
// read it, so installed is unknown.
func (m *Manager) ChromeNSSDBStatus() (present bool, checkable bool, installed bool) {
	if runtime.GOOS != "linux" {
		return false, false, false
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return false, false, false
	}
	if info, err := os.Stat(filepath.Join(home, ".pki", "nssdb")); err != nil || !info.IsDir() {
		return false, false, false
	}
	if _, err := exec.LookPath("certutil"); err != nil {
		return true, false, false
	}
	return true, true, m.isCertificateInstalledInChromeNSSDB()
}

// CertificateExists reports whether a per-domain cert and key exist in the
// ingot_certs volume.
func (m *Manager) CertificateExists(domain string) bool {
	return m.certificateExists(domain)
}

func (m *Manager) isCertificateInstalledInChromeNSSDB() bool {
	certutilPath, err := exec.LookPath("certutil")
	if err != nil {
		return false
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	dir := filepath.Join(home, ".pki", "nssdb")
	cmd := exec.Command(certutilPath, "-L", "-d", "sql:"+dir, "-n", CAName)
	return cmd.Run() == nil
}

func (m *Manager) showSystemCertificateInfo() {
	switch runtime.GOOS {
	case "darwin":
		cmd := exec.Command("security", "find-certificate", "-c", CAName, "-p", "/Library/Keychains/System.keychain")
		if output, err := cmd.Output(); err == nil && len(output) > 0 {
			fmt.Println("  Location: System Keychain")
			fmt.Println("  Trust: SSL, Basic X.509")
		}
	case "linux":
		if _, err := exec.LookPath("trust"); err == nil && m.isCertificateInstalledViaTrust() {
			fmt.Println("  Location: p11-kit trust store (trust anchor)")
		} else if fileExists(linuxCAFile) {
			fmt.Println("  Location: /usr/local/share/ca-certificates/")
		}
	case "windows":
		fmt.Println("  Location: Local Machine\\Root Certificate Store")
	}
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
