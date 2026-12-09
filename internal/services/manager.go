package services

import (
	"errors"
	"fmt"
	"github.com/aliasproject/ingot/internal/utils"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aliasproject/ingot/internal/config"
	"github.com/aliasproject/ingot/internal/docker"
	"github.com/aliasproject/ingot/internal/idle"
	"github.com/aliasproject/ingot/internal/ssl"
)

// Manager handles global services operations
type Manager struct {
	docker *docker.Client
	config *config.Config
	ssl    *ssl.Manager
	mu     sync.RWMutex

	// dbMu guards dbLoaded: loadDatabases reads the databases from Docker
	// once per command.
	dbMu     sync.Mutex
	dbLoaded bool
}

// NewManager creates a new services manager. The SSL manager is needed
// because the reverse proxy's base Caddyfile loads the ingot CA for its
// catch-all site's on-demand certs, so the CA has to exist and be readable
// before Caddy can start.
func NewManager(dockerClient *docker.Client, sslManager *ssl.Manager) *Manager {
	return &Manager{
		docker: dockerClient,
		config: config.Get(),
		ssl:    sslManager,
	}
}

// Service represents a global service
type Service struct {
	Name      string
	Container string
	Image     string
	Status    string
	Ports     []string
	Health    string
}

// baseCaddyfile is the reverse proxy's root config. Per-project vhosts are
// imported from the ingot_vhosts volume; anything that doesn't match one of
// them falls through to the host-less catch-all sites, which serve the
// branded default page with a 404 instead of a bare TLS or connection error.
// Caddy always routes host-matched sites ahead of host-less ones, so the
// catch-all can't shadow a project.
//
// TLS for unknown hosts: a static cert can't cover them - browsers (and
// curl) reject a wildcard directly under a TLD like *.test - so the https://
// catch-all uses on-demand issuance from Caddy's internal CA, with that CA
// rooted at the same ingot CA that signs every project cert (the pki block;
// see ssl.Manager.PrepareCAForCaddy for the key permissions). Caddy mints an
// exact cert for whatever host was requested at handshake time, chained to
// a root the browser already trusts, so the 404 page loads with no warning.
// Project hosts never hit this path: their manually loaded certs match
// first. Caddy warns that on-demand has "no protections" (no ask endpoint);
// with an internal issuer on a loopback-only dev proxy there's nothing to
// abuse, so that's left as-is.
//
// The http:// catch-all redirects to HTTPS rather than serving the page:
// declaring an explicit :80 server stops Caddy from adding its own
// HTTP->HTTPS redirects for the manually-certified project vhosts, so this
// redirect covers both those and unknown hosts. An HTTP-only vhost
// (ssl.Manager.updateVhostToHTTP) is host-matched and still wins over it.
const baseCaddyfileTemplate = `{
	skip_install_trust
	pki {
		ca ingot {
			name "` + ssl.CAName + `"
			root {
				cert /etc/caddy/ssl/` + ssl.CACertFile + `
				key /etc/caddy/ssl/` + ssl.CAKeyFile + `
			}
		}
	}
}

# Project vhosts end with "import ingot_wake <project>". When the project's
# container is stopped, Caddy can't reach it and the request goes to
# ingot_idle instead, which starts the container and redirects the browser
# back to the same URL. Scoped to upstream failures so the app's own error
# pages, and a share's basic-auth 401, pass through untouched. Defined before
# the import below, since Caddy needs a snippet declared before it's used.
#
# The failed first hop has already consumed the request body, so the waker
# is always asked with a bodiless GET; forwarding a POST would fail on the
# closed body. The browser resends the original method and body itself,
# because the waker answers with a 307.
(ingot_wake) {
	handle_errors 502 503 504 {
		request_header -Content-Length
		request_header -Content-Type
		request_header -Transfer-Encoding
		reverse_proxy ` + idlePlaceholder + `:8080 {
			method GET
			header_up X-Ingot-Project {args[0]}
		}
	}
}

# "ingot stop" swaps a vhost's ingot_wake import for this one: a project
# stopped by hand stays down until "ingot start", rather than being started
# by the next visit (a polling tab would otherwise undo the stop at once).
(ingot_stopped) {
	handle_errors 502 503 504 {
		header Content-Type "text/plain; charset=utf-8"
		header Cache-Control no-store
		respond "{args[0]} is stopped. Run 'ingot start' in the project to start it again." 503
	}
}

# Imported inside each project's reverse_proxy block as
# "import ingot_empty_500 <project>". When PHP dies before writing any
# output (a fatal error on a missing vendor/autoload.php, say), the app
# answers 500 with an empty body and the browser shows only its own bare
# "HTTP ERROR 500", which looks the same as Ingot itself being broken. This
# serves a page that says the app errored and where to find the error.
# Only empty 500s: a 500 with a body (Laravel's or WordPress's error page)
# is the useful part and passes through untouched. Unrelated to ingot_wake,
# which handles 502-504 from failing to reach the container at all.
(ingot_empty_500) {
	@ingot_empty_500 {
		status 500
		header Content-Length 0
	}
	handle_response @ingot_empty_500 {
		vars ingot_project {args[0]}
		# file_server only answers GET and HEAD; a failed POST gets the page too.
		method GET
		root * /etc/caddy/errors
		rewrite * /empty_500.html
		header Content-Type "text/html; charset=utf-8"
		header Cache-Control no-store
		templates
		file_server {
			status 500
		}
	}
}

# A linked project's vhosts ("ingot link") end with
# "import ingot_linked <project> <port>". Ingot doesn't run a linked app, so
# when Caddy can't reach it there's nothing to wake: ingot_link_page serves
# a page saying the app isn't running instead. On a native Linux engine the
# app is reached through a relay container (link.RelayContainer), which
# always answers itself; it marks a failure to reach the app with
# "X-Ingot-Link: down", and ingot_link_down, imported inside the vhost's
# reverse_proxy block, serves the same page for that.
(ingot_link_page) {
	vars ingot_project {args[0]}
	vars ingot_port {args[1]}
	method GET
	root * /etc/caddy/errors
	rewrite * /app_down.html
	header Content-Type "text/html; charset=utf-8"
	header Cache-Control no-store
	templates
	file_server {
		status 502
	}
}

(ingot_linked) {
	handle_errors 502 503 504 {
		import ingot_link_page {args[0]} {args[1]}
	}
}

(ingot_link_down) {
	@ingot_link_down header X-Ingot-Link down
	handle_response @ingot_link_down {
		import ingot_link_page {args[0]} {args[1]}
	}
}

import /etc/caddy/*.caddyfile

https:// {
	tls {
		issuer internal {
			ca ingot
		}
		on_demand
	}
	root * /etc/caddy/default
	rewrite * /index.html
	file_server {
		status 404
	}
}

http:// {
	redir https://{host}{uri} 308
}
`

