package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	ingotconfig "github.com/aliasproject/ingot/internal/config"
)

// Client provides a high-level interface to Docker operations
type Client struct {
	mu            sync.RWMutex
	dockerPath    string
	composePath   string
	isAvailable   bool
	lastCheckTime time.Time
}

// NewClient creates a new Docker client
func NewClient() (*Client, error) {
	client := &Client{}

	// Find docker binary
	dockerPath, err := exec.LookPath("docker")
	if err != nil {
		return nil, fmt.Errorf("docker not found: %w", err)
	}
	client.dockerPath = dockerPath

	// Find docker compose
	composePath, err := exec.LookPath("docker")
	if err != nil {
		return nil, fmt.Errorf("docker compose not found: %w", err)
	}
	client.composePath = composePath

	// Verify the daemon is reachable. The error already says why not:
	// ErrPermissionDenied or ErrDockerNotRunning.
	if err := client.CheckAvailability(); err != nil {
		return nil, err
	}

	return client, nil
}

// NewClientAt returns a client that runs the docker binary at path, without
// checking the daemon first. For tests, which give it a fake docker
// (internal/docker/dockertest) so they never reach a real engine.
func NewClientAt(path string) *Client {
	return &Client{dockerPath: path, composePath: path}
}

// CheckAvailability verifies that Docker daemon is accessible
func (c *Client) CheckAvailability() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	// Cache availability check for 5 seconds
	if time.Since(c.lastCheckTime) < 5*time.Second && c.isAvailable {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, c.dockerPath, "version", "--format", "json")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		c.isAvailable = false
		return daemonError(err, stderr.String())
	}

	// Verify we got valid JSON response
	var version map[string]interface{}
	if err := json.Unmarshal(output, &version); err != nil {
		c.isAvailable = false
		return fmt.Errorf("invalid docker response: %w", err)
	}

	c.isAvailable = true
	c.lastCheckTime = time.Now()
	return nil
}

// Run executes a docker command without returning output. Stderr is
// captured and folded into the returned error so callers (and the user)
// see *why* docker failed - "exit status 125" on its own hides the real
// cause, e.g. a registry "denied" on pull or "Unable to find image" on run.
func (c *Client) Run(args ...string) error {
	return c.runWithEnv(nil, args...)
}

// runWithEnv is Run with extra KEY=VALUE pairs added to the docker CLI's
// environment, for values that mustn't appear in argv (where `ps` shows them).
func (c *Client) runWithEnv(env []string, args ...string) error {
	if err := c.CheckAvailability(); err != nil {
		return err
	}
	c.labelRunMounts(args)

	cmd := exec.Command(c.dockerPath, args...)
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	cmd.Stdout = io.Discard
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if detail := summarizeStderr(stderr.String()); detail != "" {
			return fmt.Errorf("docker %s failed: %w: %s", args[0], err, detail)
		}
		return fmt.Errorf("docker %s failed: %w", args[0], err)
	}

	return nil
}

// summarizeStderr reduces a docker command's stderr to the meaningful
// lines: the "See 'docker run --help'" boilerplate is dropped, duplicate
// lines collapse, and at most the last three lines survive so an error
// message stays readable.
func summarizeStderr(stderr string) string {
	var lines []string
	seen := map[string]bool{}
	for _, line := range strings.Split(stderr, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || seen[line] {
			continue
		}
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "see 'docker") || strings.HasPrefix(lower, "run 'docker") {
			continue
		}
		// docker often repeats the registry's one-word reason ("denied")
		// as its own final line; drop anything already contained above.
		redundant := false
		for _, kept := range lines {
			if strings.Contains(kept, line) {
				redundant = true
				break
			}
		}
		if redundant {
			continue
		}
		seen[line] = true
		lines = append(lines, line)
	}
	if len(lines) > 3 {
		lines = lines[len(lines)-3:]
	}
	return strings.Join(lines, " | ")
}

// RunWithOutput executes a docker command and returns output
func (c *Client) RunWithOutput(args ...string) (string, error) {
	if err := c.CheckAvailability(); err != nil {
		return "", err
	}
	c.labelRunMounts(args)

	cmd := exec.Command(c.dockerPath, args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("docker %s failed: %w\nOutput: %s", args[0], err, string(output))
	}

	return strings.TrimSpace(string(output)), nil
}

