package config

import (
	"strings"
	"testing"
)

func TestNamesWithoutNamespaceAreUnchanged(t *testing.T) {
	t.Setenv(NamespaceEnv, "")
	for got, want := range map[string]string{
		ProxyContainer(): "ingot_proxy",
		DNSContainer():   "ingot_dns",
		MailContainer():  "ingot_mail",
		IdleContainer():  "ingot_idle",
		CertsVolume():    "ingot_certs",
		VhostsVolume():   "ingot_vhosts",
		StateVolume():    "ingot_state",
		NetworkName():    "ingot_internal",
		ComposeProject(): "ingot",
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	if len(NamespaceLabels()) != 0 {
		t.Errorf("un-namespaced containers got labels %v", NamespaceLabels())
	}
	if err := RefuseHostChange("install"); err != nil {
		t.Errorf("install refused without a namespace: %v", err)
	}
}

func TestNamespaceChangesEveryName(t *testing.T) {
	t.Setenv(NamespaceEnv, "e2e")
	for got, want := range map[string]string{
		ProxyContainer(): "ingot-e2e_proxy",
		DNSContainer():   "ingot-e2e_dns",
		MailContainer():  "ingot-e2e_mail",
		IdleContainer():  "ingot-e2e_idle",
		CertsVolume():    "ingot-e2e_certs",
		VhostsVolume():   "ingot-e2e_vhosts",
		StateVolume():    "ingot-e2e_state",
		NetworkName():    "ingot-e2e_internal",
		ComposeProject(): "ingot-e2e",
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	if NamespaceLabels()[NamespaceLabel] != "e2e" {
		t.Errorf("labels = %v, want %s=e2e", NamespaceLabels(), NamespaceLabel)
	}
}

// Owns keeps the real setup and a test run apart both ways, including a
// namespace that is a prefix of another.
func TestOwnsKeepsNamespacesApart(t *testing.T) {
	real := []string{"ingot_proxy", "ingot_project_blog", "/ingot_php_old", "ingot_mysql-8.0"}
	e2e := []string{"ingot-e2e_proxy", "ingot-e2e_project_blog", "/ingot-e2e_link_app"}
	e2eb := []string{"ingot-e2e-b_proxy", "ingot-e2e-b_project_blog"}
	other := []string{"postgres", "my_ingot_proxy", "ingot", "ingot-proxy"}

	for ns, mine := range map[string][]string{"": real, "e2e": e2e, "e2e-b": e2eb} {
		t.Setenv(NamespaceEnv, ns)
		for _, group := range [][]string{real, e2e, e2eb, other} {
			for _, name := range group {
				want := false
				for _, m := range mine {
					if m == name {
						want = true
					}
				}
				if got := Owns(name); got != want {
					t.Errorf("namespace %q: Owns(%q) = %v, want %v", ns, name, got, want)
				}
			}
		}
	}
}

func TestValidateNamespace(t *testing.T) {
	for _, ok := range []string{"", "e2e", "a", "ci-123", "x9"} {
		t.Setenv(NamespaceEnv, ok)
		if err := ValidateNamespace(); err != nil {
			t.Errorf("%q rejected: %v", ok, err)
		}
	}
	// "_" would let namespace "a" own "a_b"'s names; uppercase and dots
	// aren't valid compose project names.
	for _, bad := range []string{"a_b", "E2E", "-x", "x-", "a.b", "a b", strings.Repeat("x", 33)} {
		t.Setenv(NamespaceEnv, bad)
		if err := ValidateNamespace(); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestRefuseHostChangeWithNamespace(t *testing.T) {
	t.Setenv(NamespaceEnv, "e2e")
	err := RefuseHostChange("dns-setup")
	if err == nil || !strings.Contains(err.Error(), "dns-setup") || !strings.Contains(err.Error(), NamespaceEnv) {
		t.Fatalf("RefuseHostChange = %v, want an error naming the command and %s", err, NamespaceEnv)
	}
}

func TestPortsDefaultAndOverride(t *testing.T) {
	if got := (&Config{}).Ports(); got != (HostPorts{HTTP: "80", HTTPS: "443", DNS: "5354", MailSMTP: "1025", MailUI: "8025"}) {
		t.Errorf("default ports = %+v", got)
	}

	for env, value := range map[string]string{
		"INGOT_HTTP_PORT": "8080", "INGOT_HTTPS_PORT": "8443", "INGOT_DNS_PORT": "15354",
		"INGOT_MAIL_SMTP_PORT": "11025", "INGOT_MAIL_UI_PORT": "18025", "INGOT_DATABASE_PORT": "13306",
	} {
		t.Setenv(env, value)
	}
	c := &Config{}
	c.initialize()
	if got := c.Ports(); got != (HostPorts{HTTP: "8080", HTTPS: "8443", DNS: "15354", MailSMTP: "11025", MailUI: "18025"}) {
		t.Errorf("overridden ports = %+v", got)
	}
	if c.DatabasePort != "13306" {
		t.Errorf("DatabasePort = %q", c.DatabasePort)
	}
	if err := c.ValidatePorts(); err != nil {
		t.Errorf("valid ports rejected: %v", err)
	}

	t.Setenv("INGOT_HTTPS_PORT", "44x")
	c = &Config{}
	c.initialize()
	if err := c.ValidatePorts(); err == nil || !strings.Contains(err.Error(), "INGOT_HTTPS_PORT") {
		t.Errorf("ValidatePorts = %v, want an error naming INGOT_HTTPS_PORT", err)
	}
}

func TestIdleImageRef(t *testing.T) {
	t.Setenv(IdleImageEnv, "")
	if IdleImageRef() != IdleImage {
		t.Errorf("IdleImageRef = %q, want %q", IdleImageRef(), IdleImage)
	}
	t.Setenv(IdleImageEnv, "ingot-idle:dev")
	if IdleImageRef() != "ingot-idle:dev" {
		t.Errorf("IdleImageRef = %q, want the override", IdleImageRef())
	}
}
