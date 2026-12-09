package services

import (
	"strings"
	"testing"

	"github.com/aliasproject/ingot/internal/config"
	"github.com/aliasproject/ingot/internal/docker/dockertest"
)

func TestComposeIsNamespaced(t *testing.T) {
	t.Setenv(config.NamespaceEnv, "e2e")
	m := &Manager{config: &config.Config{HTTPPort: "8080", HTTPSPort: "8443", DNSPort: "15354", MailSMTPPort: "11025", MailUIPort: "18025"}}
	if err := m.config.AddDatabase("mysql", "mysql", "8.0", "13306"); err != nil {
		t.Fatal(err)
	}
	compose := m.generateComposeConfig("127.0.0.1")

	for _, want := range []string{
		"name: ingot-e2e\n",
		"container_name: ingot-e2e_dns\n",
		"container_name: ingot-e2e_proxy\n",
		"container_name: ingot-e2e_mail\n",
		"container_name: ingot-e2e_mysql\n",
		"name: ingot-e2e_certs\n",
		"name: ingot-e2e_vhosts\n",
		"name: ingot-e2e_mysql-8.0\n",
		`- "15354:53/udp"`,
		`- "8080:80"`,
		`- "8443:443"`,
		`- "127.0.0.1:11025:1025"`,
		`- "127.0.0.1:18025:8025"`,
		`- "127.0.0.1:13306:3306"`,
	} {
		if !strings.Contains(compose, want) {
			t.Errorf("namespaced compose is missing %q:\n%s", want, compose)
		}
	}
	// Every service, volume and the network carry the label: 4 services,
	// 3 volumes, 1 network.
	if n := strings.Count(compose, `ingot.namespace: "e2e"`); n != 8 {
		t.Errorf("namespace label appears %d times, want 8:\n%s", n, compose)
	}
	for _, unwanted := range []string{"ingot_", `"80:80"`, `"443:443"`, `"5354:53/udp"`} {
		if strings.Contains(compose, unwanted) {
			t.Errorf("namespaced compose contains %q:\n%s", unwanted, compose)
		}
	}
}

func TestComposeWithoutNamespaceHasNoNamespaceLabel(t *testing.T) {
	t.Setenv(config.NamespaceEnv, "")
	m := &Manager{config: &config.Config{}}
	compose := m.generateComposeConfig("127.0.0.1")
	if strings.Contains(compose, config.NamespaceLabel) || !strings.HasPrefix(compose, "name: ingot\n") {
		t.Errorf("un-namespaced compose changed:\n%s", compose)
	}
}

// pause stops every global service ListManagedContainers finds. With a
// namespace it must find only the namespace's, though the real setup's
// run on the same engine; without one, never a test run's.
func TestPauseStopsOnlyTheNamespacesServices(t *testing.T) {
	all := []string{
		"ingot_dns", "ingot_proxy", "ingot_mail", "ingot_mysql", "ingot_project_blog", "ingot_share_blog",
		"ingot-e2e_dns", "ingot-e2e_proxy", "ingot-e2e_mail", "ingot-e2e_postgresql", "ingot-e2e_project_blog", "ingot-e2e_share_blog",
	}
	for ns, want := range map[string][]string{
		"e2e": {"ingot-e2e_dns", "ingot-e2e_proxy", "ingot-e2e_mail", "ingot-e2e_postgresql"},
		"":    {"ingot_dns", "ingot_proxy", "ingot_mail", "ingot_mysql"},
	} {
		t.Setenv(config.NamespaceEnv, ns)
		client, fake := dockertest.New(t)
		fake.SetContainers(all...)
		fake.SetRunning(all...)
		m := &Manager{docker: client, config: &config.Config{}}

		stopped, err := m.Pause()
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(stopped, ",") != strings.Join(want, ",") {
			t.Errorf("namespace %q: Pause stopped %v, want %v", ns, stopped, want)
		}
		for _, call := range fake.Calls() {
			if call[0] == "stop" || call[0] == "rm" || call[0] == "rename" {
				if name := call[len(call)-1]; !config.Owns(name) {
					t.Errorf("namespace %q: docker %s on %s, outside the namespace", ns, call[0], name)
				}
			}
		}
	}
}

// A namespaced Ingot only runs a waker image that keeps to its namespace:
// an older one would stop the real setup's idle projects.
func TestNamespacedIdleRefusesAnImageWithoutNamespaces(t *testing.T) {
	t.Setenv(config.NamespaceEnv, "e2e")
	client, fake := dockertest.New(t)
	fake.SetImageLabel("")
	m := &Manager{docker: client, config: &config.Config{}}

	err := m.startIdle()
	if err == nil || !strings.Contains(err.Error(), config.IdleImageEnv) {
		t.Fatalf("startIdle = %v, want a refusal naming %s", err, config.IdleImageEnv)
	}
	for _, call := range fake.Calls() {
		if call[0] == "run" {
			t.Fatalf("ran a waker from an image without namespaces: %v", call)
		}
	}

	fake.SetImageLabel("1")
	if err := m.startIdle(); err != nil {
		t.Fatalf("startIdle with a namespace-aware image: %v", err)
	}
	var ran []string
	for _, call := range fake.Calls() {
		if call[0] == "run" {
			ran = call
		}
	}
	joined := strings.Join(ran, " ")
	for _, want := range []string{"--name ingot-e2e_idle", "INGOT_NAMESPACE=e2e", "--label ingot.namespace=e2e", "--network ingot-e2e_internal"} {
		if !strings.Contains(joined, want) {
			t.Errorf("waker run is missing %q: %v", want, ran)
		}
	}
}

func TestDatabaseVolumesAreNamespaced(t *testing.T) {
	t.Setenv(config.NamespaceEnv, "e2e")
	if got := databaseVolumeName("mysql", "8.0"); got != "ingot-e2e_mysql-8.0" {
		t.Errorf("databaseVolumeName = %q", got)
	}
	got := candidateVolumes([]string{"ingot_mysql-8.0", "ingot-e2e_postgresql-16"}, nil)
	if strings.Join(got, ",") != "ingot-e2e_postgresql-16" {
		t.Errorf("candidateVolumes = %v, want only the namespace's", got)
	}
}

func TestRedirectNamesANonStandardHTTPSPort(t *testing.T) {
	if got := baseCaddyfile("443"); !strings.Contains(got, "redir https://{host}{uri} 308") {
		t.Errorf("on 443 the redirect changed:\n%s", got)
	}
	got := baseCaddyfile("8443")
	if !strings.Contains(got, "redir https://{host}:8443{uri} 308") || strings.Contains(got, "redir https://{host}{uri}") {
		t.Errorf("on 8443 the redirect doesn't name the port:\n%s", got)
	}
}