// RunWithInput executes a docker command with input on its stdin and returns
// its output. Use it for secrets, which would show in `ps` as arguments.
func (c *Client) RunWithInput(input string, args ...string) (string, error) {
	if err := c.CheckAvailability(); err != nil {
		return "", err
	}

	cmd := exec.Command(c.dockerPath, args...)
	cmd.Stdin = strings.NewReader(input)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("docker %s failed: %w\nOutput: %s", args[0], err, string(output))
	}

	return strings.TrimSpace(string(output)), nil
}

// RunInteractive executes a docker command with stdin/stdout/stderr attached
func (c *Client) RunInteractive(args ...string) error {
	if err := c.CheckAvailability(); err != nil {
		return err
	}

	cmd := exec.Command(c.dockerPath, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker %s failed: %w", args[0], err)
	}

	return nil
}

// StreamOutput executes a docker command and streams output line by line
func (c *Client) StreamOutput(callback func(string), args ...string) error {
	if err := c.CheckAvailability(); err != nil {
		return err
	}

	cmd := exec.Command(c.dockerPath, args...)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("failed to create stdout pipe: %w", err)
	}

	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("failed to create stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to start command: %w", err)
	}

	var wg sync.WaitGroup

	// Stream stdout
	wg.Add(1)
	go func() {
		defer wg.Done()
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			callback(scanner.Text())
		}
	}()

	// Stream stderr
	wg.Add(1)
	go func() {
		defer wg.Done()
		scanner := bufio.NewScanner(stderr)
		for scanner.Scan() {
			callback(scanner.Text())
		}
	}()

	wg.Wait()

	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("docker %s failed: %w", args[0], err)
	}

	return nil
}

// ContainerInfo holds information about a Docker container
type ContainerInfo struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Image is the reference the container was run with (e.g. a tag) --
	// this stays the same text even after that tag is re-pulled to a new
	// digest, so it's no good for detecting staleness. ImageID is the
	// actual resolved image ID this container is running, which is what
	// changes when the tag moves; compare that against a freshly pulled
	// image's ID (GetImageID) to tell if a running container is stale.
	Image      string            `json:"image"`
	ImageID    string            `json:"image_id"`
	Status     string            `json:"status"`
	State      string            `json:"state"`
	Labels     map[string]string `json:"labels"`
	Ports      []PortMapping     `json:"ports"`
	Networks   []string          `json:"networks"`
	CreatedAt  time.Time         `json:"created_at"`
	StartedAt  time.Time         `json:"started_at"`
	FinishedAt time.Time         `json:"finished_at,omitempty"`
	// RestartCount is how many times Docker's restart policy has restarted
	// the container, and ExitCode its main process's last exit code.
	RestartCount int `json:"restart_count"`
	ExitCode     int `json:"exit_code"`
}

// PortMapping represents a container port mapping
type PortMapping struct {
	ContainerPort string `json:"container_port"`
	HostPort      string `json:"host_port"`
	Protocol      string `json:"protocol"`
}

