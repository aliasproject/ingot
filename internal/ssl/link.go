package ssl

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/aliasproject/ingot/internal/docker"
)

// A linked project (`ingot link`) is an app running on the host, not in a
// container Ingot made. Its only record is its vhost, <project>.link.caddyfile
// in the ingot_vhosts volume, whose first line holds the port and folder:
//
//	# ingot link: port=3000 path=/home/me/api
//
// The separate suffix keeps it apart from container projects' vhosts, which
// `cert repair`, `ingot stop` and the rest rewrite, and lets `ingot ls` find
// links by file name alone.
const LinkVhostSuffix = ".link.caddyfile"

// LinkSocketDir is where, on a native Linux Docker engine, each link's relay
// (link.RelayContainer) listens on a Unix socket, inside the ingot_vhosts
// volume, which the proxy mounts at /etc/caddy.
const LinkSocketDir = "links"

// Link is a project linked to an app on the host.
type Link struct {
	Project string
	Port    string
	Path    string
	// Relay is set when requests go through the project's relay container
	// and its Unix socket, rather than straight to host.docker.internal.
	Relay bool
}

var linkHeaderRe = regexp.MustCompile(`^# ingot link: port=(\d+)(?: relay=(yes|no))? path=(.*)$`)

// linkHeader is a link vhost's first line.
func linkHeader(l *Link) string {
	relay := "no"
	if l.Relay {
		relay = "yes"
	}
	return fmt.Sprintf("# ingot link: port=%s relay=%s path=%s", l.Port, relay, l.Path)
}

// parseLink reads a link back from its vhost, or returns nil if the first
// line isn't a link header.
func parseLink(project, vhost string) *Link {
	first, _, _ := strings.Cut(vhost, "\n")
	m := linkHeaderRe.FindStringSubmatch(strings.TrimRight(first, "\r"))
	if m == nil {
		return nil
	}
	return &Link{Project: project, Port: m[1], Relay: m[2] == "yes", Path: m[3]}
}

// Upstream returns how a vhost reaches the linked app.
func (l *Link) Upstream() Upstream {
	dial := "host.docker.internal:" + l.Port
	if l.Relay {
		dial = "unix//etc/caddy/" + LinkSocketDir + "/" + l.Project + ".sock"
	}
	return Upstream{Port: l.Port, Linked: true, Dial: dial}
}

// ReadLink returns the project's link, or nil if it isn't linked.
func (m *Manager) ReadLink(project string) (*Link, error) {
	content, err := m.docker.ReadFileFromVolume("ingot_vhosts", project+LinkVhostSuffix)
	if err == docker.ErrFileNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read the link for %s: %w", project, err)
	}
	return parseLink(project, content), nil
}

// ListLinks returns every linked project.
func (m *Manager) ListLinks() ([]*Link, error) {
	files, err := m.docker.ListVolumeFiles("ingot_vhosts", "*"+LinkVhostSuffix)
	if err != nil {
		return nil, err
	}
	var links []*Link
	for _, file := range files {
		l, err := m.ReadLink(strings.TrimSuffix(file, LinkVhostSuffix))
		if err != nil {
			return nil, err
		}
		if l != nil {
			links = append(links, l)
		}
	}
	return links, nil
}

// WriteLinkVhost writes the link's vhost, HTTPS with the project's
// certificate or HTTP-only, and reloads Caddy if it's running. A vhost
// Caddy rejects is removed again, so it can't keep Caddy from starting.
func (m *Manager) WriteLinkVhost(l *Link, https bool) error {
	file := l.Project + LinkVhostSuffix
	if err := m.docker.WriteFileToVolume("ingot_vhosts", file, []byte(linkVhost(l, https))); err != nil {
		return fmt.Errorf("failed to write the link vhost: %w", err)
	}
	if m.docker.IsContainerRunning("ingot_proxy") {
		if err := m.reloadCaddy(); err != nil {
			m.docker.RemoveFileFromVolume("ingot_vhosts", file)
			m.reloadCaddy()
			return fmt.Errorf("Caddy rejected the link: %w", err)
		}
	}
	return nil
}

// RemoveLinkVhost deletes the link's vhost and reloads Caddy if it's
// running. A project that isn't linked is left alone.
func (m *Manager) RemoveLinkVhost(project string) error {
	if err := m.docker.RemoveFileFromVolume("ingot_vhosts", project+LinkVhostSuffix); err != nil {
		return fmt.Errorf("failed to remove the link vhost: %w", err)
	}
	if m.docker.IsContainerRunning("ingot_proxy") {
		return m.reloadCaddy()
	}
	return nil
}

// linkVhost renders a link's site block. It has no ingot_wake import:
// Ingot doesn't run the app, so it can't start it. ingot_linked answers in
// its place when the app can't be reached.
func linkVhost(l *Link, https bool) string {
	site, tls := "http://"+l.Project+".test", ""
	if https {
		domain := l.Project + ".test"
		site = domain
		tls = fmt.Sprintf("    tls /etc/caddy/ssl/%s.crt /etc/caddy/ssl/%s.key\n\n", domain, domain)
	}
	up := l.Upstream()
	return fmt.Sprintf(`%s
%s {
%s    reverse_proxy %s {
        header_up Host {host}
        header_up X-Real-IP {remote}
        header_up X-Forwarded-For {remote}
        header_up X-Forwarded-Proto {scheme}%s
    }

    %s
}
`, linkHeader(l), site, tls, up.Dial, LinkDownBlock(l.Project, up), LinkedImport(l.Project, up.Port))
}

// LinkedImport is the line that ends a linked project's vhosts, project and
// share alike: the ingot_linked snippet serves a page saying the app isn't
// running when Caddy can't reach it (see services.baseCaddyfile).
func LinkedImport(project, port string) string {
	return "import ingot_linked " + project + " " + port
}

// LinkDownBlock ends a linked project's reverse_proxy block when it goes
// through a relay. The relay itself always answers, so a stopped app shows
// up as the relay's 502 marked X-Ingot-Link: down, not as a failure Caddy's
// handle_errors would see; the ingot_link_down snippet turns that into the
// same page.
func LinkDownBlock(project string, up Upstream) string {
	if !up.Linked || !strings.HasPrefix(up.Dial, "unix/") {
		return ""
	}
	return "\n\n        import ingot_link_down " + project + " " + up.Port
}

// RetargetLinkVhost points a linked project's share vhost at the link's new
// upstream (`ingot link` with another port): the reverse_proxy target and
// the port the ingot_linked and ingot_link_down imports show.
func RetargetLinkVhost(vhost, project string, up Upstream) string {
	target := regexp.MustCompile(`(?m)^(\s*reverse_proxy )\S+( \{)$`)
	vhost = target.ReplaceAllString(vhost, "${1}"+strings.ReplaceAll(up.Dial, "$", "$$")+"${2}")
	imports := regexp.MustCompile(`(import ingot_link(?:ed|_down) ` + regexp.QuoteMeta(project) + `) \d+`)
	return imports.ReplaceAllString(vhost, "${1} "+up.Port)
}
