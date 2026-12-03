package project

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// ValidatePort reports whether port is a TCP port number Ingot can proxy
// to: 1 to 65535, digits only.
func ValidatePort(port string) bool {
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535 && strconv.Itoa(n) == port
}

// appPortLabel is the value createContainer stores in the port label. Only
// an app project has its own port; the label stays empty for the others,
// whose images always listen on DefaultPort.
func appPortLabel(project *Project) string {
	if !project.IsApp() {
		return ""
	}
	return project.AppPort()
}

var exposeRe = regexp.MustCompile(`(?i)^\s*EXPOSE\s+(.+)$`)

var fromRe = regexp.MustCompile(`(?i)^\s*FROM\s`)

// DockerfileExposedPort returns the TCP port the Dockerfile's final stage
// EXPOSEs that's most likely its web server (see preferredPort); the final
// stage is the one that runs, so a builder stage's ports don't count. It
// returns "" if the final stage exposes none (or only UDP, or only through
// a build arg, which can't be known before the build).
func DockerfileExposedPort(dockerfilePath string) string {
	f, err := os.Open(dockerfilePath)
	if err != nil {
		return ""
	}
	defer f.Close()

	var ports []int
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if fromRe.MatchString(line) {
			ports = nil // a new stage
			continue
		}
		m := exposeRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		for _, field := range strings.Fields(m[1]) {
			if p := tcpPort(field); p != "" {
				n, _ := strconv.Atoi(p)
				ports = append(ports, n)
			}
		}
	}
	if len(ports) == 0 {
		return ""
	}
	return strconv.Itoa(preferredPort(ports))
}

// tcpPort reads one EXPOSE or ExposedPorts entry ("3000", "3000/tcp",
// "53/udp") and returns its port if it's a valid TCP one.
func tcpPort(entry string) string {
	port, proto, _ := strings.Cut(entry, "/")
	if proto != "" && !strings.EqualFold(proto, "tcp") {
		return ""
	}
	if !ValidatePort(port) {
		return ""
	}
	return port
}

// ImageExposedPort returns the TCP port an image declares in ExposedPorts
// that's most likely its web server (see preferredPort), pulling the image
// first if it isn't present locally, or "" if it declares none or can't be
// read.
func (m *Manager) ImageExposedPort(image string) string {
	if err := m.pullOrUseLocal(image); err != nil {
		return ""
	}
	out, err := m.docker.RunWithOutput("image", "inspect", "--format", "{{json .Config.ExposedPorts}}", image)
	if err != nil {
		return ""
	}
	return preferredExposedPort(out)
}

// preferredExposedPort parses `docker image inspect`'s ExposedPorts JSON
// ({"3000/tcp":{}}) and returns the TCP port in it preferredPort picks.
func preferredExposedPort(raw string) string {
	var exposed map[string]struct{}
	if err := json.Unmarshal([]byte(raw), &exposed); err != nil {
		return ""
	}
	var ports []int
	for entry := range exposed {
		if port := tcpPort(entry); port != "" {
			n, _ := strconv.Atoi(port)
			ports = append(ports, n)
		}
	}
	if len(ports) == 0 {
		return ""
	}
	return strconv.Itoa(preferredPort(ports))
}

// preferredPort picks the likeliest web port from an image's exposed ports,
// which Docker keeps unordered: 80, else 8080, else the lowest from 1024
// up (dev servers listen there; 22 or 25 next to them is SSH or mail),
// else the lowest. TLS ports (443, 8443) only count if there's nothing
// else, since Caddy speaks plain HTTP to the container.
func preferredPort(ports []int) int {
	plain := slices.DeleteFunc(slices.Clone(ports), func(p int) bool { return p == 443 || p == 8443 })
	if len(plain) > 0 {
		ports = plain
	}
	sort.Ints(ports)
	for _, want := range []int{80, 8080} {
		if slices.Contains(ports, want) {
			return want
		}
	}
	for _, p := range ports {
		if p >= 1024 {
			return p
		}
	}
	return ports[0]
}

// ChangePort sets the port an app project listens on and recreates its
// container, keeping it running or stopped as it was. The caller rewrites
// the vhost, which proxies to the port.
func (m *Manager) ChangePort(port string) error {
	project, err := m.GetCurrentProject()
	if err != nil {
		return err
	}
	if project.Status == "not initialized" {
		return fmt.Errorf("project not initialized")
	}
	if !project.IsApp() {
		return fmt.Errorf("'%s' is %s, which always listens on port %s", project.Name, project.Kind(), DefaultPort)
	}
	if !ValidatePort(port) {
		return fmt.Errorf("'%s' isn't a port: use a number from 1 to 65535", port)
	}
	if project.AppPort() == port {
		return nil
	}
	project.Port = port
	return m.recreate(project)
}