// InspectContainer returns detailed information about a container
func (c *Client) InspectContainer(name string) (*ContainerInfo, error) {
	output, err := c.RunWithOutput("inspect", name)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no such object") {
			return nil, ErrContainerNotFound
		}
		return nil, err
	}

	var containers []struct {
		ID     string `json:"Id"`
		Name   string `json:"Name"`
		Image  string `json:"Image"` // resolved image ID, distinct from Config.Image below
		Config struct {
			Image  string            `json:"Image"`
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
		State struct {
			Status     string    `json:"Status"`
			Running    bool      `json:"Running"`
			ExitCode   int       `json:"ExitCode"`
			StartedAt  time.Time `json:"StartedAt"`
			FinishedAt time.Time `json:"FinishedAt"`
		} `json:"State"`
		NetworkSettings struct {
			Networks map[string]struct {
				IPAddress string `json:"IPAddress"`
			} `json:"Networks"`
		} `json:"NetworkSettings"`
		// The published ports as configured, which a stopped container
		// keeps (NetworkSettings.Ports is empty until it runs).
		HostConfig struct {
			PortBindings map[string][]struct {
				HostIP   string `json:"HostIp"`
				HostPort string `json:"HostPort"`
			} `json:"PortBindings"`
		} `json:"HostConfig"`
		Created      time.Time `json:"Created"`
		RestartCount int       `json:"RestartCount"`
	}

	if err := json.Unmarshal([]byte(output), &containers); err != nil {
		return nil, fmt.Errorf("failed to parse container info: %w", err)
	}

	if len(containers) == 0 {
		return nil, ErrContainerNotFound
	}

	container := containers[0]
	info := &ContainerInfo{
		ID:        container.ID,
		Name:      strings.TrimPrefix(container.Name, "/"),
		Image:     container.Config.Image,
		ImageID:   container.Image,
		Status:    container.State.Status,
		Labels:    container.Config.Labels,
		CreatedAt: container.Created,
		StartedAt: container.State.StartedAt,

		RestartCount: container.RestartCount,
		ExitCode:     container.State.ExitCode,
	}

	if container.State.Running {
		info.State = "running"
	} else {
		info.State = "stopped"
		info.FinishedAt = container.State.FinishedAt
	}

	// Extract networks
	for name := range container.NetworkSettings.Networks {
		info.Networks = append(info.Networks, name)
	}

	// "3306/tcp" -> container port 3306, protocol tcp. Sorted, because
	// map order would otherwise reorder them between runs.
	for spec, bindings := range container.HostConfig.PortBindings {
		containerPort, protocol, _ := strings.Cut(spec, "/")
		for _, b := range bindings {
			info.Ports = append(info.Ports, PortMapping{
				ContainerPort: containerPort,
				HostPort:      b.HostPort,
				Protocol:      protocol,
			})
		}
	}
	sort.Slice(info.Ports, func(i, j int) bool {
		if info.Ports[i].ContainerPort != info.Ports[j].ContainerPort {
			return info.Ports[i].ContainerPort < info.Ports[j].ContainerPort
		}
		return info.Ports[i].HostPort < info.Ports[j].HostPort
	})

	return info, nil
}

// GetContainerIP returns the IP address of a container on the specified network.
// If networkName is empty, it returns the IP on the first network found.
func (c *Client) GetContainerIP(containerName, networkName string) (string, error) {
	output, err := c.RunWithOutput("inspect", containerName)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no such object") {
			return "", ErrContainerNotFound
		}
		return "", err
	}

	var containers []struct {
		NetworkSettings struct {
			Networks map[string]struct {
				IPAddress string `json:"IPAddress"`
			} `json:"Networks"`
		} `json:"NetworkSettings"`
	}

	if err := json.Unmarshal([]byte(output), &containers); err != nil {
		return "", fmt.Errorf("failed to parse container info: %w", err)
	}

	if len(containers) == 0 {
		return "", ErrContainerNotFound
	}

	networks := containers[0].NetworkSettings.Networks

	if networkName != "" {
		if net, ok := networks[networkName]; ok && net.IPAddress != "" {
			return net.IPAddress, nil
		}
		return "", fmt.Errorf("container %q has no IP on network %q", containerName, networkName)
	}

	// Return the first available IP
	for _, net := range networks {
		if net.IPAddress != "" {
			return net.IPAddress, nil
		}
	}

	return "", fmt.Errorf("container %q has no IP address on any network", containerName)
}

// ContainerExists checks if a container exists
func (c *Client) ContainerExists(name string) bool {
	_, err := c.InspectContainer(name)
	return err == nil
}

// IsContainerRunning checks if a container is running
func (c *Client) IsContainerRunning(name string) bool {
	info, err := c.InspectContainer(name)
	if err != nil {
		return false
	}
	return info.State == "running"
}

// StartContainer starts a stopped container
func (c *Client) StartContainer(name string) error {
	if !c.ContainerExists(name) {
		return ErrContainerNotFound
	}

	if c.IsContainerRunning(name) {
		return nil // Already running
	}

	return c.Run("start", name)
}

// StopContainer stops a running container
func (c *Client) StopContainer(name string, timeout int) error {
	if !c.ContainerExists(name) {
		return ErrContainerNotFound
	}

	if !c.IsContainerRunning(name) {
		return nil // Already stopped
	}

	args := []string{"stop"}
	if timeout > 0 {
		args = append(args, "-t", fmt.Sprintf("%d", timeout))
	}
	args = append(args, name)

	return c.Run(args...)
}

