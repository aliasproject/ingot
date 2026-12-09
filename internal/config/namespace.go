package config

import (
	"fmt"
	"os"
	"regexp"
	"strings"
)

// NamespaceEnv names the setting that keeps a second Ingot, such as a test
// run, apart from the real one on the same Docker engine.
//
// Unset, Ingot names everything as it always has: ingot_proxy,
// ingot_project_<name>, the ingot_vhosts volume, the ingot_internal network
// and the "ingot" compose project. Set to x, every name starts with
// "ingot-x_" instead (ingot-x_proxy, ingot-x_project_<name>, ...), every
// container, volume and network Ingot creates carries the label
// ingot.namespace=x, and every list Ingot reads keeps only the names in its
// own namespace (Owns). The "-" after "ingot" matters: no namespaced name
// starts with "ingot_", so an un-namespaced Ingot never picks up a test
// run's containers either.
const NamespaceEnv = "INGOT_NAMESPACE"

// NamespaceLabel is on every lasting container, volume and network a
// namespaced Ingot creates (not on `docker run --rm` helpers, though the
// volumes they create get it); its value is the namespace.
const NamespaceLabel = "ingot.namespace"

// namespacePattern keeps a namespace valid in container, volume, network and
// compose project names. No "_": the prefix ends at the first "_", so
// namespace "a" can't own namespace "a_b"'s names.
var namespacePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

// Namespace returns INGOT_NAMESPACE, or "" when it isn't set. Check it with
// ValidateNamespace once at startup.
func Namespace() string {
	return strings.TrimSpace(os.Getenv(NamespaceEnv))
}

// ValidateNamespace reports an INGOT_NAMESPACE that can't be used in Docker
// names. Commands must not run with one: Prefix would make names that
// collide or that Docker refuses.
func ValidateNamespace() error {
	ns := Namespace()
	if ns == "" || namespacePattern.MatchString(ns) {
		return nil
	}
	return fmt.Errorf("%s=%q isn't usable: use 1-32 lowercase letters, digits and dashes, starting and ending with a letter or digit", NamespaceEnv, ns)
}

// Prefix starts the name of every container, volume and network Ingot owns:
// "ingot_", or "ingot-<namespace>_" with a namespace.
func Prefix() string {
	if ns := Namespace(); ns != "" {
		return "ingot-" + ns + "_"
	}
	return "ingot_"
}

// Name returns an Ingot-owned name: Name("proxy") is ingot_proxy, or
// ingot-<namespace>_proxy with a namespace.
func Name(suffix string) string {
	return Prefix() + suffix
}

// Owns reports whether a container, volume or network name belongs to this
// Ingot's namespace. A leading "/" (as the Engine API gives container
// names) is ignored.
func Owns(name string) bool {
	return strings.HasPrefix(strings.TrimPrefix(name, "/"), Prefix())
}

// ComposeProject is the compose project the global services run in: "ingot",
// or "ingot-<namespace>". Compose names the network <project>_internal, so
// it's Name("internal") either way.
func ComposeProject() string {
	return strings.TrimSuffix(Prefix(), "_")
}

// NamespaceLabels returns the labels that mark something as made by this
// namespace: none without one, so un-namespaced containers stay exactly as
// before.
func NamespaceLabels() map[string]string {
	if ns := Namespace(); ns != "" {
		return map[string]string{NamespaceLabel: ns}
	}
	return map[string]string{}
}

// Names of the global services, volumes and network. Functions rather than
// constants because the namespace is read from the environment.
func ProxyContainer() string { return Name("proxy") }
func DNSContainer() string   { return Name("dns") }
func MailContainer() string  { return Name("mail") }
func IdleContainer() string  { return Name("idle") }
func CertsVolume() string    { return Name("certs") }
func VhostsVolume() string   { return Name("vhosts") }
func StateVolume() string    { return Name("state") }
func NetworkName() string    { return Name("internal") }

// RefuseHostChange returns an error when a namespace is set, for commands
// that change the host rather than Docker: install, uninstall, update,
// cert install, dns-setup and dns-cleanup. A namespaced Ingot is a test run
// beside a real one, and the host (trust store, DNS resolver, the binary in
// /usr/local/bin) is shared with the real one.
func RefuseHostChange(action string) error {
	if ns := Namespace(); ns != "" {
		return fmt.Errorf("%s changes this machine, not just Docker, so it doesn't run with %s set (%q). Unset it to %s for real", action, NamespaceEnv, ns, action)
	}
	return nil
}

// IdleImageEnv overrides the waker's image (IdleImage), for running a waker
// built from this source, as a namespaced test run must until a release
// publishes one (IdleNamespacesLabel).
const IdleImageEnv = "INGOT_IDLE_IMAGE"

// IdleNamespacesLabel marks an ingot-idle image whose waker keeps to its
// INGOT_NAMESPACE (Dockerfile.idle).
const IdleNamespacesLabel = "ingot.idle.namespaces"

// IdleImageRef returns the image ingot_idle runs: INGOT_IDLE_IMAGE, or
// IdleImage.
func IdleImageRef() string {
	if image := strings.TrimSpace(os.Getenv(IdleImageEnv)); image != "" {
		return image
	}
	return IdleImage
}