// CaddyImage is the reverse proxy's image, which link relays also run.
const CaddyImage = "ghcr.io/aliasproject/caddy:2.10-alpine"

// idlePlaceholder stands for the waker's container name in
// baseCaddyfileTemplate; it depends on INGOT_NAMESPACE.
const idlePlaceholder = "INGOT_IDLE_CONTAINER"

// baseCaddyfile is baseCaddyfileTemplate with this namespace's waker.
func baseCaddyfile(https string) string {
	s := strings.Replace(baseCaddyfileTemplate, idlePlaceholder, IdleContainer(), 1)
	// {host} has no port: off 443 (INGOT_HTTPS_PORT), the redirect must
	// name it, or it lands on whatever answers on 443.
	if https != "" && https != "443" {
		s = strings.Replace(s, "redir https://{host}{uri} 308", "redir https://{host}:"+https+"{uri} 308", 1)
	}
	return s
}

// GlobalServices returns the core global services' containers. ingot_idle
// isn't one of them: it's optional (see idle.go), so a missing image never
// takes down DNS, Caddy and every project with it.
func GlobalServices() []string {
	return []string{config.DNSContainer(), config.ProxyContainer(), config.MailContainer()}
}

// Start starts all global services
func (m *Manager) Start() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Get host IP for DNS configuration
	hostIP, err := GetHostIP()
	if err != nil {
		hostIP = "127.0.0.1"
	}

	// The base Caddyfile's catch-all site (see baseCaddyfile) issues certs
	// for unknown hosts from the ingot CA, which Caddy loads at startup - so
	// the CA has to exist and be readable before the container does. This
	// also creates the CA on a fresh install, so ordering against
	// ssl.SetupSSL doesn't matter.
	if err := m.ssl.PrepareCAForCaddy(); err != nil {
		return fmt.Errorf("failed to prepare CA for the reverse proxy: %w", err)
	}

	if err := m.WriteBaseConfig(); err != nil {
		return err
	}

	// The compose config must name every database, or compose leaves a
	// database container out of date (and a removed one gone).
	m.loadDatabases()
	// A mark left behind only stops a lost container being brought back,
	// so failing to clear one mustn't stop DNS, Caddy and Mailpit.
	if err := m.clearRemovedMarks(); err != nil {
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: %v\n", err)
	}

	// Generate compose configuration
	composeContent := m.generateComposeConfig(hostIP)

	// Start services using docker compose
	if err := m.docker.Compose(composeContent, "up", "-d"); err != nil {
		return fmt.Errorf("failed to start services: %w", err)
	}

	// Wait for services to be ready
	if err := m.waitForContainers(GlobalServices(), 30*time.Second); err != nil {
		return fmt.Errorf("services failed to start: %w", err)
	}

	// Caddy only reads /etc/caddy/Caddyfile at startup. If compose judged the
	// container unchanged and left it running (same image, same mounts), the
	// base Caddyfile just rewritten above is not yet live - e.g. right after
	// an ingot update that changed it - so reload explicitly. A no-op when
	// the container was freshly created or the config is unchanged.
	if err := m.ssl.ReloadCaddy(); err != nil {
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Failed to reload Caddy config: %v\n", err)
	}

	if err := m.startIdle(); err != nil {
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Scale to zero is unavailable, so idle projects won't be stopped or woken: %v\n", err)
	}

	return nil
}