// RemoveContainer removes a container
func (c *Client) RemoveContainer(name string, force bool) error {
	if !c.ContainerExists(name) {
		return nil // Already removed
	}

	args := []string{"rm"}
	if force {
		args = append(args, "-f")
	}
	args = append(args, name)

	return c.Run(args...)
}

// RenameContainer renames a container. A running one keeps running.
func (c *Client) RenameContainer(from, to string) error {
	return c.Run("rename", from, to)
}

// LogTail returns the last lines of a container's log (stdout and stderr
// together), or "" if they can't be read.
func (c *Client) LogTail(name string, lines int) string {
	out, err := c.RunWithOutput("logs", "--tail", fmt.Sprintf("%d", lines), name)
	if err != nil {
		return ""
	}
	return out
}

// ForceRemoveContainer forcefully removes a container, ignoring errors if it doesn't exist
func (c *Client) ForceRemoveContainer(name string) error {
	// Always attempt force removal, don't check if exists first
	// This ensures we try to clean up even partially created containers
	return c.Run("rm", "-f", name)
}

// NetworkExists reports whether a Docker network with this name exists.
func (c *Client) NetworkExists(name string) bool {
	return c.Run("network", "inspect", name) == nil
}

// VolumeExists reports whether a Docker volume with this name exists.
func (c *Client) VolumeExists(name string) bool {
	return c.Run("volume", "inspect", name) == nil
}

// ImageExists reports whether an image reference is present locally.
func (c *Client) ImageExists(image string) bool {
	_, err := c.GetImageID(image)
	return err == nil
}

// CheckRegistryAccess verifies Docker can read the given image from its
// registry, with whatever credentials Docker has stored, without downloading
// it (a manifest fetch is a few KB).
func (c *Client) CheckRegistryAccess(image string) error {
	if err := c.CheckAvailability(); err != nil {
		return err
	}
	cmd := exec.Command(c.dockerPath, "manifest", "inspect", image)
	cmd.Stdout = io.Discard
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if detail := summarizeStderr(stderr.String()); detail != "" {
			return fmt.Errorf("%s", detail)
		}
		return err
	}
	return nil
}

// ServerVersion returns the Docker daemon version string.
func (c *Client) ServerVersion() (string, error) {
	return c.RunWithOutput("version", "--format", "{{.Server.Version}}")
}

// ComposeVersion returns the docker compose plugin version, or an error if
// the plugin is not installed (global services are a compose project).
func (c *Client) ComposeVersion() (string, error) {
	return c.RunWithOutput("compose", "version", "--short")
}

// Path returns the docker binary being used.
func (c *Client) Path() string {
	return c.dockerPath
}

// CreateNetwork creates a Docker network
func (c *Client) CreateNetwork(name string, options ...string) error {
	// Check if network already exists
	if err := c.Run("network", "inspect", name); err == nil {
		return nil // Network already exists
	}

	args := []string{"network", "create"}
	for key, value := range ingotconfig.NamespaceLabels() {
		args = append(args, "--label", key+"="+value)
	}
	args = append(args, options...)
	args = append(args, name)

	return c.Run(args...)
}

// RemoveNetwork removes a Docker network
func (c *Client) RemoveNetwork(name string) error {
	return c.Run("network", "rm", name)
}

// CreateVolume creates a Docker volume
func (c *Client) CreateVolume(name string) error {
	// Check if volume already exists
	if err := c.Run("volume", "inspect", name); err == nil {
		return nil // Volume already exists
	}

	args := []string{"volume", "create"}
	for key, value := range ingotconfig.NamespaceLabels() {
		args = append(args, "--label", key+"="+value)
	}
	return c.Run(append(args, name)...)
}

// ListVolumes returns the names of the volumes matching a `docker volume ls`
// filter (e.g. "name=ingot_"), or every volume when filter is empty. Only
// volumes in this Ingot's namespace are returned (config.Owns): every caller
// acts on what it finds, and must never reach another namespace's.
func (c *Client) ListVolumes(filter string) ([]string, error) {
	args := []string{"volume", "ls", "--format", "{{.Name}}"}
	if filter != "" {
		args = append(args, "--filter", filter)
	}

	output, err := c.RunWithOutput(args...)
	if err != nil {
		return nil, err
	}

	if output == "" {
		return []string{}, nil
	}

	return ownedNames(output), nil
}

