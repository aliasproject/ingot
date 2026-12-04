package services

import (
	"testing"

	"github.com/aliasproject/ingot/internal/docker"
)

func TestIdleNeedsStart(t *testing.T) {
	const image = "ghcr.io/aliasproject/ingot-idle:2.4.2"
	const old = "ghcr.io/aliasproject/ingot-idle:2.3.0"
	tests := []struct {
		name         string
		info         *docker.ContainerInfo
		proxyRunning bool
		want         bool
	}{
		{"running the old image", &docker.ContainerInfo{State: "running", Image: old}, true, true},
		{"running this image", &docker.ContainerInfo{State: "running", Image: image}, true, false},
		// Paused global services stop the waker; the next global start
		// moves it, so a refresh mustn't start it early.
		{"stopped on the old image", &docker.ContainerInfo{State: "stopped", Image: old}, false, false},
		// An earlier move removed the old waker and the new one didn't
		// start; the warning says to run refresh, so refresh must start it.
		{"missing, proxy running", nil, true, true},
		{"missing, proxy stopped", nil, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := idleNeedsStart(tt.info, tt.proxyRunning, image); got != tt.want {
				t.Errorf("idleNeedsStart() = %v, want %v", got, tt.want)
			}
		})
	}
}