// WriteBaseConfig writes the base Caddyfile, the default page and the empty
// 500 page into the vhosts volume. The published caddy image's own baked-in
// Caddyfile only serves a landing page and has no knowledge of per-project
// vhosts; mounting ingot_vhosts at /etc/caddy replaces that entirely, so this
// file must exist in the volume (even empty of any project) or Caddy has
// nothing to run.
// Rewritten on every start, by `global refresh` (which `ingot update` runs),
// and before `cert repair` rewrites vhosts, so it
// can't drift from what those vhosts expect (the ingot_wake and
// ingot_empty_500 snippets).
func (m *Manager) WriteBaseConfig() error {
	if err := m.docker.WriteFileToVolume(config.VhostsVolume(), "default/index.html", defaultPage); err != nil {
		return fmt.Errorf("failed to write default page: %w", err)
	}
	if err := m.docker.WriteFileToVolume(config.VhostsVolume(), "errors/empty_500.html", empty500Page); err != nil {
		return fmt.Errorf("failed to write the empty 500 page: %w", err)
	}
	if err := m.docker.WriteFileToVolume(config.VhostsVolume(), "errors/app_down.html", appDownPage); err != nil {
		return fmt.Errorf("failed to write the app-down page: %w", err)
	}
	if err := m.docker.WriteFileToVolume(config.VhostsVolume(), "Caddyfile", []byte(baseCaddyfile(m.config.Ports().HTTPS))); err != nil {
		return fmt.Errorf("failed to write base Caddyfile: %w", err)
	}
	return nil
}