// labelVolumes creates, with the namespace label, each named volume in
// mounts ("name:/path[:ro]") that this namespace owns and that doesn't exist
// yet. Docker would otherwise create it on first mount with no labels. A
// no-op without a namespace, so un-namespaced runs make no extra calls.
func (c *Client) labelVolumes(mounts ...string) {
	if ingotconfig.Namespace() == "" {
		return
	}
	for _, mount := range mounts {
		name, _, _ := strings.Cut(mount, ":")
		if ingotconfig.Owns(name) {
			c.CreateVolume(name)
		}
	}
}

// labelRunMounts runs labelVolumes on the -v mounts of a `docker run`.
func (c *Client) labelRunMounts(args []string) {
	if len(args) == 0 || args[0] != "run" || ingotconfig.Namespace() == "" {
		return
	}
	for i := 1; i+1 < len(args); i++ {
		if args[i] == "-v" {
			c.labelVolumes(args[i+1])
		}
	}
}

// ownedNames splits `docker ... --format {{.Name}}` output into names and
// keeps the ones this Ingot's namespace owns.
func ownedNames(output string) []string {
	names := []string{}
	for _, name := range strings.Split(output, "\n") {
		if ingotconfig.Owns(name) {
			names = append(names, name)
		}
	}
	return names
}

// RemoveVolume removes a Docker volume
func (c *Client) RemoveVolume(name string) error {
	return c.Run("volume", "rm", name)
}

// RunContainer runs a new container with the specified configuration
func (c *Client) RunContainer(config *ContainerConfig) error {
	args := []string{"run"}

	if config.Detached {
		args = append(args, "-d")
	}

	if config.Name != "" {
		args = append(args, "--name", config.Name)
	}

	if config.Restart != "" {
		args = append(args, "--restart", config.Restart)
	}

	if config.Network != "" {
		args = append(args, "--network", config.Network)
	}

	if config.Platform != "" {
		args = append(args, "--platform", config.Platform)
	}

	if config.User != "" {
		args = append(args, "--user", config.User)
	}

	// Add volumes (Run creates a namespace's missing ones with the label)
	for _, volume := range config.Volumes {
		args = append(args, "-v", volume)
	}

	// Add ports
	for _, port := range config.Ports {
		args = append(args, "-p", port)
	}

	// Add environment variables
	for key, value := range config.Environment {
		args = append(args, "-e", fmt.Sprintf("%s=%s", key, value))
	}

	// Add labels, and mark the container with this Ingot's namespace
	// (none without one).
	for key, value := range config.Labels {
		args = append(args, "--label", fmt.Sprintf("%s=%s", key, value))
	}
	for key, value := range ingotconfig.NamespaceLabels() {
		if _, set := config.Labels[key]; !set {
			args = append(args, "--label", fmt.Sprintf("%s=%s", key, value))
		}
	}

	// Add DNS servers
	for _, dns := range config.DNS {
		args = append(args, "--dns", dns)
	}

	args = append(args, config.Image)

	// Add command if specified
	if len(config.Command) > 0 {
		args = append(args, config.Command...)
	}

	return c.Run(args...)
}

// ContainerConfig holds configuration for running a container
type ContainerConfig struct {
	Name     string
	Image    string
	Detached bool
	Restart  string
	Network  string
	Platform string
	// User overrides the image's default USER, as "uid:gid". Leave empty to
	// use whatever the image itself specifies.
	User        string
	Volumes     []string
	Ports       []string
	Environment map[string]string
	Labels      map[string]string
	DNS         []string
	Command     []string
}

// Compose runs docker compose with the provided compose content
func (c *Client) Compose(composeContent string, args ...string) error {
	cmd := exec.Command(c.dockerPath, append([]string{"compose", "-f", "-"}, args...)...)
	cmd.Stdin = strings.NewReader(composeContent)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker compose failed: %w", err)
	}

	return nil
}

// ListContainers lists containers matching the filter. Only containers in
// this Ingot's namespace are returned (config.Owns): callers stop, rename and
// remove what they find, and a test run must never reach the real setup's
// containers, nor the real setup a test run's.
func (c *Client) ListContainers(filter string) ([]string, error) {
	args := []string{"ps", "-a", "--format", "{{.Names}}"}
	if filter != "" {
		args = append(args, "--filter", filter)
	}

	output, err := c.RunWithOutput(args...)
	if err != nil {
		return nil, err
	}

	if output == "" {
		return []string{}, nil
	}

	return ownedNames(output), nil
}

