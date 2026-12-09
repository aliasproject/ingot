package services

import (
	"errors"
	"fmt"

	"github.com/aliasproject/ingot/internal/config"
	"github.com/aliasproject/ingot/internal/docker"
)

// IdleContainer is the ingot_idle service, which stops idle projects and
// wakes them on the next request (cmd/ingot-idle, internal/idle).
//
// It's run with `docker run` rather than in the compose group: it's
// optional, and compose aborts the whole `up` when one image can't be
// pulled, so an unpublished or unreachable ingot-idle image would otherwise
// take every global service down with it. With INGOT_NAMESPACE set it's
// ingot-<namespace>_idle (config.IdleContainer).
func IdleContainer() string { return config.IdleContainer() }

// idleTimeoutLabel records the INGOT_IDLE_TIMEOUT the running service was
// started with, so status output can report the service's real setting
// rather than whatever the current shell happens to have.
const idleTimeoutLabel = "ingot.idle.timeout"

// startIdle makes sure ingot_idle is running the image this CLI expects.
//
// The timeout is only changed when INGOT_IDLE_TIMEOUT is set in this
// shell. Global services also start implicitly (`ingot start` calls
// EnsureRunning), and a terminal without the variable mustn't silently
// reset a timeout chosen in another.
func (m *Manager) startIdle() error {
	image := config.IdleImageRef()
	timeout := m.config.IdleTimeout
	info, err := m.docker.InspectContainer(IdleContainer())
	exists := err == nil
	if exists && timeout == "" {
		timeout = info.Labels[idleTimeoutLabel]
	}

	if exists && info.Image == image && info.Labels[idleTimeoutLabel] == timeout {
		if info.State == "running" {
			return nil
		}
		return m.docker.StartContainer(IdleContainer())
	}
	// Get the new image before touching the old container: after a CLI
	// update its tag is new, and if it can't be pulled (offline, not yet
	// published) the old service must keep running rather than leave no
	// waker at all.
	if !m.docker.ImageExists(image) {
		if err := m.docker.PullImage(image, nil); err != nil {
			if exists {
				if info.State != "running" {
					if startErr := m.docker.StartContainer(IdleContainer()); startErr != nil {
						return fmt.Errorf("couldn't pull %s (%v), and the previous version wouldn't start either: %w", image, err, startErr)
					}
				}
				return fmt.Errorf("couldn't pull %s, so the previous version keeps running: %w", image, err)
			}
			return fmt.Errorf("couldn't pull %s: %w", image, err)
		}
	}

	// A namespaced waker must only see its own namespace's projects. One
	// built before namespaces existed lists every project on the engine and
	// stops the idle ones, the real setup's included, so it isn't run.
	if ns := config.Namespace(); ns != "" {
		if label, err := m.docker.ImageLabel(image, config.IdleNamespacesLabel); err != nil || label != "1" {
			return fmt.Errorf("%s predates %s, so its waker would stop idle projects outside namespace %q. Build Dockerfile.idle from this source and set %s to it", image, config.NamespaceEnv, ns, config.IdleImageEnv)
		}
	}

	if exists {
		if err := m.docker.RemoveContainer(IdleContainer(), true); err != nil {
			return fmt.Errorf("failed to replace %s: %w", IdleContainer(), err)
		}
	}

	env := map[string]string{"INGOT_IDLE_TIMEOUT": timeout}
	if ns := config.Namespace(); ns != "" {
		env[config.NamespaceEnv] = ns
	}
	err = m.docker.RunContainer(&docker.ContainerConfig{
		Name:     IdleContainer(),
		Image:    image,
		Detached: true,
		Restart:  "unless-stopped",
		Network:  config.GetNetworkConfig().BridgeName,
		// Docker Desktop maps this path to its VM's socket on macOS and
		// Windows too. Rootless Docker isn't supported yet.
		Volumes:     []string{"/var/run/docker.sock:/var/run/docker.sock"},
		Environment: env,
		Labels:      map[string]string{idleTimeoutLabel: timeout},
	})
	if err != nil {
		if exists {
			// The old waker is gone by now, so say plainly that none runs:
			// sleeping projects show Caddy's empty 502 until one does.
			return fmt.Errorf("removed the old %s, but the new one couldn't start, so none is running: %w", IdleContainer(), err)
		}
		return fmt.Errorf("couldn't start %s: %w", IdleContainer(), err)
	}
	return nil
}

// idleNeedsStart reports whether a refresh should run startIdle, given
// ingot_idle's container (nil when there's none) and whether the proxy runs.
//   - A running waker on another image moves to image.
//   - A missing waker is started while the proxy runs, as `global start`
//     would: it may be gone because an earlier move removed the old one and
//     the new one didn't start, and the warning then says to run refresh.
//   - A stopped waker is left alone: it belongs to paused global services
//     (or was stopped by hand), and the next `global start` moves it.
func idleNeedsStart(info *docker.ContainerInfo, proxyRunning bool, image string) bool {
	if info == nil {
		return proxyRunning
	}
	return info.State == "running" && info.Image != image
}

// refreshIdle brings ingot_idle to this CLI's image, so the waker doesn't
// stay at the old version after `ingot update` (which runs `global refresh`
// through the new binary) until the next `global start`; see idleNeedsStart
// for when. It reports whether it ran one. startIdle keeps the waker's
// timeout (unless INGOT_IDLE_TIMEOUT is set in this shell, as on `global
// start`) and, if the new image can't be pulled, leaves the old waker
// running.
func (m *Manager) refreshIdle(proxyRunning bool) (bool, error) {
	info, err := m.docker.InspectContainer(IdleContainer())
	if errors.Is(err, docker.ErrContainerNotFound) {
		info, err = nil, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to check %s: %w", IdleContainer(), err)
	}
	if !idleNeedsStart(info, proxyRunning, config.IdleImageRef()) {
		return false, nil
	}
	if err := m.startIdle(); err != nil {
		return false, err
	}
	return true, nil
}

// IdleCurrent reports whether no ingot_idle runs an image other than this
// CLI's. An older waker looks projects up by older names.
func (m *Manager) IdleCurrent() (bool, error) {
	info, err := m.docker.InspectContainer(IdleContainer())
	if errors.Is(err, docker.ErrContainerNotFound) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to check %s: %w", IdleContainer(), err)
	}
	return info.State != "running" || info.Image == config.IdleImageRef(), nil
}

// StopIdle stops ingot_idle if it's running and returns its name, so a pause
// can stop it before the projects (otherwise a request arriving mid-pause
// wakes a project that was just stopped) and still resume it afterwards.
func (m *Manager) StopIdle() []string {
	if !m.docker.IsContainerRunning(IdleContainer()) {
		return nil
	}
	if err := m.docker.StopContainer(IdleContainer(), 10); err != nil {
		return nil
	}
	return []string{IdleContainer()}
}

// IdleTimeoutSetting returns the INGOT_IDLE_TIMEOUT ingot_idle was started
// with ("" for its default), and whether the service is running.
func (m *Manager) IdleTimeoutSetting() (string, bool) {
	info, err := m.docker.InspectContainer(IdleContainer())
	if err != nil {
		return "", false
	}
	return info.Labels[idleTimeoutLabel], info.State == "running"
}