// Refresh brings the files WriteBaseConfig writes up to this binary's
// version and has a running proxy load them, without restarting any
// service. They're copies in the ingot_vhosts volume, so replacing the
// binary (`ingot update`) leaves the old ones live until something rewrites
// them; the update runs this through the new binary. A running ingot_idle
// moves to this binary's image too, and a missing one is started while the
// proxy runs (refreshIdle). If that fails, Refresh warns and still succeeds:
// the proxy's files are refreshed, and a waker that was running keeps its
// old version. It reports false, and writes nothing, when global services
// were never set up.
func (m *Manager) Refresh() (bool, error) {
	proxy, err := m.docker.InspectContainer(config.ProxyContainer())
	if errors.Is(err, docker.ErrContainerNotFound) {
		return false, nil
	}
	if err != nil {
		// Docker unreachable, say: report it, don't claim there's no setup.
		return false, fmt.Errorf("failed to check the proxy container: %w", err)
	}
	if err := m.WriteBaseConfig(); err != nil {
		return false, err
	}
	// A stopped proxy reads the new files when it next starts.
	if proxy.State == "running" {
		if err := m.ssl.ReloadCaddy(); err != nil {
			return false, fmt.Errorf("failed to reload Caddy: %w", err)
		}
	}
	if moved, err := m.refreshIdle(proxy.State == "running"); err != nil {
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Couldn't start the idle waker at this version: %v. Run 'ingot global refresh' to try again.\n", err)
	} else if moved {
		fmt.Println(utils.Colorize("[INFO]", utils.ColorBlue) + " Idle waker now runs " + config.IdleImageRef())
	}
	return true, nil
}

// Stop stops every global-service container (core services and any database)
// without removing them. A database's container is where its settings are
// recorded (its ingot.database.* labels; see loadDatabases), so stopping by
// name, rather than a `compose down` that removes containers, keeps them for
// the next Start.
func (m *Manager) Stop() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	_, err := m.Pause()
	return err
}

// Restart stops all global services and brings them back up through the
// compose-based Start, which recreates any container whose definition
// changed (new image, new mounts, new labels) and starts the rest as-is.
// Anything else that was running and compose didn't start (a container
// Ingot no longer configures, say) is started back up by name afterwards.
func (m *Manager) Restart() error {
	m.mu.Lock()
	stopped, err := m.Pause()
	m.mu.Unlock()
	if err != nil {
		return err
	}

	// Wait a moment for clean shutdown
	time.Sleep(2 * time.Second)

	if err := m.Start(); err != nil {
		return err
	}

	for _, name := range stopped {
		if m.docker.IsContainerRunning(name) {
			continue
		}
		if err := m.docker.StartContainer(name); err != nil {
			fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Failed to start '%s': %v\n", name, err)
		}
	}

	return nil
}

// Status returns the status of all global services
func (m *Manager) Status() ([]*Service, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	services := make([]*Service, 0)

	// Check core services, plus the optional ingot_idle so a stopped or
	// crashed one shows up in status rather than silently disabling scale
	// to zero.
	for _, containerName := range append(GlobalServices(), IdleContainer()) {
		displayName := strings.TrimPrefix(containerName, config.Prefix())
		if displayName == "proxy" {
			displayName = "caddy"
		}
		service := &Service{
			Name:      displayName,
			Container: containerName,
			Status:    "not found",
		}

		info, err := m.docker.InspectContainer(containerName)
		if err == nil {
			service.Status = info.State
			service.Image = info.Image

			// Extract ports
			for _, port := range info.Ports {
				portStr := fmt.Sprintf("%s:%s", port.HostPort, port.ContainerPort)
				service.Ports = append(service.Ports, portStr)
			}

			// Check health
			if info.State == "running" {
				service.Health = "healthy"
			} else {
				service.Health = "unhealthy"
			}
		}

		services = append(services, service)
	}

	// Check database services
	m.loadDatabases()
	databases := m.config.GetDatabases()
	for _, name := range sortedDatabaseNames(databases) {
		displayName := name
		dbContainer := config.Name(name)
		service := &Service{
			Name:      displayName,
			Container: dbContainer,
			Status:    "not found",
		}

		info, err := m.docker.InspectContainer(dbContainer)
		if err == nil {
			service.Status = info.State
			service.Image = info.Image

			// Extract ports
			for _, port := range info.Ports {
				portStr := fmt.Sprintf("%s:%s", port.HostPort, port.ContainerPort)
				service.Ports = append(service.Ports, portStr)
			}

			if info.State == "running" {
				service.Health = "healthy"
			} else {
				service.Health = "unhealthy"
			}
		}

		services = append(services, service)
	}

	return services, nil
}