// PullImage pulls a Docker image
func (c *Client) PullImage(image string, callback func(string)) error {
	if callback != nil {
		return c.StreamOutput(callback, "pull", image)
	}
	return c.Run("pull", image)
}

// ImageLabel returns the value of one label on a local image, "" when the
// image doesn't carry it.
func (c *Client) ImageLabel(image, label string) (string, error) {
	return c.RunWithOutput("image", "inspect", image, "--format", fmt.Sprintf("{{index .Config.Labels %q}}", label))
}

// GetImageID returns the local image ID (sha256:...) that a reference
// currently resolves to. Call this after PullImage to compare against a
// running container's ContainerInfo.ImageID and detect whether the tag has
// moved since that container was created.
func (c *Client) GetImageID(image string) (string, error) {
	return c.RunWithOutput("image", "inspect", image, "--format", "{{.Id}}")
}

// BuildConfig holds configuration for building a Docker image from a Dockerfile
type BuildConfig struct {
	Tag            string            // image tag to build, e.g. "local/myproject:latest"
	DockerfilePath string            // path to the Dockerfile
	Context        string            // build context directory
	BuildArgs      map[string]string // values for ARGs the Dockerfile declares with no default
	SecretArgs     map[string]string // like BuildArgs, but passed through the CLI's environment, not argv
}

// BuildImage builds a Docker image from a Dockerfile, for projects that choose
// a custom build instead of a prebuilt image (see project.Manager.createContainer).
func (c *Client) BuildImage(cfg *BuildConfig) error {
	args, env := buildCommand(cfg)
	return c.runWithEnv(env, args...)
}

// buildCommand returns BuildImage's docker arguments and extra environment.
// A secret arg is passed as a bare `--build-arg KEY`, which docker build
// reads from its own environment, so the value never shows up in `ps`.
func buildCommand(cfg *BuildConfig) (args, env []string) {
	args = []string{"build", "-f", cfg.DockerfilePath, "-t", cfg.Tag}
	for _, key := range slices.Sorted(maps.Keys(cfg.BuildArgs)) {
		args = append(args, "--build-arg", key+"="+cfg.BuildArgs[key])
	}
	for _, key := range slices.Sorted(maps.Keys(cfg.SecretArgs)) {
		args = append(args, "--build-arg", key)
		env = append(env, key+"="+cfg.SecretArgs[key])
	}
	return append(args, cfg.Context), env
}

// ExecCommand executes a command in a running container.
// user is an optional "uid:gid" string (e.g. "1000:1000"); pass "" to use the
// container's default user (root for most images).
func (c *Client) ExecCommand(container string, interactive bool, user string, command ...string) error {
	args := []string{"exec"}

	if user != "" {
		args = append(args, "--user", user)
	}

	args = append(args, container)
	args = append(args, command...)

	if interactive {
		// Use -it flags for full TTY support (shell sessions)
		fullArgs := []string{"exec"}
		if user != "" {
			fullArgs = append(fullArgs, "--user", user)
		}
		fullArgs = append(fullArgs, "-it")
		fullArgs = append(fullArgs, container)
		fullArgs = append(fullArgs, command...)
		return c.RunInteractive(fullArgs...)
	}

	// Non-interactive: no TTY, but still show output
	if err := c.CheckAvailability(); err != nil {
		return err
	}

	cmd := exec.Command(c.dockerPath, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker exec failed: %w", err)
	}

	return nil
}

// CopyToContainer copies data to a container
func (c *Client) CopyToContainer(container, destination string, data []byte) error {
	cmd := exec.Command(c.dockerPath, "exec", "-i", container, "tee", destination)
	cmd.Stdin = bytes.NewReader(data)

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("failed to copy to container: %w", err)
	}

	return nil
}

