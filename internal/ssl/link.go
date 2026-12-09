package ssl

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/aliasproject/ingot/internal/config"
	"github.com/aliasproject/ingot/internal/docker"
)

// A linked project (`ingot link`) is an app running on the host, not in a
// container Ingot made. Its only record is its vhost, <project>.link.caddyfile
// in the ingot_vhosts volume, whose first line holds the link's settings:
//
//	# ingot link: port=3000 relay=yes https=yes path=/home/me/api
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
	// HTTPS is set when the vhost serves https:// with the project's
	// certificate, rather than plain http:// (INGOT_ENABLE_SSL off).
	HTTPS bool
}

// URL is the link's address.
func (l *Link) URL() string {
	if l.HTTPS {
		return "https://" + l.Project + ".test"
	}
	return "http://" + l.Project + ".test"
}

var linkHeaderRe = regexp.MustCompile(`^# ingot link: port=(\d+) relay=(yes|no) https=(yes|no) path=(.*)$`)

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// linkHeader is a link vhost's first line.
func linkHeader(l *Link) string {
	return fmt.Sprintf("# ingot link: port=%s relay=%s https=%s path=%s", l.Port, yesNo(l.Relay), yesNo(l.HTTPS), l.Path)
}

// parseLinkHeader reads a link back from its vhost's first line, or
// returns nil if it isn't a link header.
func parseLinkHeader(project, first string) *Link {
	m := linkHeaderRe.FindStringSubmatch(strings.TrimRight(first, "\r"))
	if m == nil {
		return nil
	}
	return &Link{Project: project, Port: m[1], Relay: m[2] == "yes", HTTPS: m[3] == "yes", Path: m[4]}
}

// parseLink reads a link back from its whole vhost.
func parseLink(project, vhost string) *Link {
	first, _, _ := strings.Cut(vhost, "\n")
	return parseLinkHeader(project, first)
}

// Upstream returns how a vhost reaches the linked app.
func (l *Link) Upstream() Upstream {
	dial := "host.docker.internal:" + l.Port
	if l.Relay {
		dial = "unix//etc/caddy/" + LinkSocketDir + "/" + l.Project + ".sock"
	}
	return Upstream{Port: l.Port, Linked: true, Dial: dial}
}

// ErrLinkUnreadable is ReadLink's error for a link vhost whose header can't
// be read back. `ingot link` overwrites such a vhost and `ingot unlink`
// removes it; everything else stops on it.
var ErrLinkUnreadable = errors.New("link vhost can't be read")

// ReadLink returns the project's link, or nil if it isn't linked. A link
// vhost that can't be read back is an error, not "not linked": treating it
// as absent would let `ingot start` add a second site for the same address.
func (m *Manager) ReadLink(project string) (*Link, error) {
	content, err := m.docker.ReadFileFromVolume(config.VhostsVolume(), project+LinkVhostSuffix)
	if err == docker.ErrFileNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read the link for %s: %w", project, err)
	}
	l := parseLink(project, content)
	if l == nil {
		return nil, fmt.Errorf("%w: %s in the %s volume. Run 'ingot link <port>' in the %s folder to rewrite it, or 'ingot unlink' to remove it", ErrLinkUnreadable, project+LinkVhostSuffix, config.VhostsVolume(), project)
	}
	return l, nil
}

// ListLinks returns every linked project, reading all of their headers with
// one throwaway container. Link vhosts that can't be read are left out.
func (m *Manager) ListLinks() ([]*Link, error) {
	out, err := m.docker.RunWithOutput("run", "--rm", "-v", config.VhostsVolume()+":/vhosts:ro", "alpine:latest",
		"sh", "-c", `cd /vhosts && for f in *`+LinkVhostSuffix+`; do [ -f "$f" ] && printf '%s\t%s\n' "$f" "$(head -n 1 "$f")"; done; true`)
	if err != nil {
		return nil, err
	}
	return parseLinkListing(out), nil
}

// parseLinkListing reads ListLinks' "<file>\t<first line>" output. Other
// lines (docker's own pull messages) are skipped.
func parseLinkListing(out string) []*Link {
	var links []*Link
	for _, line := range strings.Split(out, "\n") {
		file, first, ok := strings.Cut(line, "\t")
		if !ok || !strings.HasSuffix(file, LinkVhostSuffix) {
			continue
		}
		if l := parseLinkHeader(strings.TrimSuffix(file, LinkVhostSuffix), first); l != nil {
			links = append(links, l)
		}
	}
	return links
}

