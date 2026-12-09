// Package link serves an app running on the host (`ingot link`) at its
// project's .test address, without a container for the app itself.
//
// Caddy runs in a container, so it has to reach the host somehow:
//   - Docker Desktop and OrbStack (macOS, Windows) give containers
//     host.docker.internal, which reaches the host's own ports, so the vhost
//     proxies straight there.
//   - On a native Linux engine that address is the bridge gateway: a host
//     firewall such as ufw drops traffic from containers to it, and an app
//     listening on 127.0.0.1 or ::1 (the default for Vite, Next and many
//     other dev servers) can't be reached through it at all. So each link
//     gets a relay, RelayContainer: the Caddy image on the host network,
//     forwarding to localhost:<port>. It listens only on a Unix socket in
//     the ingot_vhosts volume, which the proxy already mounts, so it opens
//     no port and nothing crosses the firewall.
//
// The link's vhost is its only record (see ssl.Link); the relay carries
// labels only so it can be found and removed.
package link

import (
	"fmt"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/aliasproject/ingot/internal/config"
	"github.com/aliasproject/ingot/internal/docker"
	"github.com/aliasproject/ingot/internal/ssl"
)

const (
	projectLabel = "ingot.link.project"
	portLabel    = "ingot.link.port"
)

// RelayContainer is the name of a link's relay container.
func RelayContainer(project string) string {
	return config.Name("link_" + project)
}

// validProject is what a linked project's name, its folder's name, must
// look like: it becomes a hostname, a file name and a socket path.
var validProject = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

// Manager creates and removes links.
type Manager struct {
	docker     *docker.Client
	ssl        *ssl.Manager
	relayImage string
}

// NewManager returns a link manager whose relays run relayImage, the same
// Caddy image as the proxy.
func NewManager(dockerClient *docker.Client, sslManager *ssl.Manager, relayImage string) *Manager {
	return &Manager{docker: dockerClient, ssl: sslManager, relayImage: relayImage}
}

// UsesRelay reports whether links on this Docker engine go through a relay
// container: on a native Linux engine, not on Docker Desktop or OrbStack.
func (m *Manager) UsesRelay() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	out, err := m.docker.RunWithOutput("info", "--format", "{{.OperatingSystem}}")
	if err != nil {
		return true
	}
	return !isDesktopEngine(out)
}

// isDesktopEngine reports whether `docker info`'s OperatingSystem names an
// engine running in a VM that provides host.docker.internal.
func isDesktopEngine(operatingSystem string) bool {
	os := strings.ToLower(operatingSystem)
	return strings.Contains(os, "docker desktop") || strings.Contains(os, "orbstack")
}

// ValidateProject reports whether a folder name can be linked: it becomes
// a hostname, a file name and a socket path.
func ValidateProject(project string) error {
	if !validProject.MatchString(project) {
		return fmt.Errorf("'%s' can't be a .test address: rename the folder to letters, digits, - and _", project)
	}
	// A DNS label's limit, which also keeps the socket path well inside a
	// Unix socket's 108 bytes.
	if len(project) > 63 {
		return fmt.Errorf("'%s' is too long for a .test address: rename the folder to 63 characters or fewer", project)
	}
	return nil
}

// Create links the project to port on the host, replacing any link it
// already has, and returns the link. The project's certificate must already
// exist when https is set. If it fails, the caller restores an earlier link
// by creating it again.
func (m *Manager) Create(project, path, port string, https bool) (*ssl.Link, error) {
	if err := ValidateProject(project); err != nil {
		return nil, err
	}
	l := &ssl.Link{Project: project, Port: port, Path: path, Relay: m.UsesRelay(), HTTPS: https}

	m.removeRelay(project)
	if l.Relay {
		if err := m.startRelay(l); err != nil {
			return nil, err
		}
	}
	if err := m.ssl.WriteLinkVhost(l); err != nil {
		m.removeRelay(project)
		return nil, err
	}
	return l, nil
}

// RestartRelays starts each relayed link's relay afresh, for `cert repair`:
// it brings back a relay that was removed or broke, and removes the relay
// of a link that no longer uses one, without touching the vhosts, which the
// caller repairs.
func (m *Manager) RestartRelays(links []*ssl.Link) error {
	var errs []string
	for _, l := range links {
		m.removeRelay(l.Project)
		if !l.Relay {
			continue
		}
		if err := m.startRelay(l); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", l.Project, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("failed to restart %d link relay(s):\n  %s", len(errs), strings.Join(errs, "\n  "))
	}
	return nil
}