// IsRunning checks if all core global services are running
func (m *Manager) IsRunning() bool {
	for _, container := range GlobalServices() {
		if !m.docker.IsContainerRunning(container) {
			return false
		}
	}
	return true
}

// EnsureRunning ensures global services are running, starting them if needed
func (m *Manager) EnsureRunning() error {
	if !m.IsRunning() {
		return m.Start()
	}
	return nil
}

// waitForContainers waits for the given containers to be running
func (m *Manager) waitForContainers(containers []string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		allRunning := true
		for _, container := range containers {
			if !m.docker.IsContainerRunning(container) {
				allRunning = false
				break
			}
		}

		if allRunning {
			return nil
		}

		time.Sleep(1 * time.Second)
	}

	return fmt.Errorf("timeout waiting for services")
}

// ListManagedContainers enumerates every global-service container (dns,
// the reverse proxy, mail, and any database): GlobalServices members by
// exact name, everything else (databases) by the "ingot_" name prefix,
// excluding project containers ("ingot_project_*", and "ingot_php_*" from
// before the rename). Discovery is done by name
// rather than by label or in-process config because pause/resume run as
// separate CLI invocations that don't share config.Config.Databases with
// each other.
func (m *Manager) ListManagedContainers() ([]string, error) {
	names, err := m.docker.ListContainers("")
	if err != nil {
		return nil, fmt.Errorf("failed to list containers: %w", err)
	}

	// Global services all share the ingot_ prefix today; checking
	// GlobalServices membership as well keeps one that ever doesn't
	// tracked for pause/resume.
	globalServiceNames := map[string]bool{}
	for _, n := range GlobalServices() {
		globalServiceNames[n] = true
	}

	managed := make([]string, 0, len(names))
	for _, name := range names {
		if name == "" {
			continue
		}
		// Share tunnels (ingot_share, ingot_share_<project>) aren't global
		// services: restarting a quick tunnel gives it a new public URL, which
		// would leave its vhost pointing at a host nothing routes to. They're
		// ended by `ingot pause` and `ingot share stop` instead.
		if strings.HasPrefix(name, config.Name("share")) {
			continue
		}
		if globalServiceNames[name] || (config.Owns(name) && !strings.HasPrefix(name, idle.ContainerPrefix()) && !strings.HasPrefix(name, idle.LegacyContainerPrefix())) {
			managed = append(managed, name)
		}
	}

	return managed, nil
}

// ListRunningContainers returns the subset of ListManagedContainers that are
// currently running.
func (m *Manager) ListRunningContainers() ([]string, error) {
	managed, err := m.ListManagedContainers()
	if err != nil {
		return nil, err
	}

	running := make([]string, 0, len(managed))
	for _, name := range managed {
		if m.docker.IsContainerRunning(name) {
			running = append(running, name)
		}
	}

	return running, nil
}

// Pause stops (without removing) every currently-running global-service
// container. Unlike Stop, this does not go through docker compose down, so
// containers restart quickly via Resume without recreation or re-pulling images.
// It is best-effort: a failure to stop one container is logged as a warning and
// does not prevent stopping the rest. It returns the container names that were
// successfully stopped.
func (m *Manager) Pause() ([]string, error) {
	running, err := m.ListRunningContainers()
	if err != nil {
		return nil, err
	}

	stopped := make([]string, 0, len(running))
	for _, name := range running {
		if err := m.docker.StopContainer(name, 10); err != nil {
			fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Failed to stop '%s': %v\n", name, err)
			continue
		}
		stopped = append(stopped, name)
	}

	return stopped, nil
}