// WriteLinkVhost writes the link's vhost and reloads Caddy if it's
// running. If Caddy rejects it, the vhost the project had before is put
// back, or the new one removed, so it can't keep Caddy from starting.
func (m *Manager) WriteLinkVhost(l *Link) error {
	file := l.Project + LinkVhostSuffix
	previous, readErr := m.docker.ReadFileFromVolume(config.VhostsVolume(), file)
	if err := m.docker.WriteFileToVolume(config.VhostsVolume(), file, []byte(linkVhost(l))); err != nil {
		return fmt.Errorf("failed to write the link vhost: %w", err)
	}
	if m.docker.IsContainerRunning(config.ProxyContainer()) {
		if err := m.reloadCaddy(); err != nil {
			if readErr == nil {
				m.docker.WriteFileToVolume(config.VhostsVolume(), file, []byte(previous))
			} else {
				m.docker.RemoveFileFromVolume(config.VhostsVolume(), file)
			}
			m.reloadCaddy()
			return fmt.Errorf("Caddy rejected the link: %w", err)
		}
	}
	return nil
}

// RepairLinkVhosts rewrites each link's vhost from its header, without
// reloading Caddy (`cert repair` restarts it once afterwards), and makes
// sure an HTTPS link has its certificate.
func (m *Manager) RepairLinkVhosts(links []*Link) (int, error) {
	var errs []string
	repaired := 0
	for _, l := range links {
		if l.HTTPS {
			if err := m.EnsureCertificate(l.Project + ".test"); err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", l.Project, err))
				continue
			}
		}
		if err := m.docker.WriteFileToVolume(config.VhostsVolume(), l.Project+LinkVhostSuffix, []byte(linkVhost(l))); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", l.Project, err))
			continue
		}
		repaired++
	}
	if len(errs) > 0 {
		return repaired, fmt.Errorf("failed to repair %d link(s):\n  %s", len(errs), strings.Join(errs, "\n  "))
	}
	return repaired, nil
}

// RemoveLinkVhost deletes the link's vhost and reloads Caddy if it's
// running. A project that isn't linked is left alone.
func (m *Manager) RemoveLinkVhost(project string) error {
	if err := m.docker.RemoveFileFromVolume(config.VhostsVolume(), project+LinkVhostSuffix); err != nil {
		return fmt.Errorf("failed to remove the link vhost: %w", err)
	}
	if m.docker.IsContainerRunning(config.ProxyContainer()) {
		return m.reloadCaddy()
	}
	return nil
}

// linkVhost renders a link's site block. It has no ingot_wake import:
// Ingot doesn't run the app, so it can't start it. ingot_linked answers in
// its place when the app can't be reached.
func linkVhost(l *Link) string {
	site, tls := "http://"+l.Project+".test", ""
	if l.HTTPS {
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
// upstream (`ingot link` with another port, or on another engine): the
// reverse_proxy target, the ingot_link_down import, which only a relayed
// link has, and the port the imports show.
func RetargetLinkVhost(vhost, project string, up Upstream) string {
	target := regexp.MustCompile(`(?m)^(\s*reverse_proxy )\S+( \{)$`)
	vhost = target.ReplaceAllString(vhost, "${1}"+strings.ReplaceAll(up.Dial, "$", "$$")+"${2}")
	down := regexp.MustCompile(`\n\n\s*import ingot_link_down ` + regexp.QuoteMeta(project) + ` \d+`)
	vhost = down.ReplaceAllString(vhost, "")
	share := regexp.MustCompile(`(?m)^(\s*header_up X-Ingot-Share 1)$`)
	vhost = share.ReplaceAllString(vhost, "${1}"+strings.ReplaceAll(LinkDownBlock(project, up), "$", "$$"))
	imports := regexp.MustCompile(`(import ingot_linked ` + regexp.QuoteMeta(project) + `) \d+`)
	return imports.ReplaceAllString(vhost, "${1} "+up.Port)
}