// Remove unlinks the project: its relay, socket and vhost. A project that
// isn't linked is left alone.
func (m *Manager) Remove(project string) error {
	m.removeRelay(project)
	return m.ssl.RemoveLinkVhost(project)
}

// startRelay runs the link's relay. The socket's folder is made writable by
// group 0 first: the relay and the proxy both run the Caddy image as uid
// 1000 in group 0, and the volume itself belongs to root.
func (m *Manager) startRelay(l *ssl.Link) error {
	if err := m.docker.Run("run", "--rm", "-v", config.VhostsVolume()+":/vhosts", "alpine:latest",
		"sh", "-c", "mkdir -p /vhosts/"+ssl.LinkSocketDir+" && chgrp 0 /vhosts/"+ssl.LinkSocketDir+" && chmod 0775 /vhosts/"+ssl.LinkSocketDir); err != nil {
		return fmt.Errorf("failed to prepare the link socket folder: %w", err)
	}
	socket := "/vhosts/" + ssl.LinkSocketDir + "/" + l.Project + ".sock"
	err := m.docker.RunContainer(&docker.ContainerConfig{
		Name:        RelayContainer(l.Project),
		Image:       m.relayImage,
		Detached:    true,
		Restart:     "unless-stopped",
		Network:     "host",
		Volumes:     []string{config.VhostsVolume() + ":/vhosts"},
		Environment: map[string]string{"INGOT_LINK_CADDYFILE": relayCaddyfile(socket, l.Port)},
		Labels:      map[string]string{projectLabel: l.Project, portLabel: l.Port},
		// A socket left by an earlier run would make the bind fail.
		Command: []string{"sh", "-c", `rm -f "` + socket + `" && printf '%s' "$INGOT_LINK_CADDYFILE" > /tmp/Caddyfile && exec caddy run --config /tmp/Caddyfile --adapter caddyfile`},
	})
	if err != nil {
		return fmt.Errorf("failed to start the link relay: %w", err)
	}
	return m.waitForRelay(l.Project, socket)
}

// waitForRelay waits for the relay to create its socket, which it does
// once its config has loaded, and reports the relay's own error if it
// stops instead.
func (m *Manager) waitForRelay(project, socket string) error {
	name := RelayContainer(project)
	for i := 0; i < 50; i++ {
		if out, err := m.docker.RunWithOutput("exec", name, "test", "-S", socket); err == nil && out == "" {
			return nil
		}
		if !m.docker.IsContainerRunning(name) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	logs, _ := m.docker.RunWithOutput("logs", "--tail", "3", name)
	m.removeRelay(project)
	return fmt.Errorf("the link relay didn't start:\n%s", logs)
}

// RemoveAllRelays removes every link's relay, for `ingot uninstall`: they
// restart with Docker and would outlive Ingot.
func (m *Manager) RemoveAllRelays() {
	names, err := m.docker.ListContainers("label=" + projectLabel)
	if err != nil {
		return
	}
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			m.docker.RemoveContainer(name, true)
		}
	}
}

func (m *Manager) removeRelay(project string) {
	m.docker.RemoveContainer(RelayContainer(project), true)
	m.docker.RemoveFileFromVolume(config.VhostsVolume(), ssl.LinkSocketDir+"/"+project+".sock")
}

// relayCaddyfile is a relay's whole config.
//   - The header_up lines pass on the X-Forwarded-* headers the proxy set
//     (the real scheme, client and host). Caddy would otherwise replace them
//     with its own, so the app would think every request was plain HTTP.
//   - localhost covers an app listening on 127.0.0.1, ::1 or every address:
//     Caddy tries each address localhost resolves to.
//   - When nothing answers, the relay replies 502 marked X-Ingot-Link: down,
//     which the proxy's ingot_link_down snippet turns into Ingot's page.
func relayCaddyfile(socket, port string) string {
	return fmt.Sprintf(`{
	admin off
	auto_https off
	persist_config off
}

http:// {
	bind unix/%s
	reverse_proxy localhost:%s {
		header_up X-Forwarded-For {http.request.header.X-Forwarded-For}
		header_up X-Forwarded-Proto {http.request.header.X-Forwarded-Proto}
		header_up X-Forwarded-Host {http.request.header.X-Forwarded-Host}
	}
	handle_errors 502 503 504 {
		header X-Ingot-Link down
		respond 502
	}
}
`, socket, port)
}