// Resume starts exactly the given global-service container names back up. This is
// the fast path (no recreation). If any named container no longer exists at all
// (e.g. removed out-of-band since pause), it falls back once to the full
// compose-based Start(), since StartContainer alone can't create a container that
// was never created.
func (m *Manager) Resume(containerNames []string) error {
	needsFullStart := false
	for _, name := range containerNames {
		if !m.docker.ContainerExists(name) {
			needsFullStart = true
			break
		}
	}

	if needsFullStart {
		return m.Start()
	}

	for _, name := range containerNames {
		if err := m.docker.StartContainer(name); err != nil {
			fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Failed to start '%s': %v\n", name, err)
			continue
		}
	}

	return m.waitForContainers(containerNames, 30*time.Second)
}

// generateComposeConfig generates docker-compose configuration
func (m *Manager) generateComposeConfig(hostIP string) string {
	databases := m.config.GetDatabases()

	// With INGOT_NAMESPACE set, every name below carries it and every
	// container, volume and network is labeled with it (nsLabels); the host
	// ports come from the config so a test run can sit beside a real setup.
	nsLabels := composeLabels(config.NamespaceLabels(), "    ")
	ports := m.config.Ports()

	compose := fmt.Sprintf(`name: `+config.ComposeProject()+`
services:
  dns:
    container_name: `+config.DNSContainer()+`
    image: ghcr.io/aliasproject/dns:latest
    restart: unless-stopped
    ports:
      - "`+ports.DNS+`:53/udp"
    networks:
      - internal
`+nsLabels+`    environment:
      - COMMANDS=--address=/test/%s --server=1.1.1.1 --server=8.8.8.8 --log-facility=- --interface=* --bind-dynamic
    dns:
      - 1.1.1.1
      - 8.8.8.8

  caddy:
    container_name: `+config.ProxyContainer()+`
    image: `+CaddyImage+`
    restart: unless-stopped
    volumes:
      - certs:/etc/caddy/ssl
      - vhosts:/etc/caddy
    ports:
      - "`+ports.HTTP+`:80"
      - "`+ports.HTTPS+`:443"
    networks:
      - internal
`+nsLabels+`    depends_on:
      - dns

  # Mailpit, not MailHog: MailHog only ships amd64 images, which can't
  # run on arm64 Linux hosts without QEMU. Same ports (1025 SMTP, 8025 UI).
  # Accept any SMTP credentials so apps configured with a username and
  # password for production mail don't get rejected locally. Published on
  # localhost only (ALI-1242): with any credentials accepted, anyone on the
  # same network could read every captured email or send into it. Projects
  # reach it over the internal network by name, not these ports.
  mail:
    container_name: `+config.MailContainer()+`
    image: axllent/mailpit:v1.32
    restart: on-failure
    environment:
      - MP_SMTP_AUTH_ACCEPT_ANY=1
      - MP_SMTP_AUTH_ALLOW_INSECURE=1
    ports:
      - "127.0.0.1:`+ports.MailSMTP+`:1025"
      - "127.0.0.1:`+ports.MailUI+`:8025"
    networks:
      - internal
`+nsLabels, hostIP)

	// Add databases. The labels are the only record of a database's
	// settings between commands (loadDatabases reads them back).
	for _, name := range sortedDatabaseNames(databases) {
		dbConfig := databases[name]
		labels := fmt.Sprintf(`    labels:
      %s: %s
      %s: %s
      %s: "%s"
      %s: "%s"
`, labelServiceType, serviceTypeDatabase, labelDatabaseType, dbConfig.Type,
			labelDatabaseVersion, dbConfig.Version, labelDatabasePort, dbConfig.Port)
		for key, value := range config.NamespaceLabels() {
			labels += fmt.Sprintf("      %s: %q\n", key, value)
		}
		if dbConfig.Type == "mysql" {
			compose += fmt.Sprintf(`
  %s:
    container_name: `+config.Prefix()+`%s
    image: mysql:%s
    restart: unless-stopped
    environment:
      - MYSQL_ROOT_PASSWORD=
      - MYSQL_ALLOW_EMPTY_PASSWORD=yes
    # Localhost only: the root password is empty (ALI-1242).
    ports:
      - "127.0.0.1:%s:3306"
    networks:
      - internal
    volumes:
      - %s-%s:/var/lib/mysql
%s`, name, name, dbConfig.Version, dbConfig.Port, name, dbConfig.Version, labels)
		} else if dbConfig.Type == "postgresql" {
			compose += fmt.Sprintf(`
  %s:
    container_name: `+config.Prefix()+`%s
    image: postgres:%s
    restart: unless-stopped
    environment:
      - POSTGRES_USER=ingot
      - POSTGRES_PASSWORD=ingot
      - POSTGRES_DB=ingot
    # Localhost only: the password is the well-known "ingot" (ALI-1242).
    ports:
      - "127.0.0.1:%s:5432"
    networks:
      - internal
    volumes:
      - %s-%s:/var/lib/postgresql/data
%s`, name, name, dbConfig.Version, dbConfig.Port, name, dbConfig.Version, labels)
		}
	}

	// Add volumes
	compose += `
volumes:
  certs:
    name: ` + config.CertsVolume() + `
` + nsLabels + `  vhosts:
    name: ` + config.VhostsVolume() + strings.TrimSuffix("\n"+nsLabels, "\n")

	// Add volumes for each database
	for _, name := range sortedDatabaseNames(databases) {
		dbConfig := databases[name]
		compose += fmt.Sprintf(`
  %s-%s:
    name: %s`, name, dbConfig.Version, databaseVolumeName(name, dbConfig.Version)) + strings.TrimSuffix("\n"+nsLabels, "\n")
	}

	// Add networks
	compose += `

networks:
  internal:
    driver: bridge
` + nsLabels

	return compose
}

