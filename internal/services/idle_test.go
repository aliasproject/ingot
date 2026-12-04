package services

import (
	"testing"

	"github.com/aliasproject/ingot/internal/docker"
)

func TestIdleNeedsNewImage(t *testing.T) {
	const image = "ghcr.io/aliasproject/ingot-idle:2.4.2"
	tests := []struct {
		name string
		info *docker.ContainerInfo
		want bool
	}{
		{"no waker", nil, false},
		{"running the old image", &docker.ContainerInfo{State: "running", Image: "ghcr.io/aliasproject/ingot-idle:2.3.0"}, true},
		{"running this image", &docker.ContainerInfo{State: "running", Image: image}, false},
		// Paused global services stop the waker; the next global start
		// moves it, so a refresh mustn't start it early.
		{"stopped on the old image", &docker.ContainerInfo{State: "stopped", Image: "ghcr.io/aliasproject/ingot-idle:2.3.0"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := idleNeedsNewImage(tt.info, image); got != tt.want {
				t.Errorf("idleNeedsNewImage() = %v, want %v", got, tt.want)
			}
		})
	}
}
