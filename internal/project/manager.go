package project

import (
	"fmt"
	"maps"
	"os"
	"os/user"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aliasproject/ingot/internal/config"
	"github.com/aliasproject/ingot/internal/docker"
	"github.com/aliasproject/ingot/internal/idle"
	"github.com/aliasproject/ingot/internal/utils"
)

// Manager handles project operations
type Manager struct {
	docker *docker.Client
	config *config.Config
	mu     sync.RWMutex

	// requestedName is `ingot start --name` (UseName); empty otherwise.
	requestedName string
}

// NewManager creates a new project manager
func NewManager(dockerClient *docker.Client) *Manager {
	return &Manager{
		docker: dockerClient,
		config: config.Get(),
	}
}

// Project represents a Ingot project
type Project struct {
	Name       string
	Path       string
	PHPVersion string
	ServerRoot string
	Status     string
	Container  string
	// URL is the https address. A project may be served over HTTP only
	// (`ingot cert remove`), which its vhost records, not its container:
	// commands.Handler.setAddresses corrects it before it's shown.
	URL       string
	CreatedAt time.Time
	UpdatedAt time.Time

	// Image selection - mirrors production Alios's container_config vocabulary
	// (image_type/custom_image_source/etc, see app/Actions/Site/CreateApplication.php
	// in the Alios platform repo), expressed as container labels instead of a
	// database row since this CLI has no persisted config of its own.
	ImageType      string            // "prebuilt" (default) or "custom"
	ImageSource    string            // "pull" or "build", only meaningful when ImageType == "custom"
	ImageURL       string            // only meaningful when ImageSource == "pull"
	DockerfilePath string            // only meaningful when ImageSource == "build"; default "Dockerfile"
	BuildContext   string            // only meaningful when ImageSource == "build"; default "."
	BuildArgs      map[string]string // only meaningful when ImageSource == "build"; values for the Dockerfile's no-default ARGs
	Framework      string            // "" or "wordpress"; detected from the project directory

	// Runtime is what the app runs on: RuntimePHP (also what "" means, for
	// projects created before runtimes existed) or RuntimeLaravelRust.
	// Detected on first start and stored in the ingot.project.runtime
	// label. It decides the prebuilt image, the infra env vars and which
	// settings apply: PHPVersion and ServerRoot mean nothing to a Laravel
	// for Rust app.
	Runtime string

	// Env holds user-supplied env vars for the container, managed with
	// `ingot env set/unset` and stored in the ingot.project.env label. This
	// is how a project gets config into its container the same way
	// production supplies it (plain KEY=VALUE vars on `docker run`, see
	// RunDockerContainer's buildEnvironmentVariables in the Alios platform
	// repo). Ingot deliberately does not read the project's own .env: the
	// project directory is bind-mounted, so an app that reads .env itself
	// (Laravel, etc.) already sees edits instantly, and injecting the same
	// keys as real env vars would only shadow the file with a stale copy
	// until the next restart.
	Env map[string]string

	// Idle is the project's scale-to-zero setting, from the
	// ingot.project.idle label (`ingot idle`): "" for the global
	// INGOT_IDLE_TIMEOUT, "off" to never stop it, or its own timeout.
	Idle string

	// Port is the port an app project (RuntimeApp) listens on, from the
	// ingot.project.port label (`ingot port`). Empty means DefaultPort; see
	// AppPort, which every reader should use.
	Port string

	// Mount is how an app's folder (or a Laravel for Rust app's, on its own
	// image) reaches its container, from the
	// ingot.project.mount label (`ingot mount`): MountNone, MountWorkdir or
	// an absolute path. Empty means DefaultMountPath; see MountSetting,
	// which every reader should use.
	Mount string

	// rebuildImage makes createContainer build a Dockerfile project's image
	// even though one already exists (Rebuild, ChangeImage). Other recreates
	// (env, idle, PHP version, server root) reuse it, so they never prompt
	// for a secret build arg after the old container is gone.
	rebuildImage bool
	// buildArgValues, when set, are the build-arg values to build with,
	// collected before the old container was removed.
	buildArgValues map[string]string
}

// ImageChoice carries a project's first-init image and framework selection
// through Start into createContainer. Every field is optional: an empty field
// leaves whatever is already stored on the project (read from its container
// labels, or the defaults GetCurrentProject applies for a brand-new project)
// untouched. Callers only need to populate this when proj.Status ==
// "not initialized" - handleStart's prompts run once, the same way the
// PHP-version and server-root prompts already do.
type ImageChoice struct {
	ImageType      string
	ImageSource    string
	ImageURL       string
	DockerfilePath string
	BuildContext   string
	BuildArgs      map[string]string
	Framework      string
	Runtime        string
	Port           string
	Mount          string
}