// composeLabels renders labels as a compose "labels:" block indented by
// indent, or "" when there are none, so un-namespaced compose output stays
// as it was.
func composeLabels(labels map[string]string, indent string) string {
	if len(labels) == 0 {
		return ""
	}
	keys := make([]string, 0, len(labels))
	for key := range labels {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := indent + "labels:\n"
	for _, key := range keys {
		out += fmt.Sprintf("%s  %s: %q\n", indent, key, labels[key])
	}
	return out
}

// AddDatabase adds a database service
func (m *Manager) AddDatabase(name, dbType, version string) error {
	m.loadDatabases()
	m.mu.Lock()

	// Validate database type
	if dbType != "mysql" && dbType != "postgresql" {
		m.mu.Unlock()
		return fmt.Errorf("invalid database type: %s", dbType)
	}

	// Check if database type already exists (since name is now the database type)
	databases := m.config.GetDatabases()
	if existing, exists := databases[name]; exists {
		m.mu.Unlock()
		return fmt.Errorf("%s is already configured (version %s, data in %s). Run 'ingot database remove' first to use another version", dbType, existing.Version, databaseVolumeName(name, existing.Version))
	}

	// Find an available port
	port := m.findAvailablePort(dbType, databases)

	// Save configuration
	if err := m.config.AddDatabase(name, dbType, version, port); err != nil {
		m.mu.Unlock()
		return fmt.Errorf("failed to save database config: %w", err)
	}

	// Create volume
	volumeName := databaseVolumeName(name, version)
	if err := m.docker.CreateVolume(volumeName); err != nil {
		m.mu.Unlock()
		return fmt.Errorf("failed to create volume: %w", err)
	}

	// Display name for output
	displayName := DatabaseDisplayName(dbType)

	fmt.Printf(utils.Colorize("[SUCCESS]", utils.ColorGreen)+" %s '%s' (version %s) configured on port %s\n", displayName, name, version, port)
	fmt.Println("Restarting global services to apply changes...")

	// Release mutex before calling Restart to avoid deadlock
	m.mu.Unlock()

	// Restart services to apply the new database configuration
	// The database will be added to the compose group
	return m.Restart()
}

// findAvailablePort finds an available port for the database
func (m *Manager) findAvailablePort(dbType string, databases map[string]config.DatabaseConfig) string {
	basePort := 3306
	if dbType == "postgresql" {
		basePort = 5432
	}
	// INGOT_DATABASE_PORT moves the first port, for a test run beside a
	// real setup whose databases hold the usual ones.
	if m.config.DatabasePort != "" {
		fmt.Sscanf(m.config.DatabasePort, "%d", &basePort)
	}

	usedPorts := make(map[int]bool)
	for _, db := range databases {
		var port int
		fmt.Sscanf(db.Port, "%d", &port)
		usedPorts[port] = true
	}

	// Find first available port starting from base
	for port := basePort; port < basePort+100; port++ {
		if !usedPorts[port] {
			return fmt.Sprintf("%d", port)
		}
	}

	// Fallback to a random high port
	return fmt.Sprintf("%d", basePort+100)
}

// RemoveDatabase removes a database's container and keeps its data: the
// volume stays, marked so the next Start doesn't bring the database back
// (loadDatabases). `ingot database add` with the same version uses the data
// again. It returns the volume that holds the data.
func (m *Manager) RemoveDatabase(name string) (string, error) {
	m.loadDatabases()
	m.mu.Lock()
	defer m.mu.Unlock()

	databases := m.config.GetDatabases()
	dbConfig, exists := databases[name]
	if !exists {
		return "", fmt.Errorf("database '%s' not found", name)
	}
	volume := databaseVolumeName(name, dbConfig.Version)

	// Mark first, so a command stopped between the two steps leaves the
	// database alone on the next start rather than bringing it back. Only
	// a volume that exists: writing to a missing one would create it.
	marked := false
	if m.docker.VolumeExists(volume) {
		if err := m.docker.WriteFileToVolume(volume, removedMarker, []byte("Removed by ingot database remove. ingot database add uses this data again.\n")); err != nil {
			return "", fmt.Errorf("failed to mark %s as removed: %w", volume, err)
		}
		marked = true
	}

	container := config.Name(name)
	if m.docker.ContainerExists(container) {
		// Stop first, so the database shuts down cleanly and the kept data
		// needs no crash recovery; rm -f alone kills it mid-write.
		err := m.docker.StopContainer(container, 30)
		if err == nil {
			err = m.docker.RemoveContainer(container, true)
		}
		if err != nil {
			// The database still runs, so don't leave it marked.
			if marked {
				m.docker.RemoveFileFromVolume(volume, removedMarker)
			}
			return "", fmt.Errorf("failed to remove %s: %w", container, err)
		}
	}

	if err := m.config.RemoveDatabase(name); err != nil {
		return "", fmt.Errorf("failed to update config: %w", err)
	}
	return volume, nil
}

// GetDatabases returns list of database services
func (m *Manager) GetDatabases() ([]*Service, error) {
	m.loadDatabases()
	services := make([]*Service, 0)
	databases := m.config.GetDatabases()

	for _, name := range sortedDatabaseNames(databases) {
		dbConfig := databases[name]
		container := config.Name(name)

		service := &Service{
			Name:      name,
			Container: container,
			Status:    "not found",
		}

		// Get actual container info
		info, err := m.docker.InspectContainer(container)
		if err == nil {
			service.Status = info.State
			service.Image = info.Image

			// Extract ports
			for _, port := range info.Ports {
				portStr := fmt.Sprintf("%s:%s", port.HostPort, port.ContainerPort)
				service.Ports = append(service.Ports, portStr)
			}

			if info.State == "running" {
				service.Health = "healthy"
			} else {
				service.Health = "unhealthy"
			}
		} else {
			// Database configured but not running
			if dbConfig.Type == "mysql" {
				service.Image = fmt.Sprintf("mysql:%s", dbConfig.Version)
			} else {
				service.Image = fmt.Sprintf("postgres:%s", dbConfig.Version)
			}
			service.Ports = []string{fmt.Sprintf("%s:*", dbConfig.Port)}
		}

		services = append(services, service)
	}

	return services, nil
}

// GetHostIP returns the host machine's IP address
func GetHostIP() (string, error) {
	// Try to connect to an external IP to determine the default interface
	conn, err := net.Dial("udp", "8.8.8.8:80")
	if err != nil {
		return "", fmt.Errorf("failed to determine host IP: %w", err)
	}
	defer conn.Close()

	localAddr := conn.LocalAddr().(*net.UDPAddr)
	return localAddr.IP.String(), nil
}
