package project

import (
	"testing"

	"github.com/aliasproject/ingot/internal/config"
)

// A namespaced build never retags the image a real project of the same
// name runs.
func TestLocalBuildImageIsNamespaced(t *testing.T) {
	p := &Project{Name: "api", ImageType: "custom", ImageSource: "build"}
	if got := localBuildImage(p); got != "local/api:latest" {
		t.Errorf("without a namespace: %q, want local/api:latest", got)
	}
	t.Setenv(config.NamespaceEnv, "e2e")
	if got := localBuildImage(p); got != "local/ingot-e2e_api:latest" {
		t.Errorf("with namespace e2e: %q, want local/ingot-e2e_api:latest", got)
	}
	if got := localBuildImage(&Project{Name: "MyApp"}); got != "local/ingot-e2e_myapp:latest" {
		t.Errorf("a capitalised name: %q, want local/ingot-e2e_myapp:latest", got)
	}
	if got := (&Manager{}).ImageReference(p); got != localBuildImage(p) {
		t.Errorf("ImageReference = %q, want the build tag %q", got, localBuildImage(p))
	}
}