// GetCurrentProject returns the current project based on working directory
func (m *Manager) GetCurrentProject() (*Project, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("failed to get current directory: %w", err)
	}

	found, labelled, err := m.projectNameAt(cwd)
	if err != nil {
		return nil, err
	}
	name, err := resolveProjectName(found, labelled, m.requestedName)
	if err != nil {
		return nil, err
	}
	container, info, err := m.findContainer(name)
	if err == nil && !labelled {
		// The container named for this folder wasn't started from it.
		if owner := otherFolder(info.Labels[pathLabel], cwd, name != found); owner != "" {
			return nil, fmt.Errorf("'%s' is the project in %s. Remove it there first ('ingot remove'), or give this folder's project another name ('ingot start --name <name>')", name, owner)
		}
	}
	if err != nil {
		if err == docker.ErrContainerNotFound {
			return &Project{
				Name:           name,
				Path:           cwd,
				ServerRoot:     "public", // default for new projects
				Status:         "not initialized",
				Container:      container,
				ImageType:      "prebuilt",
				DockerfilePath: "Dockerfile",
				BuildContext:   ".",
				Runtime:        DetectRuntime(cwd),
			}, nil
		}
		return nil, err
	}

	// Get configuration from Docker labels
	runtime := info.Labels[runtimeLabel]
	if runtime == "" {
		runtime = RuntimePHP
	}

	phpVersion := info.Labels["ingot.project.php_version"]
	if phpVersion == "" && runtime == RuntimePHP {
		phpVersion = config.DefaultPHPVersion
	}

	serverRoot := info.Labels["ingot.project.server_root"]
	if serverRoot == "" {
		serverRoot = "public" // default
	}

	imageType := info.Labels["ingot.project.image_type"]
	if imageType == "" {
		imageType = "prebuilt"
	}

	dockerfilePath := info.Labels["ingot.project.dockerfile_path"]
	if dockerfilePath == "" {
		dockerfilePath = "Dockerfile"
	}

	buildContext := info.Labels["ingot.project.build_context"]
	if buildContext == "" {
		buildContext = "."
	}

	buildArgs := parseBuildArgs(info.Labels["ingot.project.build_args"])
	env := parseEnv(info.Labels[envLabel])

	status := "stopped"
	if info.State == "running" {
		status = "running"
	}

	return &Project{
		Name:           name,
		Path:           cwd,
		PHPVersion:     phpVersion,
		ServerRoot:     serverRoot,
		Status:         status,
		Container:      container,
		URL:            config.Get().SiteURL(name, true),
		CreatedAt:      info.CreatedAt,
		UpdatedAt:      info.StartedAt,
		ImageType:      imageType,
		ImageSource:    info.Labels["ingot.project.image_source"],
		ImageURL:       info.Labels["ingot.project.image_url"],
		DockerfilePath: dockerfilePath,
		BuildContext:   buildContext,
		BuildArgs:      buildArgs,
		Framework:      info.Labels["ingot.project.framework"],
		Runtime:        runtime,
		Env:            env,
		Idle:           info.Labels[idle.IdleLabel],
		Port:           info.Labels[idle.PortLabel],
		Mount:          info.Labels[mountLabel],
	}, nil
}

// serializeBuildArgs/parseBuildArgs round-trip build-arg values through a
// single Docker label as comma-separated KEY=VALUE pairs, the same way every
// other piece of project state here lives in labels instead of a config
// file. Values containing a comma aren't supported by this simple encoding.
// Secret-looking args (IsSecretBuildArg) are stored as a bare KEY, because
// anything with Docker access can read labels; resolveBuildArgs fills their
// values back in at build time.
func serializeBuildArgs(args map[string]string) string {
	if len(args) == 0 {
		return ""
	}
	pairs := make([]string, 0, len(args))
	for _, key := range slices.Sorted(maps.Keys(args)) {
		if IsSecretBuildArg(key) {
			pairs = append(pairs, key)
		} else {
			pairs = append(pairs, key+"="+args[key])
		}
	}
	return strings.Join(pairs, ",")
}

// parseBuildArgs returns secret args with an empty value. Labels written
// before ALI-837 still carry KEY=VALUE for them; that value is ignored
// rather than reused, because the fix for a leaked label is to rotate the
// credential, which makes the stored one useless. The next build asks for
// it, and the next recreate rewrites the label without it.
func parseBuildArgs(encoded string) map[string]string {
	if encoded == "" {
		return nil
	}
	args := make(map[string]string)
	for _, pair := range strings.Split(encoded, ",") {
		key, value, found := strings.Cut(pair, "=")
		switch {
		case !buildArgNameRe.MatchString(key):
			// The tail of a value that contained a comma (e.g. a JSON
			// COMPOSER_AUTH), not an arg: skip it, so no piece of a
			// secret becomes a plain arg.
		case IsSecretBuildArg(key):
			args[key] = ""
		case found:
			args[key] = value
		}
	}
	return args
}

var buildArgNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// StoredSecretBuildArgs returns the secret build args whose values a
// container's labels still hold, from versions before ALI-837. For doctor.
func StoredSecretBuildArgs(labels map[string]string) []string {
	var keys []string
	for _, pair := range strings.Split(labels["ingot.project.build_args"], ",") {
		key, value, _ := strings.Cut(pair, "=")
		if value != "" && IsSecretBuildArg(key) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

// BuildArgEnvPrefix names the env vars secret build-arg values are read
// from, e.g. INGOT_BUILD_ARG_GITHUB_TOKEN. It's prefixed rather than the
// bare KEY, so a GITHUB_TOKEN exported for something else (the self-updater,
// say) is never fed to a build without being asked for.
const BuildArgEnvPrefix = "INGOT_BUILD_ARG_"

// SecretBuildArgFromEnv returns INGOT_BUILD_ARG_<KEY>, or "". The key is
// upper-cased, since IsSecretBuildArg matches names in any case.
func SecretBuildArgFromEnv(key string) string {
	value, _ := SecretBuildArgEnv(key)
	return value
}

// SecretBuildArgEnv is SecretBuildArgFromEnv, with whether the variable is
// set at all: set but empty means "build without it".
func SecretBuildArgEnv(key string) (string, bool) {
	return os.LookupEnv(BuildArgEnvPrefix + strings.ToUpper(key))
}

// resolveBuildArgs fills in secret build args that have no value (because
// the label only kept their names) from INGOT_BUILD_ARG_<KEY>, or else by
// asking, the same way promptForBuildArgs did when the project was first set
// up. A blank answer builds without the arg, with a warning. Without a
// terminal it fails, naming the variable to set.
func resolveBuildArgs(args map[string]string) (map[string]string, error) {
	resolved := make(map[string]string, len(args))
	for _, key := range slices.Sorted(maps.Keys(args)) {
		value := args[key]
		if value == "" && IsSecretBuildArg(key) {
			var set bool
			value, set = SecretBuildArgEnv(key)
			if value == "" && !set {
				var err error
				env := BuildArgEnvPrefix + strings.ToUpper(key)
				value, err = utils.Ask(fmt.Sprintf("  %s for the image build (not saved; set %s to skip this prompt): ", key, env), env+"=<value> in the environment (empty to build without it)")
				if err != nil {
					return nil, err
				}
			}
			if value == "" {
				fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Building without %s\n", key)
			}
		}
		if value != "" {
			resolved[key] = value
		}
	}
	return resolved, nil
}

// splitBuildArgs separates secret build args, which docker.Client.BuildImage
// passes through the docker CLI's environment to keep them out of argv, from
// the rest, which stay on the command line so a plain arg named e.g.
// DOCKER_HOST can't change how the CLI itself behaves.
func splitBuildArgs(args map[string]string) (plain, secret map[string]string) {
	for key, value := range args {
		target := &plain
		if IsSecretBuildArg(key) {
			target = &secret
		}
		if *target == nil {
			*target = make(map[string]string)
		}
		(*target)[key] = value
	}
	return plain, secret
}

// Initialize creates a new project in the current directory
func (m *Manager) Initialize(phpVersion string) error {
	project, err := m.GetCurrentProject()
	if err != nil {
		return err
	}

	if project.Status != "not initialized" {
		return fmt.Errorf("project already initialized")
	}

	// No project configuration to save - everything is stored in Docker labels

	return nil
}

// Start starts the project container with optional PHP version, server root,
// and (first-init only) image/framework choice. See ImageChoice's doc comment
// - pass ImageChoice{} when the project is already initialized.
func (m *Manager) Start(phpVersion string, imageChoice ImageChoice, serverRoot ...string) error {
	project, err := m.GetCurrentProject()
	if err != nil {
		return err
	}

	if imageChoice.Runtime != "" {
		project.Runtime = imageChoice.Runtime
	}

	// Determine PHP version to use. Only PHP projects have one: for any
	// other runtime it stays empty, so the version check below never sees
	// a change.
	var desiredPHPVersion string
	if !project.IsPHP() {
		desiredPHPVersion = ""
	} else if phpVersion != "" {
		desiredPHPVersion = phpVersion
	} else {
		// Use current project's version or default
		desiredPHPVersion = project.PHPVersion
		if desiredPHPVersion == "" {
			desiredPHPVersion = m.config.DefaultPHPVersion
		}
	}

	// Determine server root to use
	var desiredServerRoot string
	if len(serverRoot) > 0 && serverRoot[0] != "" {
		desiredServerRoot = serverRoot[0]
	} else {
		// Use current project's server root or default
		desiredServerRoot = project.ServerRoot
		if desiredServerRoot == "" {
			desiredServerRoot = "public" // default
		}
	}

	// Apply any first-init image/framework choice on top of what's already
	// stored (or defaulted) on the project. Empty fields leave the existing
	// value alone, so this is a no-op for an already-initialized project.
	if imageChoice.ImageType != "" {
		project.ImageType = imageChoice.ImageType
	}
	if imageChoice.ImageSource != "" {
		project.ImageSource = imageChoice.ImageSource
	}
	if imageChoice.ImageURL != "" {
		project.ImageURL = imageChoice.ImageURL
	}
	if imageChoice.DockerfilePath != "" {
		project.DockerfilePath = imageChoice.DockerfilePath
	}
	if imageChoice.BuildContext != "" {
		project.BuildContext = imageChoice.BuildContext
	}
	if len(imageChoice.BuildArgs) > 0 {
		project.BuildArgs = imageChoice.BuildArgs
	}
	if imageChoice.Framework != "" {
		project.Framework = imageChoice.Framework
	}
	if imageChoice.Port != "" {
		project.Port = imageChoice.Port
	}
	if imageChoice.Mount != "" {
		project.Mount = imageChoice.Mount
	}

	// Check if container exists
	if m.docker.ContainerExists(project.Container) {
		// Check if the existing container's PHP version is still current.
		// Env var changes never surface here: `ingot env set/unset` recreates
		// the container itself (Docker has no way to patch env vars into a
		// running one, and neither does production's RunAndSwapContainer).
		info, err := m.docker.InspectContainer(project.Container)
		if err == nil {
			existingVersion := info.Labels["ingot.project.php_version"]
			versionChanged := existingVersion != "" && existingVersion != desiredPHPVersion

			// Only worth a registry round-trip when nothing else already
			// forces a recreate -- resolveImage builds the prebuilt tag off
			// project.PHPVersion, so this must run with the version this
			// start actually committed to, not whatever was on disk before.
			stale := false
			if !versionChanged {
				project.PHPVersion = desiredPHPVersion
				stale = m.imageIsStale(project, info)
			}

			if versionChanged || stale {
				var reasons []string
				if versionChanged {
					reasons = append(reasons, "PHP version changed")
				}
				if stale {
					reasons = append(reasons, "a newer image is available")
				}
				fmt.Printf(utils.Colorize("[RESTARTING]", utils.ColorCyan)+" %s, recreating container...\n", strings.Join(reasons, " and "))
				project.PHPVersion = desiredPHPVersion
				if err := m.replace(project, true); err != nil {
					return fmt.Errorf("failed to recreate container: %w", err)
				}
				return nil
			}
		}

		// Start existing container
		if err := m.docker.StartContainer(project.Container); err != nil {
			return fmt.Errorf("failed to start container: %w", err)
		}
	} else {
		// Create new container. Build fresh: a local/<name> image left over
		// from a removed project may predate this Dockerfile.
		project.PHPVersion = desiredPHPVersion
		project.ServerRoot = desiredServerRoot
		project.rebuildImage = true
		if err := m.createContainer(project); err != nil {
			// Clean up any partially created container on failure
			cleanupErr := m.docker.RemoveContainer(project.Container, true)
			if cleanupErr != nil {
				// Log but don't fail on cleanup error
				fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Failed to cleanup container after creation failure: %v\n", cleanupErr)
			}
			return fmt.Errorf("failed to create container: %w", err)
		}
	}

	return nil
}

// Rebuild forces the current project's container to be recreated from a
// freshly resolved image, regardless of whether Start would otherwise
// notice anything changed. Start's own staleness check (imageIsStale) only
// covers registry-backed images -- a local Dockerfile build has no upstream
// tag to compare against, so editing one and running "start" again would
// otherwise keep the old container running forever. This is the deliberate,
// on-demand escape hatch for that case (and works the same way for the
// other image types too).
func (m *Manager) Rebuild() error {
	project, err := m.GetCurrentProject()
	if err != nil {
		return err
	}

	if project.Status == "not initialized" {
		return fmt.Errorf("no project to rebuild")
	}

	project.rebuildImage = true
	fmt.Printf(utils.Colorize("[REBUILDING]", utils.ColorCyan)+" Recreating '%s'...\n", project.Container)
	return m.replace(project, true)
}

// Stop stops the project container
func (m *Manager) Stop() error {
	project, err := m.GetCurrentProject()
	if err != nil {
		return err
	}

	if project.Status == "not initialized" {
		return fmt.Errorf("project not initialized")
	}

	if err := m.docker.StopContainer(project.Container, 10); err != nil {
		return fmt.Errorf("failed to stop container: %w", err)
	}

	return nil
}

// Remove removes the project container and configuration
func (m *Manager) Remove(force bool) error {
	project, err := m.GetCurrentProject()
	if err != nil {
		return err
	}

	if project.Status == "not initialized" {
		return fmt.Errorf("project not initialized")
	}

	// Stop and remove container
	if err := m.docker.RemoveContainer(project.Container, force); err != nil {
		if !force {
			return fmt.Errorf("failed to remove container: %w", err)
		}
		// When force is true, log the error but continue with cleanup
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Failed to remove container normally: %v\n", err)

		// Try one more time with direct docker command
		if forcedErr := m.docker.Run("rm", "-f", project.Container); forcedErr != nil {
			fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Forced removal also failed: %v\n", forcedErr)
		}
	}

	m.removePrevious(project.Name, project.Container)

	return nil
}

// ChangePHPVersion changes the PHP version for the project
func (m *Manager) ChangePHPVersion(newVersion string) error {
	project, err := m.GetCurrentProject()
	if err != nil {
		return err
	}

	if project.Status == "not initialized" {
		return fmt.Errorf("project not initialized")
	}

	if project.PHPVersion == newVersion {
		return nil // Already using this version
	}

	project.PHPVersion = newVersion
	if err := m.replace(project, true); err != nil {
		return fmt.Errorf("failed to create new container: %w", err)
	}

	return nil
}

// ChangeImage switches the current project to a different image mode
// (prebuilt, build from its Dockerfile, or pull a specific image),
// destroying and recreating its container the same way ChangePHPVersion
// does. Unlike the ImageChoice merge Start() does during first-init (which
// only overrides fields the caller explicitly set, leaving the rest as
// already stored), this replaces the image configuration wholesale - the
// caller is responsible for building a complete target state, including
// zeroing fields that don't apply to the new mode (e.g. a Dockerfile path
// left over from a previous custom build shouldn't linger once switched
// back to prebuilt). The project's domain/SSL/vhost are untouched: the
// container name doesn't change, only the image backing it.
func (m *Manager) ChangeImage(choice ImageChoice) error {
	project, err := m.GetCurrentProject()
	if err != nil {
		return err
	}

	if project.Status == "not initialized" {
		return fmt.Errorf("project not initialized")
	}

	project.ImageType = choice.ImageType
	project.ImageSource = choice.ImageSource
	project.ImageURL = choice.ImageURL
	project.DockerfilePath = choice.DockerfilePath
	project.BuildContext = choice.BuildContext
	project.BuildArgs = choice.BuildArgs
	project.Framework = choice.Framework
	if choice.Runtime != "" {
		project.Runtime = choice.Runtime
	}
	if choice.Port != "" {
		project.Port = choice.Port
	}
	if choice.Mount != "" {
		project.Mount = choice.Mount
	}
	project.rebuildImage = true
	if err := m.replace(project, true); err != nil {
		return fmt.Errorf("failed to create new container: %w", err)
	}

	return nil
}

// ChangeServerRoot changes the server root for the current project
func (m *Manager) ChangeServerRoot(newServerRoot string) error {
	project, err := m.GetCurrentProject()
	if err != nil {
		return err
	}

	if project.Status == "not initialized" {
		return fmt.Errorf("project not initialized")
	}

	// Get current server root from config
	currentServerRoot := project.ServerRoot
	if currentServerRoot == "" {
		currentServerRoot = "public" // default
	}

	if currentServerRoot == newServerRoot {
		return nil // Already using this server root
	}

	// Recreated even when stopped (and left stopped), since the label is
	// the only record of the server root.
	project.ServerRoot = newServerRoot
	return m.recreate(project)
}

// SetEnv adds or replaces user env vars on the current project and recreates
// the container so they take effect. Reserved infra keys are rejected. If the
// container was stopped it's left stopped after the recreate, so this only
// changes config, never whether the project is running.
func (m *Manager) SetEnv(vars map[string]string) error {
	project, err := m.GetCurrentProject()
	if err != nil {
		return err
	}
	if project.Status == "not initialized" {
		return fmt.Errorf("project not initialized")
	}
	for key := range vars {
		if project.IsReservedEnvKey(key) {
			return fmt.Errorf("%s is set by ingot itself and cannot be overridden", key)
		}
	}

	if project.Env == nil {
		project.Env = make(map[string]string)
	}
	changed := false
	for key, value := range vars {
		if existing, ok := project.Env[key]; !ok || existing != value {
			project.Env[key] = value
			changed = true
		}
	}
	if !changed {
		return nil
	}

	return m.recreate(project)
}

// UnsetEnv removes user env vars from the current project and recreates the
// container. Keys that aren't set are ignored.
func (m *Manager) UnsetEnv(keys []string) error {
	project, err := m.GetCurrentProject()
	if err != nil {
		return err
	}
	if project.Status == "not initialized" {
		return fmt.Errorf("project not initialized")
	}

	changed := false
	for _, key := range keys {
		if _, ok := project.Env[key]; ok {
			delete(project.Env, key)
			changed = true
		}
	}
	if !changed {
		return nil
	}

	return m.recreate(project)
}

// recreate replaces the project's container with one carrying project's
// current settings (env vars, idle setting), preserving the running/stopped
// state it had before. The container has to be recreated even when stopped:
// its labels are the only place these settings persist, so removing it and
// waiting for the next start would lose them.
func (m *Manager) recreate(project *Project) error {
	if err := m.replace(project, project.Status == "running"); err != nil {
		return fmt.Errorf("failed to recreate the container: %w", err)
	}
	return nil
}

// List returns all Ingot projects
func (m *Manager) List() ([]*Project, error) {
	containers, err := m.docker.ListContainers("label=ingot.project.name")
	if err != nil {
		return nil, fmt.Errorf("failed to list containers: %w", err)
	}

	projects := make([]*Project, 0, len(containers))

	for _, containerName := range containers {
		if containerName == "" {
			continue
		}

		info, err := m.docker.InspectContainer(containerName)
		if err != nil || IsPreviousContainer(containerName, info.Labels["ingot.project.name"]) {
			continue
		}

		name := info.Labels["ingot.project.name"]
		if name == "" {
			name = strings.TrimPrefix(strings.TrimPrefix(containerName, idle.ContainerPrefix()), idle.LegacyContainerPrefix())
		}

		runtime := info.Labels[runtimeLabel]
		if runtime == "" {
			runtime = RuntimePHP
		}

		phpVersion := info.Labels["ingot.project.php_version"]
		if phpVersion == "" && runtime == RuntimePHP {
			phpVersion = config.DefaultPHPVersion
		}

		status := "stopped"
		if info.State == "running" {
			status = "running"
		}

		projects = append(projects, &Project{
			Name:       name,
			Path:       info.Labels[pathLabel],
			PHPVersion: phpVersion,
			Runtime:    runtime,
			Port:       info.Labels[idle.PortLabel],
			Status:     status,
			Container:  containerName,
			URL:        config.Get().SiteURL(name, true),
			CreatedAt:  info.CreatedAt,
			UpdatedAt:  info.StartedAt,
		})
	}

	return projects, nil
}

// ListRunning returns all Ingot project containers that are currently running,
// system-wide (not just the one for the current working directory).
func (m *Manager) ListRunning() ([]*Project, error) {
	projects, err := m.List()
	if err != nil {
		return nil, err
	}

	running := make([]*Project, 0, len(projects))
	for _, p := range projects {
		if p.Status == "running" {
			running = append(running, p)
		}
	}

	return running, nil
}

// StopAll stops every currently-running project container on the machine, not just
// the one for the current directory. It is best-effort: a failure to stop one
// container is logged as a warning and does not prevent stopping the rest. It
// returns the container names that were successfully stopped.
func (m *Manager) StopAll() ([]string, error) {
	projects, err := m.ListRunning()
	if err != nil {
		return nil, fmt.Errorf("failed to list running projects: %w", err)
	}

	stopped := make([]string, 0, len(projects))
	for _, p := range projects {
		if err := m.docker.StopContainer(p.Container, 10); err != nil {
			fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Failed to stop project '%s': %v\n", p.Name, err)
			continue
		}
		stopped = append(stopped, p.Container)
	}

	return stopped, nil
}

// StartNamed starts exactly the given project container names (used when resuming
// a previous pause). Containers that no longer exist are skipped with a warning
// rather than treated as a hard failure. It returns the container names that were
// successfully started.
func (m *Manager) StartNamed(containerNames []string) ([]string, error) {
	started := make([]string, 0, len(containerNames))
	for _, name := range containerNames {
		// Paused before `global refresh` renamed it.
		if renamed := idle.ContainerPrefix() + strings.TrimPrefix(name, idle.LegacyContainerPrefix()); strings.HasPrefix(name, idle.LegacyContainerPrefix()) && !m.docker.ContainerExists(name) && m.docker.ContainerExists(renamed) {
			name = renamed
		}
		if err := m.docker.StartContainer(name); err != nil {
			fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Failed to start project container '%s': %v\n", name, err)
			continue
		}
		started = append(started, name)
	}

	return started, nil
}

// Exec executes a command in the project container
func (m *Manager) Exec(command []string, interactive bool) error {
	project, err := m.GetCurrentProject()
	if err != nil {
		return err
	}

	if project.Status == "not initialized" {
		return fmt.Errorf("project not initialized")
	}

	if project.Status != "running" {
		return fmt.Errorf("project container is not running")
	}

	err = m.docker.ExecCommand(project.Container, interactive, project.execUser(), command...)
	if err != nil {
		// Check for common error patterns and provide better messages
		errStr := err.Error()
		if strings.Contains(errStr, "executable file not found in $PATH") {
			cmdName := ""
			if len(command) > 0 {
				cmdName = command[0]
			}
			return fmt.Errorf("command '%s' not found in container. Try 'ingot shell' to explore available commands", cmdName)
		}
		if strings.Contains(errStr, "OCI runtime exec failed") {
			// Extract just the useful part of the error
			if strings.Contains(errStr, "exec failed:") {
				parts := strings.Split(errStr, "exec failed:")
				if len(parts) > 1 {
					return fmt.Errorf("container exec failed:%s", parts[1])
				}
			}
		}
		// Return original error if no specific case matched
		return err
	}
	return nil
}

// OpenShell opens an interactive shell in the project container.
// userOverride specifies which user to run the shell as (e.g. "root", "1000:1000").
// Pass "" to default to the host user so that file ownership stays consistent
// with the mounted project files.
func (m *Manager) OpenShell(userOverride string) error {
	project, err := m.GetCurrentProject()
	if err != nil {
		return err
	}

	if project.Status != "running" {
		return fmt.Errorf("project container is not running")
	}

	// Use the caller-supplied user when provided; otherwise fall back to the
	// host user so that files touched in the shell keep the same owner as
	// the mounted project files (or, for an app with nothing mounted, the
	// image's own user, who owns what it built).
	u := userOverride
	if u == "" {
		u = project.execUser()
	}

	return m.docker.ExecCommand(project.Container, true, u, "sh")
}

// GetStatus returns detailed status of the current project
func (m *Manager) GetStatus() (*ProjectStatus, error) {
	project, err := m.GetCurrentProject()
	if err != nil {
		return nil, err
	}

	status := &ProjectStatus{
		Name:       project.Name,
		Path:       project.Path,
		PHPVersion: project.PHPVersion,
		Runtime:    project.Runtime,
		Container:  project.Container,
		URL:        project.URL,
		State:      project.Status,
	}

	// Get additional info if container exists
	if project.Status != "not initialized" {
		info, err := m.docker.InspectContainer(project.Container)
		if err == nil {
			status.Networks = info.Networks
			status.Labels = info.Labels
			status.CreatedAt = info.CreatedAt.Format(time.RFC3339)
			if info.State == "running" {
				status.StartedAt = info.StartedAt.Format(time.RFC3339)
				status.Uptime = time.Since(info.StartedAt).Round(time.Second).String()
			}
		}
	}

	// Auto-detect running databases instead of loading from config
	databases, err := m.getRunningDatabases()
	if err == nil {
		status.Databases = databases
	}
	// No environment or ports config - everything is ephemeral

	return status, nil
}

// ProjectStatus holds detailed project status information
type ProjectStatus struct {
	Name        string            `json:"name"`
	Path        string            `json:"path"`
	PHPVersion  string            `json:"php_version"`
	Runtime     string            `json:"runtime"` // RuntimePHP or RuntimeLaravelRust
	Container   string            `json:"container"`
	URL         string            `json:"url"`
	State       string            `json:"state"`
	Networks    []string          `json:"networks,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	Databases   []string          `json:"databases,omitempty"`
	Environment map[string]string `json:"environment,omitempty"`
	Ports       map[string]string `json:"ports,omitempty"`
	CreatedAt   string            `json:"created_at,omitempty"`
	StartedAt   string            `json:"started_at,omitempty"`
	Uptime      string            `json:"uptime,omitempty"`
}

// localBuildImage is a Dockerfile project's image tag, mirroring
// production's local/{site}:latest convention. With INGOT_NAMESPACE the
// tag carries the namespace, so a test run's build never replaces the
// image a real project of the same name runs.
func localBuildImage(project *Project) string {
	if config.Namespace() != "" {
		// Lower-cased: a repository name can't hold capitals.
		return fmt.Sprintf("local/%s:latest", strings.ToLower(config.Name(project.Name)))
	}
	return fmt.Sprintf("local/%s:latest", project.Name)
}

// needsBuild reports whether createContainer will build a Dockerfile
// project's image: when asked to (rebuildImage) or when it's missing.
func (m *Manager) needsBuild(project *Project) bool {
	if project.ImageType != "custom" || project.ImageSource != "build" {
		return false
	}
	return project.rebuildImage || !m.docker.ImageExists(localBuildImage(project))
}

// prepareBuild collects secret build-arg values (which may prompt) before a
// caller removes the old container, so a Ctrl-C or blank answer can't leave
// the project with no container. A no-op unless createContainer will build.
func (m *Manager) prepareBuild(project *Project) error {
	if project.buildArgValues == nil && m.needsBuild(project) {
		values, err := resolveBuildArgs(project.BuildArgs)
		if err != nil {
			return err
		}
		// Pin the decision, so resolveImage builds with these values even
		// if its own needsBuild check would now disagree.
		project.rebuildImage = true
		project.buildArgValues = values
	}
	return nil
}

// resolveImage figures out which image a project's container should run,
// pulling or building it as needed, and returns the reference to run it
// with. Mirrors production Alios's image_type/custom_image_source decision
// tree (ResolvePrebuiltImage.php, CreateApplication.php) - see the
// Project/ImageChoice doc comments.
//
// Factored out of createContainer so Start can also call it to check an
// already-running container for staleness (see imageIsStale) before
// deciding whether starting it as-is is actually correct, and so Rebuild
// can force the same resolution on demand.
func (m *Manager) resolveImage(project *Project) (string, error) {
	switch project.ImageType {
	case "custom":
		switch project.ImageSource {
		case "pull":
			image := project.ImageURL
			if err := m.pullOrUseLocal(image); err != nil {
				return "", err
			}
			return image, nil
		case "build":
			// Local build tag, mirroring production's local/{site}:latest
			// convention. No PullImage call at all: the Dockerfile itself
			// encodes whatever the image needs, same as production skipping
			// registry auth entirely for a local build.
			image := localBuildImage(project)
			if !m.needsBuild(project) {
				return image, nil
			}
			values := project.buildArgValues
			if values == nil {
				resolved, err := resolveBuildArgs(project.BuildArgs)
				if err != nil {
					return "", err
				}
				values = resolved
			}
			plain, secret := splitBuildArgs(values)
			if err := m.docker.BuildImage(&docker.BuildConfig{
				Tag:            image,
				DockerfilePath: filepath.Join(project.Path, project.DockerfilePath),
				Context:        filepath.Join(project.Path, project.BuildContext),
				BuildArgs:      plain,
				SecretArgs:     secret,
			}); err != nil {
				return "", fmt.Errorf("failed to build image: %w", err)
			}
			return image, nil
		default:
			return "", fmt.Errorf("project has image_type=custom but no image_source set")
		}
	default: // "prebuilt"
		if project.IsApp() {
			return "", fmt.Errorf("an app runs from its own image: use 'ingot image dockerfile' or 'ingot image pull <image>'")
		}
		image := m.ImageReference(project)
		if err := m.pullOrUseLocal(image); err != nil {
			return "", err
		}
		return image, nil
	}
}

// ImageReference returns the image a project's container runs, without
// pulling or building anything. This is the pure half of resolveImage, so
// `ingot doctor` can report (and probe registry access for) the exact tag
// a not-yet-initialized project would use.
func (m *Manager) ImageReference(project *Project) string {
	if project.ImageType == "custom" {
		if project.ImageSource == "build" {
			return localBuildImage(project)
		}
		return project.ImageURL
	}
	if project.Runtime == RuntimeLaravelRust {
		return LaravelRustImage
	}
	phpVersion := project.PHPVersion
	if phpVersion == "" {
		phpVersion = m.config.DefaultPHPVersion
	}
	tag := fmt.Sprintf("%s-frankenphp-dev", phpVersion)
	if project.Framework == "wordpress" {
		tag = fmt.Sprintf("%s-frankenphp-wordpress-dev", phpVersion)
	}
	return fmt.Sprintf("ghcr.io/aliasproject/php:%s", tag)
}

// pullOrUseLocal pulls a registry image, tolerating a failed pull only when
// a copy is already present locally (offline work, a flaky registry). If
// the pull fails *and* nothing is cached, it returns a real error instead
// of letting `docker run` fail later with an opaque exit status 125 -- and
// names the likely cause when the registry said "denied": ingot's images are
// public, so that's almost always a stale ghcr.io login in Docker's config
// (older ingot versions ran `docker login ghcr.io`) whose token has been
// revoked or expired - Docker still sends it, and GHCR refuses it.
func (m *Manager) pullOrUseLocal(image string) error {
	err := m.docker.PullImage(image, nil)
	if err == nil {
		return nil
	}
	if m.docker.ImageExists(image) {
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Failed to pull %s (%v); using the locally cached copy\n", image, err)
		return nil
	}

	msg := fmt.Sprintf("image %s could not be pulled and is not available locally: %v", image, err)
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "denied") || strings.Contains(lower, "unauthorized") {
		msg += "\n  The registry refused access. Ingot's images are public, so this is usually a saved ghcr.io" +
			"\n  login in Docker's config whose token has been revoked or expired - Docker still sends it." +
			"\n  Fix: docker logout ghcr.io" +
			"\n  Then run 'ingot doctor' to confirm registry access."
	} else if strings.Contains(lower, "not found") || strings.Contains(lower, "manifest unknown") {
		msg += "\n  The registry has no such tag. Run 'ingot doctor' to see which image this project resolves to."
	} else {
		msg += "\n  Run 'ingot doctor' to check Docker and registry access."
	}
	return fmt.Errorf("%s", msg)
}

// imageIsStale reports whether a registry-backed image (prebuilt, or an
// explicitly pulled custom image) has moved on since the given container
// was created from it. Always returns false for a local Dockerfile build --
// there's no upstream tag for it to drift from; Rebuild is the deliberate,
// on-demand way to pick up a local Dockerfile edit instead.
//
// This exists because Start only ever pulled fresh at first container
// creation (see createContainer) -- a container left running for months
// would silently keep whatever image it was created from even after the
// tag it came from published security/hardening fixes. Same shape of bug
// as recordDeployedImageDigest() in the main Alios platform trusting a
// stale cache instead of checking fresh; same fix, checked here instead.
func (m *Manager) imageIsStale(project *Project, info *docker.ContainerInfo) bool {
	if project.ImageType == "custom" && project.ImageSource != "pull" {
		return false
	}

	image, err := m.resolveImage(project)
	if err != nil {
		return false
	}

	latestID, err := m.docker.GetImageID(image)
	if err != nil || latestID == "" {
		return false
	}

	return latestID != info.ImageID
}

// hostUIDRootGroup returns "uid:0" for the current host user -- the
// container's main process should own the bind-mounted project files as
// this host user (so a plain host-side edit/touch never needs a manual
// chown), while staying in GID 0 to keep the write access the base image
// already grants group 0 on its own runtime directories (Caddy config,
// msmtp, etc. -- see docker-php's frankenphp Dockerfile). Falls back to
// empty (container/image default) if detection fails.
func hostUIDRootGroup() string {
	u, err := user.Current()
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s:0", u.Uid)
}

// createContainer creates a new container for the project, pulling or
// building its image first. It's for a project with no container: one
// that has one is changed with replace, which keeps the old container
// until the new one runs.
func (m *Manager) createContainer(project *Project) error {
	image, err := m.resolveImage(project)
	if err != nil {
		return err
	}
	return m.runContainer(project, image)
}

// runContainer runs the project's container from an image resolveImage
// has already pulled or built.
func (m *Manager) runContainer(project *Project, image string) error {
	networkConfig := config.GetNetworkConfig()

	// Ensure network exists
	if err := m.docker.CreateNetwork(networkConfig.BridgeName); err != nil {
		return fmt.Errorf("failed to create network: %w", err)
	}

	// Resolve the DNS container's live IP on the internal network rather than
	// relying on a hardcoded address that may belong to a different container.
	dnsServers := []string{"1.1.1.1", "8.8.8.8"} // fallback to public resolvers
	if dnsIP, err := m.docker.GetContainerIP(config.DNSContainer(), networkConfig.BridgeName); err == nil && dnsIP != "" {
		dnsServers = []string{dnsIP, "1.1.1.1", "8.8.8.8"}
	} else {
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Could not resolve %s IP (%v); falling back to public DNS. .test domains will not resolve.\n", config.DNSContainer(), err)
	}

	// Inject the project's user env vars (`ingot env set`) the same way
	// production supplies a site's config: plain KEY=VALUE env vars on the
	// container (see RunDockerContainer's buildEnvironmentVariables in the
	// Alios platform repo), just sourced from the container label instead of
	// a database-backed setting. Ingot's own infra vars are set after them
	// so they always win - mirrors production setting SERVER_ROOT last,
	// specifically so a stray env var can never silently override it (SetEnv
	// also rejects these keys up front). PORT matters beyond the prebuilt
	// image's own defaults: a custom Dockerfile's baked Caddyfile can
	// reference {$PORT} with no fallback of its own (production always
	// supplies it - see buildDockerCommand's `-e PORT=...` - so its own
	// Caddyfiles are never written to expect a default), and an empty
	// substitution there is a hard Caddyfile parse failure, not a graceful
	// fallback.
	envVars := containerEnv(project)

	// The project folder is bind-mounted where the image expects it: /app
	// for PHP and the Laravel for Rust dev image, and for an app (or Laravel
	// for Rust on its own image) wherever its mount
	// setting says, or nowhere, so a Dockerfile that builds into /app isn't
	// hidden by the mount. Only a container with the folder mounted runs as
	// the host user (see hostUIDRootGroup); without one it runs as the user
	// its image chose, which is what the image was built and tested with.
	target := mountTarget(project.MountSetting(), "")
	if project.MountSetting() == MountWorkdir {
		workdir, err := m.imageWorkdir(image)
		target = mountTarget(MountWorkdir, workdir)
		switch {
		case err != nil:
			fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Couldn't read %s's working directory (%v), so the project is mounted at %s. If its server runs elsewhere, use 'ingot mount <path>'.\n", image, err, target)
		case target != path.Clean(workdir):
			fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" %s sets no working directory, so the project is mounted at %s. If its server runs elsewhere, use 'ingot mount <path>'.\n", image, target)
		}
	}
	volumes := runtimeVolumes(project)
	containerUser := ""
	if project.runsAsHostUser() {
		volumes = append([]string{fmt.Sprintf("%s:%s", project.Path, target)}, volumes...)
		containerUser = hostUIDRootGroup()
	}

	// Create container configuration
	containerConfig := &docker.ContainerConfig{
		Name:        project.Container,
		Image:       image,
		Detached:    true,
		Restart:     "unless-stopped",
		Network:     networkConfig.BridgeName,
		User:        containerUser,
		Volumes:     volumes,
		Environment: envVars,
		Labels: map[string]string{
			"ingot.project.name":            project.Name,
			pathLabel:                       project.Path,
			"ingot.project.php_version":     project.PHPVersion,
			"ingot.project.server_root":     project.ServerRoot,
			"ingot.project.image_type":      project.ImageType,
			"ingot.project.image_source":    project.ImageSource,
			"ingot.project.image_url":       project.ImageURL,
			"ingot.project.dockerfile_path": project.DockerfilePath,
			"ingot.project.build_context":   project.BuildContext,
			"ingot.project.build_args":      serializeBuildArgs(project.BuildArgs),
			"ingot.project.framework":       project.Framework,
			runtimeLabel:                    project.Runtime,
			envLabel:                        serializeEnv(project.Env),
			idle.IdleLabel:                  project.Idle,
			idle.PortLabel:                  appPortLabel(project),
			mountLabel:                      mountLabelValue(project),
		},
		DNS: dnsServers,
	}

	// No additional configuration needed - everything is ephemeral or in Docker labels

	if err := m.docker.RunContainer(containerConfig); err != nil {
		// Best effort cleanup on failure - remove any partially created container
		cleanupErr := m.docker.RemoveContainer(project.Container, true)
		if cleanupErr != nil {
			fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Failed to cleanup container after run failure: %v\n", cleanupErr)
		}
		return fmt.Errorf("failed to run container: %w", err)
	}

	return nil
}

// hostUser returns the current host user as "uid:gid" so that docker exec
// sessions run with the same ownership as the mounted project files.
// Falls back to an empty string (container default / root) if detection fails.
func hostUser() string {
	u, err := user.Current()
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s:%s", u.Uid, u.Gid)
}

// findContainer finds a project's container under its name, or under the
// name older versions gave it (until `global refresh` renames it), putting
// back one an interrupted replace left aside. With none, it returns the
// name a new container gets and docker.ErrContainerNotFound.
func (m *Manager) findContainer(name string) (string, *docker.ContainerInfo, error) {
	for _, container := range idle.ContainerNames(name) {
		info, err := m.docker.InspectContainer(container)
		if err == docker.ErrContainerNotFound {
			recovered, recoverErr := m.recoverPrevious(name, container)
			if recoverErr != nil {
				return container, nil, recoverErr
			}
			if recovered {
				info, err = m.docker.InspectContainer(container)
			}
		}
		if err != docker.ErrContainerNotFound {
			return container, info, err
		}
	}
	return m.getContainerName(name), nil, docker.ErrContainerNotFound
}

// ContainerName is the name of a project's container.
func ContainerName(projectName string) string {
	return idle.ContainerName(projectName)
}

// getContainerName returns the container name for a project
func (m *Manager) getContainerName(projectName string) string {
	return ContainerName(projectName)
}

// ValidatePHPVersion checks if a PHP version is valid
func ValidatePHPVersion(version string) bool {
	validVersions := []string{"8.5", "8.4", "8.3", "8.2", "8.1", "8.0", "7.4"}
	for _, v := range validVersions {
		if v == version {
			return true
		}
	}
	return false
}

// GetAvailablePHPVersions returns available PHP versions
func GetAvailablePHPVersions() []string {
	return []string{"8.5", "8.4", "8.3", "8.2", "8.1", "8.0", "7.4"}
}

// getRunningDatabases returns the names of the running database services,
// from the ingot.service.type label services.generateComposeConfig sets.
func (m *Manager) getRunningDatabases() ([]string, error) {
	containers, err := m.docker.ListContainers("label=ingot.service.type=database")
	if err != nil {
		return nil, err
	}

	var databases []string
	for _, container := range containers {
		// ingot_mysql -> mysql
		if !config.Owns(container) || !m.docker.IsContainerRunning(container) {
			continue
		}
		databases = append(databases, strings.TrimPrefix(container, config.Prefix()))
	}
	sort.Strings(databases)

	return databases, nil
}