// WriteFileToVolume writes data to a file inside a named Docker volume, using a
// throwaway container. The volume is created automatically by the mount if it
// doesn't already exist, and so are any parent directories in filePath.
func (c *Client) WriteFileToVolume(volumeName, filePath string, data []byte) error {
	c.labelVolumes(volumeName) // it runs docker directly, not through Run
	target := "/state/" + filePath
	cmd := exec.Command(c.dockerPath, "run", "--rm", "-i",
		"-v", volumeName+":/state",
		"alpine:latest",
		"sh", "-c", fmt.Sprintf("mkdir -p \"$(dirname %q)\" && cat > %q", target, target),
	)
	cmd.Stdin = bytes.NewReader(data)

	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("failed to write file to volume: %w\nOutput: %s", err, string(output))
	}

	return nil
}

// ReadFileFromVolume reads a file from inside a named Docker volume, using a
// throwaway container. Returns ErrFileNotFound if the file (or volume) doesn't exist.
func (c *Client) ReadFileFromVolume(volumeName, filePath string) (string, error) {
	output, err := c.RunWithOutput("run", "--rm",
		"-v", volumeName+":/state",
		"alpine:latest",
		"cat", "/state/"+filePath,
	)
	if err != nil {
		if strings.Contains(err.Error(), "No such file or directory") {
			return "", ErrFileNotFound
		}
		return "", err
	}

	return output, nil
}

// ListVolumeFiles returns the names of files at the root of a named Docker
// volume whose names match a shell glob (e.g. "*.share.caddyfile"), using a
// throwaway container. A glob with no matches returns an empty slice.
func (c *Client) ListVolumeFiles(volumeName, glob string) ([]string, error) {
	output, err := c.RunWithOutput("run", "--rm",
		"-v", volumeName+":/state",
		"alpine:latest",
		"sh", "-c", fmt.Sprintf("cd /state && for f in %s; do [ -f \"$f\" ] && echo \"$f\"; done; true", glob),
	)
	if err != nil {
		return nil, err
	}

	if output == "" {
		return []string{}, nil
	}

	return strings.Split(output, "\n"), nil
}

// RemoveFileFromVolume deletes a file from inside a named Docker volume, using
// a throwaway container. A file that doesn't exist is not an error.
func (c *Client) RemoveFileFromVolume(volumeName, filePath string) error {
	return c.Run("run", "--rm",
		"-v", volumeName+":/state",
		"alpine:latest",
		"rm", "-f", "/state/"+filePath,
	)
}

// Errors
var (
	ErrContainerNotFound = fmt.Errorf("container not found")
	ErrDockerNotRunning  = fmt.Errorf("docker daemon is not running")
	ErrFileNotFound      = fmt.Errorf("file not found")

	// ErrPermissionDenied means the daemon's socket exists but this user
	// can't open it, typically because they aren't in the docker group.
	// The daemon itself may be fine, so this must not be reported as "not
	// running".
	ErrPermissionDenied = errors.New("permission denied connecting to the docker socket")
)

// daemonError classifies a failed daemon check from the docker CLI's
// stderr: a permission error on a unix socket becomes ErrPermissionDenied,
// anything else (missing socket, refused connection, timeout) becomes
// ErrDockerNotRunning. Both "permission denied" and the unix:// socket
// must be on the same line: an ssh:// DOCKER_HOST failing with
// "Permission denied (publickey)", or an unreadable ~/.docker/config.json
// warning next to a missing socket, doesn't get socket advice. The CLI's
// own message is kept as detail, since it names the socket it tried.
func daemonError(err error, stderr string) error {
	kind := ErrDockerNotRunning
	for _, line := range strings.Split(strings.ToLower(stderr), "\n") {
		if strings.Contains(line, "permission denied") && strings.Contains(line, "unix://") {
			kind = ErrPermissionDenied
			break
		}
	}
	if detail := summarizeStderr(stderr); detail != "" {
		return fmt.Errorf("%w: %s", kind, detail)
	}
	return fmt.Errorf("%w: %v", kind, err)
}

// SocketFromError returns the unix socket path named in a docker CLI
// error such as "permission denied while trying to connect to the docker
// API at unix:///var/run/docker.sock", or "" if there isn't one.
func SocketFromError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	i := strings.Index(msg, "unix://")
	if i < 0 {
		return ""
	}
	path := msg[i+len("unix://"):]
	if j := strings.IndexAny(path, " \t\n;|,\"'"); j >= 0 {
		path = path[:j]
	}
	// Sentence punctuation, as in "...docker.sock. Is the docker daemon
	// running?", isn't part of the path.
	return strings.TrimRight(path, ".:")
}
