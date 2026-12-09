package docker_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/aliasproject/ingot/internal/config"
	"github.com/aliasproject/ingot/internal/docker"
	"github.com/aliasproject/ingot/internal/docker/dockertest"
)

// The engine holds a real setup and a test run's containers side by side.
var engineContainers = []string{
	"ingot_proxy", "ingot_project_blog", "ingot_mysql",
	"ingot-e2e_proxy", "ingot-e2e_project_blog",
	"postgres_other_app",
}

func TestListContainersKeepsToTheNamespace(t *testing.T) {
	client, fake := dockertest.New(t)
	fake.SetContainers(engineContainers...)
	fake.SetVolumes("ingot_vhosts", "ingot-e2e_vhosts", "unrelated")

	for ns, want := range map[string][]string{
		"":    {"ingot_proxy", "ingot_project_blog", "ingot_mysql"},
		"e2e": {"ingot-e2e_proxy", "ingot-e2e_project_blog"},
	} {
		t.Setenv(config.NamespaceEnv, ns)
		got, err := client.ListContainers("label=ingot.project.name")
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("namespace %q: ListContainers = %v, want %v", ns, got, want)
		}
		volumes, err := client.ListVolumes("")
		if err != nil {
			t.Fatal(err)
		}
		if len(volumes) != 1 || !config.Owns(volumes[0]) {
			t.Errorf("namespace %q: ListVolumes = %v, want only its own vhosts volume", ns, volumes)
		}
	}
}

func TestCreatedResourcesCarryTheNamespaceLabel(t *testing.T) {
	t.Setenv(config.NamespaceEnv, "e2e")
	client, fake := dockertest.New(t)

	if err := client.RunContainer(&docker.ContainerConfig{Name: config.Name("project_blog"), Image: "x", Labels: map[string]string{"ingot.project.name": "blog"}}); err != nil {
		t.Fatal(err)
	}
	client.CreateVolume(config.CertsVolume())
	client.CreateNetwork(config.NetworkName())

	label := "ingot.namespace=e2e"
	var run, volume, network bool
	for _, call := range fake.Calls() {
		joined := strings.Join(call, " ")
		switch {
		case call[0] == "run":
			run = strings.Contains(joined, "--label "+label)
		case call[0] == "volume" && call[1] == "create":
			volume = strings.Contains(joined, "--label "+label)
		case call[0] == "network" && call[1] == "create":
			network = strings.Contains(joined, "--label "+label)
		}
	}
	if !run || !volume || !network {
		t.Errorf("namespace label on run=%v volume=%v network=%v; calls: %v", run, volume, network, fake.Calls())
	}
}

func TestUnnamespacedResourcesHaveNoNamespaceLabel(t *testing.T) {
	t.Setenv(config.NamespaceEnv, "")
	client, fake := dockertest.New(t)
	client.RunContainer(&docker.ContainerConfig{Name: "ingot_project_blog", Image: "x"})
	client.CreateVolume("ingot_certs")
	for _, call := range fake.Calls() {
		if strings.Contains(strings.Join(call, " "), config.NamespaceLabel) {
			t.Errorf("un-namespaced call carries a namespace label: %v", call)
		}
	}
}

// A volume Docker would create on first mount is created first, with the
// label, when namespaced.
func TestMountedVolumesAreCreatedWithTheLabel(t *testing.T) {
	t.Setenv(config.NamespaceEnv, "e2e")
	client, fake := dockertest.New(t)
	client.WriteFileToVolume(config.VhostsVolume(), "Caddyfile", []byte("x"))
	client.RunContainer(&docker.ContainerConfig{Name: config.Name("link_app"), Image: "x", Volumes: []string{config.VhostsVolume() + ":/vhosts", "/var/run/docker.sock:/var/run/docker.sock"}})

	created := 0
	for _, call := range fake.Calls() {
		if call[0] == "volume" && call[1] == "create" {
			created++
			if joined := strings.Join(call, " "); !strings.Contains(joined, "--label ingot.namespace=e2e ingot-e2e_vhosts") {
				t.Errorf("volume created without the label: %v", call)
			}
		}
	}
	if created != 2 {
		t.Errorf("created the vhosts volume %d times, want once per mount (the fake never keeps it); calls: %v", created, fake.Calls())
	}
}
