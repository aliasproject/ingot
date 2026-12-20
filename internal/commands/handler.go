package commands

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aliasproject/ingot/internal/config"
	"github.com/aliasproject/ingot/internal/docker"
	"github.com/aliasproject/ingot/internal/link"
	"github.com/aliasproject/ingot/internal/project"
	"github.com/aliasproject/ingot/internal/services"
	"github.com/aliasproject/ingot/internal/share"
	"github.com/aliasproject/ingot/internal/ssl"
	"github.com/aliasproject/ingot/internal/updater"
	"github.com/aliasproject/ingot/internal/utils"
)

// Handler manages command execution
type Handler struct {
	docker   *docker.Client
	config   *config.Config
	projects *project.Manager
	services *services.Manager
	ssl      *ssl.Manager
	share    *share.Manager
	links    *link.Manager
	updater  *updater.Updater

	// json is set by --json: the command prints one JSON document on
	// jsonOut (the real stdout) and everything else on stderr.
	json    bool
	jsonOut io.Writer
}

// NewHandler creates a new command handler
func NewHandler(dockerClient *docker.Client, cfg *config.Config) *Handler {
	sslManager := ssl.NewManager(dockerClient, cfg)
	return &Handler{
		docker:   dockerClient,
		config:   cfg,
		projects: project.NewManager(dockerClient),
		services: services.NewManager(dockerClient, sslManager),
		ssl:      sslManager,
		share:    share.NewManager(dockerClient, cfg, sslManager),
		links:    link.NewManager(dockerClient, sslManager, services.CaddyImage),
		updater:  updater.New(),
	}
}

// GetServices returns the services manager
func (h *Handler) GetServices() *services.Manager {
	return h.services
}

// GetSSL returns the SSL manager
func (h *Handler) GetSSL() *ssl.Manager {
	return h.ssl
}

// Execute processes the command line arguments and executes the appropriate command
func (h *Handler) Execute(args []string) error {
	rest, asJSON, err := takeJSONFlag(args[1:])
	if err != nil {
		return err
	}
	if asJSON {
		// Stray output (warnings, progress) from anything the command
		// calls goes to stderr, so stdout holds only the JSON document.
		utils.DisableColor()
		h.json, h.jsonOut = true, os.Stdout
		stdout := os.Stdout
		os.Stdout = os.Stderr
		defer func() { os.Stdout = stdout }()
	}
	args = append(args[:1:1], rest...)

	if len(args) < 2 {
		return h.handleDefaultCommand()
	}

	rest, yes := takeYesFlag(args[1:])
	if yes {
		utils.AssumeYes = true
	}
	args = append(args[:1:1], rest...)
	if len(args) < 2 {
		return h.handleDefaultCommand()
	}

	command := args[1]
	commandArgs := args[2:]

	// A namespaced Ingot shares the host with the real one: refuse what
	// would change it before any prompt or sudo.
	if action := hostChangingCommand(args[1:]); action != "" {
		if err := config.RefuseHostChange(action); err != nil {
			return err
		}
	}

	// Handle compound commands
	switch command {
	case "global":
		return h.handleGlobalCommand(commandArgs)
	case "database":
		return h.handleDatabaseCommand(commandArgs)
	case "cert":
		return h.handleCertCommand(commandArgs)
	}

	// Handle single commands
	switch command {
	// Help and version
	case "help", "-h", "--help":
		return h.showHelp()
	case "version", "-v", "--version":
		return h.showVersion()

	// Installation and updates
	case "install":
		return h.handleInstall()
	case "update":
		return h.handleUpdate()
	case "check-update":
		return h.handleCheckUpdate()
	case "uninstall":
		return h.handleUninstall()

	// Project management
	case "init":
		return h.handleInit(commandArgs)
	case "start":
		return h.handleStart(commandArgs...)
	case "stop":
		return h.handleStop()
	case "restart":
		return h.handleRestart()
	case "rebuild":
		return h.handleRebuild()
	case "pause":
		return h.handlePause()
	case "resume":
		return h.handleResume()
	case "remove", "rm":
		return h.handleRemove()
	case "status":
		return h.handleStatus()
	case "list", "ls":
		return h.handleList()
	case "php", "php-version":
		return h.handlePHPVersion(commandArgs)
	case "server-root", "root":
		return h.handleServerRoot(commandArgs)
	case "image":
		return h.handleImage(commandArgs)
	case "env":
		return h.handleEnv(commandArgs)
	case "idle":
		return h.handleIdle(commandArgs)
	case "port":
		return h.handlePort(commandArgs)
	case "mount":
		return h.handleMount(commandArgs)
	case "link":
		return h.handleLink(commandArgs)
	case "unlink":
		return h.handleUnlink()
	case "share":
		return h.handleShare(commandArgs)

	// Container interaction
	case "exec", "run":
		return h.handleExec(commandArgs)
	case "shell", "sh", "bash":
		return h.handleShell(commandArgs)

	// Network and DNS
	case "network-help":
		return h.handleNetworkHelp()
	case "dns-cleanup":
		return h.handleDNSCleanup()
	case "dns-setup":
		return h.handleDNSSetup()

	case "doctor":
		return h.handleDoctor()

	// Logs
	case "logs":
		return h.handleLogs(commandArgs)

	default:
		// Try to execute command in container if project is initialized
		return h.handleContainerExec(command, commandArgs)
	}
}

// hostChangingCommand names the command in args (without the program name)
// when it changes the host rather than Docker: the trust store, the DNS
// resolver or the installed binary. "" for every other command.
func hostChangingCommand(args []string) string {
	if len(args) == 0 {
		return ""
	}
	switch args[0] {
	case "install", "uninstall", "update", "dns-setup", "dns-cleanup":
		return args[0]
	case "cert":
		if len(args) > 1 && args[1] == "install" {
			return "cert install"
		}
	}
	return ""
}

// handleDefaultCommand shows status or help when no command is specified
func (h *Handler) handleDefaultCommand() error {
	project, err := h.projects.GetCurrentProject()
	if err != nil {
		return err
	}

	if project.Status != "not initialized" {
		return h.showProjectStatus(project)
	}

	fmt.Println(utils.Colorize("[INFO]", utils.ColorBlue) + " No ingot project found in this directory")
	fmt.Println("Run 'ingot start' to set up a project here, or 'ingot help' for more information")
	return nil
}

// handleGlobalCommand handles global service commands
func (h *Handler) handleGlobalCommand(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("missing global subcommand. Use: global [start|stop|restart|refresh|status]")
	}

	switch args[0] {
	case "start":
		fmt.Println(utils.Colorize("[STARTING]", utils.ColorCyan) + " Starting global services...")
		if err := h.services.Start(); err != nil {
			return fmt.Errorf("failed to start services: %w", err)
		}
		fmt.Println(utils.Colorize("[SUCCESS]", utils.ColorGreen) + " Global services started successfully")
		h.hintVhostsWithoutWake()
		return h.showServicesStatus()

	case "stop":
		fmt.Println(utils.Colorize("[STOPPING]", utils.ColorYellow) + " Stopping global services...")
		// With Caddy down no share can be served, so end them rather than
		// leave tunnels up that status would report as live.
		h.stopAllSharesQuietly()
		if err := h.services.Stop(); err != nil {
			return fmt.Errorf("failed to stop services: %w", err)
		}
		fmt.Println(utils.Colorize("[SUCCESS]", utils.ColorGreen) + " Global services stopped")
		return nil

	case "restart":
		fmt.Println(utils.Colorize("[RESTARTING]", utils.ColorCyan) + " Restarting global services...")
		if err := h.services.Restart(); err != nil {
			return fmt.Errorf("failed to restart services: %w", err)
		}
		fmt.Println(utils.Colorize("[SUCCESS]", utils.ColorGreen) + " Global services restarted")
		h.hintVhostsWithoutWake()
		return h.showServicesStatus()

	case "refresh":
		refreshed, err := h.services.Refresh()
		if err != nil {
			return fmt.Errorf("failed to refresh the proxy's config: %w", err)
		}
		if !refreshed {
			fmt.Println(utils.Colorize("[INFO]", utils.ColorBlue) + " Global services aren't set up yet, so there's nothing to refresh. Run 'ingot global start'.")
			return nil
		}
		h.renameOldContainers()
		fmt.Println(utils.Colorize("[SUCCESS]", utils.ColorGreen) + " Proxy config and pages refreshed")
		return nil

	case "status":
		return h.showServicesStatus()

	default:
		return fmt.Errorf("unknown global command: %s", args[0])
	}
}

// handleDatabaseCommand handles database commands
func (h *Handler) handleDatabaseCommand(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("missing database subcommand. Use: database [add|remove|list]")
	}
	for _, arg := range args {
		if arg == "-h" || arg == "--help" || arg == "help" {
			printDatabaseUsage()
			return nil
		}
	}

	switch args[0] {
	case "add":
		return h.handleDatabaseAdd(args[1:])

	case "remove", "rm":
		return h.handleDatabaseRemove(args[1:])

	case "list", "ls":
		return h.handleDatabaseList()

	default:
		return fmt.Errorf("unknown database command: %s", args[0])
	}
}

// printDatabaseUsage prints `ingot database --help`.
func printDatabaseUsage() {
	fmt.Printf(`Usage:
  ingot database add [type] [version]   Add a database service; asks for what you leave out
  ingot database remove [type]          Remove a database service (its data is kept);
                                        asks which when you leave it out
  ingot database list                   List database services

Types and versions, newest first:
  mysql        %s
  postgresql   %s

Examples:
  ingot database add                   # Choose from menus
  ingot database add postgresql 17     # No questions, for scripts
`, strings.Join(services.DatabaseVersions["mysql"], ", "), strings.Join(services.DatabaseVersions["postgresql"], ", "))
}

// handleCertCommand handles certificate commands
func (h *Handler) handleCertCommand(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("missing cert subcommand. Use: cert [install|verify|debug|remove|repair|renew]")
	}

	switch args[0] {
	case "install":
		return h.ssl.InstallCertificate()

	case "verify":
		return h.ssl.VerifyCertificate()

	case "debug":
		return h.ssl.DebugCertificate()

	case "repair":
		return h.handleCertRepair()

	case "renew":
		return h.handleCertRenew(args[1:])

	case "generate":
		if len(args) < 2 {
			return fmt.Errorf("missing domain for certificate generation")
		}
		return h.ssl.GenerateCertificate(args[1])

	case "remove":
		proj, err := h.projects.GetCurrentProject()
		if err != nil {
			return err
		}
		if proj.Status == "not initialized" {
			return fmt.Errorf("project not initialized")
		}

		fmt.Printf("🔒 Removing SSL certificate for project '%s'...\n", proj.Name)
		// The HTTP vhost written next imports snippets from the base
		// Caddyfile; rewrite it first in case services predate them.
		if err := h.services.WriteBaseConfig(); err != nil {
			return fmt.Errorf("failed to update the base Caddyfile: %w", err)
		}
		if err := h.ssl.RemoveProjectSSL(proj.Name); err != nil {
			return fmt.Errorf("failed to remove SSL certificate: %w", err)
		}

		fmt.Printf(utils.Colorize("[SUCCESS]", utils.ColorGreen)+" SSL certificate removed. Project now accessible via HTTP at: %s\n", h.config.SiteURL(proj.Name, false))
		return nil

	default:
		return fmt.Errorf("unknown cert command: %s", args[0])
	}
}

// handleCertRepair regenerates the Caddy vhost (and certificate, if missing) for
// every known project - running or stopped - without starting any project
// containers, then restarts Caddy once to pick up the changes. Use this after a
// vhost template change, or to recover Caddy from a crash loop caused by a stale
// vhost referencing a container that no longer exists.
func (h *Handler) handleCertRepair() error {
	projects, err := h.projects.List()
	if err != nil {
		return fmt.Errorf("failed to list projects: %w", err)
	}
	links, err := h.ssl.ListLinks()
	if err != nil {
		// Still repair the container projects.
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Couldn't read linked projects, so they aren't repaired: %v\n", err)
		links = nil
	}
	// Whether a link needs a relay depends on the engine, which may have
	// changed since it was made (Docker Desktop to a native engine).
	relay := len(links) > 0 && h.links.UsesRelay()
	for _, l := range links {
		l.Relay = relay
	}

	if len(projects) == 0 && len(links) == 0 {
		fmt.Println(utils.Colorize("[INFO]", utils.ColorBlue) + " No projects found")
		return nil
	}

	names := make([]string, len(projects))
	for i, p := range projects {
		names[i] = p.Name
	}

	fmt.Printf(utils.Colorize("[RESTARTING]", utils.ColorCyan)+" Repairing SSL/vhost configuration for %d project(s)...\n", len(names)+len(links))

	// The vhosts import the ingot_wake and ingot_empty_500 snippets from the
	// base Caddyfile; rewrite it first, or a base file from an older ingot
	// would leave Caddy unable to start on the new vhosts.
	if err := h.services.WriteBaseConfig(); err != nil {
		return fmt.Errorf("failed to write the base Caddyfile: %w", err)
	}

	repaired, repairErr := h.ssl.RepairVhosts(names)
	if repairErr != nil {
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: %v\n", repairErr)
	}
	// Links too: their certificates, vhosts and relays (one removed by
	// hand leaves the address saying the app isn't running).
	repairedLinks, linkErr := h.ssl.RepairLinkVhosts(links)
	repaired += repairedLinks
	if linkErr != nil {
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: %v\n", linkErr)
	}
	if err := h.links.RestartRelays(links); err != nil {
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: %v\n", err)
	}
	// Shares follow a link whose relay came or went with the engine.
	for _, l := range links {
		if err := h.share.RetargetLink(l.Project, l.Upstream()); err != nil {
			fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Failed to update %s's share: %v\n", l.Project, err)
		}
	}

	fmt.Println(utils.Colorize("[RESTARTING]", utils.ColorCyan) + " Restarting Caddy to apply changes...")
	if err := h.ssl.RestartCaddy(); err != nil {
		return fmt.Errorf("failed to restart Caddy: %w", err)
	}

	fmt.Printf(utils.Colorize("[SUCCESS]", utils.ColorGreen)+" Repaired %d/%d vhost(s), Caddy restarted\n", repaired, len(names)+len(links))
	return nil
}

// parseCertRenewArgs reads `cert renew`'s arguments: none for the project
// in this folder, or --all for every project.
func parseCertRenewArgs(args []string) (all bool, err error) {
	for _, a := range args {
		if a != "--all" {
			return false, fmt.Errorf("unknown argument %q. Use: cert renew [--all]", a)
		}
		all = true
	}
	return all, nil
}

// certRenewTargets lists the projects `cert renew --all` looks at: every
// container project, and every link served over HTTPS (an HTTP link has
// no certificate). A name is listed once.
func certRenewTargets(projects []string, links []*ssl.Link) []string {
	seen := make(map[string]bool)
	var names []string
	add := func(name string) {
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		names = append(names, name)
	}
	for _, p := range projects {
		add(p)
	}
	for _, l := range links {
		if l.HTTPS {
			add(l.Project)
		}
	}
	return names
}

// handleCertRenew replaces the certificate of the project in this folder,
// or of every project with --all, with a new key and certificate signed by
// the current Ingot CA, then reloads Caddy so it serves them. Unlike `cert
// repair`, which only creates a certificate that's missing, it replaces one
// that's there: expired, or signed by a CA that has since changed.
func (h *Handler) handleCertRenew(args []string) error {
	all, err := parseCertRenewArgs(args)
	if err != nil {
		return err
	}

	var names []string
	if all {
		projects, err := h.projects.List()
		if err != nil {
			return fmt.Errorf("failed to list projects: %w", err)
		}
		links, err := h.ssl.ListLinks()
		if err != nil {
			fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Couldn't read linked projects, so their certificates aren't renewed: %v\n", err)
			links = nil
		}
		projectNames := make([]string, len(projects))
		for i, p := range projects {
			projectNames[i] = p.Name
		}
		names = certRenewTargets(projectNames, links)
		if len(names) == 0 {
			fmt.Println(utils.Colorize("[INFO]", utils.ColorBlue) + " No projects found")
			return nil
		}
	} else {
		proj, err := h.projects.GetCurrentProject()
		if err != nil {
			return err
		}
		if proj.Status == "not initialized" {
			link, err := h.ssl.ReadLink(proj.Name)
			if err != nil {
				return err
			}
			if link == nil {
				return fmt.Errorf("no project in this folder. Run 'ingot start' or 'ingot link <port>' first, or 'ingot cert renew --all' for every project")
			}
			if !link.HTTPS {
				return fmt.Errorf("%s is linked over HTTP, so it has no certificate to renew", proj.Name)
			}
		}
		names = []string{proj.Name}
	}

	fmt.Printf("🔒 Renewing SSL certificates for %d project(s)...\n", len(names))

	var errs []string
	renewed := 0
	for _, name := range names {
		domain := name + ".test"
		// An earlier renew that stopped halfway leaves the certificate
		// moved aside; put it back so it's found below and renewed.
		if err := h.ssl.RecoverInterruptedRenewal(domain); err != nil {
			errs = append(errs, fmt.Sprintf("%s: failed to recover an interrupted renewal: %v", name, err))
			continue
		}
		// A project without a certificate is served over HTTP (`cert
		// remove`, or SSL turned off): issuing one wouldn't change that.
		if !h.ssl.CertificateExists(domain) {
			if !all {
				return fmt.Errorf("%s has no certificate, so it's served over HTTP. Run 'ingot start' to set up HTTPS", domain)
			}
			fmt.Printf("  Skipping %s: it has no certificate (served over HTTP)\n", domain)
			continue
		}
		fmt.Printf("  Issuing a new certificate for %s...\n", domain)
		if err := h.ssl.RenewCertificate(domain); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		renewed++
	}

	if renewed > 0 {
		if h.docker.IsContainerRunning(config.ProxyContainer()) {
			if err := h.ssl.ReloadCaddy(); err != nil {
				errs = append(errs, fmt.Sprintf("failed to reload Caddy: %v. Run 'ingot global restart' to load the new certificates", err))
			}
		} else {
			fmt.Println(utils.Colorize("[INFO]", utils.ColorBlue) + " Caddy isn't running; it loads the new certificates when it starts ('ingot global start')")
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("renewed %d certificate(s); failed:\n  %s", renewed, strings.Join(errs, "\n  "))
	}
	fmt.Printf(utils.Colorize("[SUCCESS]", utils.ColorGreen)+" Renewed %d certificate(s)\n", renewed)
	return nil
}

// handleInstall installs Ingot
func (h *Handler) handleInstall() error {
	if h.isFullySetUp() {
		fmt.Printf(utils.Colorize("[SUCCESS]", utils.ColorGreen)+" Ingot is already installed (v%s)\n", config.Version)
		return h.showStatus()
	}

	installer := NewInstaller(h.docker, h.config, h.services, h.ssl)
	return installer.Install()
}

// isFullySetUp reports whether installation actually finished - the binary
// is in place, global services are running, the CA certificate exists, and
// that CA is trusted on this host - rather than just checking
// config.IsInstalled(), which only means the binary got copied (step 4 of
// Install's ~8 steps). A failure anywhere after that point (e.g. a registry
// pull denied while starting global services, or the user declining the CA
// trust prompt) left IsInstalled() true with setup still incomplete, and
// handleInstall used to treat that as "done" and refuse to do anything
// further - notably, CAExists() alone can't tell a generated-and-trusted CA
// apart from one that's generated but still untrusted, so a declined/
// interrupted trust step used to be silently masked forever. Every step
// Install runs is itself safe to repeat (compose up, the CA-exists check,
// the binary copy, the trust-install prompt are all idempotent), so falling
// through to installer.Install() here resumes from wherever a previous
// attempt stopped instead of starting over.
func (h *Handler) isFullySetUp() bool {
	return h.config.IsInstalled() && h.services.IsRunning() && h.ssl.CAExists() && h.ssl.IsCertificateInstalled()
}

// ensureUpdaterAuthenticated hands the updater a GitHub token when one is
// already available - GITHUB_TOKEN, or the GitHub CLI's - without ever asking
// for one. The updater is the only part of ingot that uses a token, and it
// only raises GitHub's API rate limit: the repo is public, so updates work
// without one. Image pulls need none.
func (h *Handler) ensureUpdaterAuthenticated() {
	token := h.config.GetGithubToken()
	if token == "" {
		if out, err := exec.Command("gh", "auth", "token").Output(); err == nil {
			token = strings.TrimSpace(string(out))
		}
	}
	if token != "" {
		h.updater.SetGitHubToken(token)
	}
}

// handleUpdate updates Ingot to the latest version, then has the new binary
// refresh the proxy's base Caddyfile and pages. Those are copies in the
// ingot_vhosts volume, written from the binary that last ran global start,
// so without this they'd stay at the old version. This process is still the
// old binary, so it runs the new one rather than refreshing itself.
func (h *Handler) handleUpdate() error {
	h.ensureUpdaterAuthenticated()

	installed, err := h.updater.Update(false)
	if err != nil || installed == "" {
		return err
	}

	cmd := exec.Command(installed, "global", "refresh")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Println(utils.Colorize("[WARNING]", utils.ColorYellow) + " Warning: Couldn't refresh the proxy's config and pages for the new version. Run 'ingot global refresh', or 'ingot global restart' if that fails too.")
	}
	return nil
}

// handleCheckUpdate checks for available updates without installing
func (h *Handler) handleCheckUpdate() error {
	h.ensureUpdaterAuthenticated()

	// Check for updates
	release, isNewer, err := h.updater.CheckForUpdate()
	if err != nil {
		return fmt.Errorf("failed to check for updates: %w", err)
	}

	if !isNewer {
		fmt.Println(utils.Colorize("[SUCCESS]", utils.ColorGreen) + " You are running the latest version")
		return nil
	}

	fmt.Printf("New version available: v%s\n", release.Version)
	if release.Critical {
		fmt.Println(utils.Colorize("[WARNING]", utils.ColorYellow) + " This is a critical security update")
	}
	if release.Notes != "" {
		fmt.Printf("\nRelease notes:\n%s\n", release.Notes)
	}
	fmt.Printf("\nRun 'ingot update' to install the latest version.\n")

	return nil
}

// handleUninstall uninstalls Ingot
func (h *Handler) handleUninstall() error {
	if ok, err := utils.Confirm("Are you sure you want to uninstall Ingot?"); err != nil {
		return err
	} else if !ok {
		fmt.Println("Uninstall cancelled")
		return nil
	}

	fmt.Println("🗑 Uninstalling Ingot...")

	// Shares first: the named tunnel restarts with Docker and would keep
	// the Cloudflare connection open with no ingot left to stop it.
	h.stopAllSharesQuietly()

	// Stop all services
	h.services.Stop()

	// Link relays restart with Docker too.
	h.links.RemoveAllRelays()

	// Remove all projects
	projects, _ := h.projects.List()
	for _, proj := range projects {
		fmt.Printf("Removing project %s...\n", proj.Name)
		h.projects.Remove(true)
	}

	// Remove DNS configuration
	utils.CleanupDNS()

	// Remove binary
	os.Remove(config.IngotBinary)

	// No local configuration directory to remove since we use environment variables only
	fmt.Println(utils.Colorize("[INFO]", utils.ColorBlue) + " Configuration is stored in environment variables and project directories only")

	fmt.Println(utils.Colorize("[SUCCESS]", utils.ColorGreen) + " Ingot uninstalled")
	return nil
}

// handleInit initializes a new project
func (h *Handler) handleInit(args []string) error {
	// Init is now just an alias for start with PHP version selection
	fmt.Println(utils.Colorize("[INFO]", utils.ColorBlue) + " 'ingot init' is deprecated. Using 'ingot start' instead...")
	return h.handleStart(args...)
}

// handleStart starts the current project
func (h *Handler) handleStart(args ...string) error {
	flags, args, err := takeSetupFlags(args)
	if err != nil {
		return err
	}
	name := flags.name
	if name != "" {
		if err := h.projects.UseName(name); err != nil {
			return err
		}
	}

	// Get project info early for cleanup purposes
	proj, err := h.projects.GetCurrentProject()
	if err != nil {
		return err
	}
	if proj.Status == "not initialized" {
		// A linked folder already has its .test address; a container
		// project with the same name would fight it for the vhost.
		l, err := h.ssl.ReadLink(proj.Name)
		if err != nil {
			return err
		}
		if l != nil {
			return fmt.Errorf("'%s' is linked to port %s on this computer. Run 'ingot unlink' first to run it in a container instead", proj.Name, l.Port)
		}
	}

	// Select the image to run first - this has to come before the PHP
	// version prompt below. PHP version only means anything for the
	// prebuilt path (a custom Dockerfile bakes in its own base image, and a
	// custom pull is whatever the pulled image already is), so asking for
	// it before knowing which path was chosen means asking a question
	// that's irrelevant for two of the three choices. Only prompted on
	// first start. Mirrors production Alios's prebuilt/custom-Dockerfile/
	// custom-pull choice (see project.ImageChoice).
	if proj.Status != "not initialized" && flags.any() {
		fmt.Printf(utils.Colorize("[INFO]", utils.ColorBlue)+" '%s' is already set up, so --image, --mount, --port, --server-root and --build-arg are ignored. Change them with 'ingot image', 'ingot mount', 'ingot port' and 'ingot server-root'\n", proj.Name)
	}

	var imageChoice project.ImageChoice
	if proj.Status == "not initialized" && proj.IsApp() {
		choice, err := h.chooseAppImage(proj, flags)
		if err != nil {
			return err
		}
		if choice.Runtime == project.RuntimeApp {
			imageChoice = choice
			proj.Port = choice.Port
		} else {
			// Detection was wrong: carry on as a new PHP project.
			proj.Runtime = project.RuntimePHP
		}
	}
	if proj.Status == "not initialized" && !proj.IsApp() {
		imageChoice.Runtime = proj.Runtime
		if !proj.IsPHP() {
			fmt.Printf(utils.Colorize("[INFO]", utils.ColorBlue)+" Detected %s\n", proj.Kind())
		}

		useDockerfile := false
		mode := flags.image
		if mode == "" && project.HasDockerfile(proj.Path) {
			// A Laravel for Rust app's Dockerfile is usually its release
			// build, which recompiles everything on each rebuild, so offer
			// the dev image first.
			const (
				dockerfile = "Use this project's Dockerfile"
				prebuilt   = "Use a prebuilt image"
				devImage   = "Use the Laravel for Rust dev image"
				pull       = "Pull a different image"
			)
			options := []string{dockerfile, prebuilt, pull}
			if !proj.IsPHP() {
				options = []string{devImage, dockerfile, pull}
			}
			choice, err := utils.Choose("A Dockerfile was found in this project. How should it be used?", options, imageFlagHint)
			if err != nil {
				return err
			}
			mode = map[string]string{dockerfile: "dockerfile", prebuilt: "prebuilt", devImage: "prebuilt", pull: "pull"}[choice]
		}
		switch mode {
		case "dockerfile":
			if !project.HasDockerfile(proj.Path) {
				return fmt.Errorf("--image dockerfile: no Dockerfile found in %s", proj.Path)
			}
			imageChoice.ImageType = "custom"
			imageChoice.ImageSource = "build"
			imageChoice.DockerfilePath = "Dockerfile"
			imageChoice.BuildContext = "."
			buildArgs, err := promptForBuildArgs(filepath.Join(proj.Path, "Dockerfile"), flags.buildArgs)
			if err != nil {
				return err
			}
			imageChoice.BuildArgs = buildArgs
			useDockerfile = true
		case "pull":
			imageChoice.ImageType = "custom"
			imageChoice.ImageSource = "pull"
			imageChoice.ImageURL = flags.imageURL
			if imageChoice.ImageURL == "" {
				url, err := utils.Ask("Image to pull (e.g. myuser/myimage:tag): ", pullURLFlagHint)
				if err != nil {
					return err
				}
				if url == "" {
					return fmt.Errorf("no image specified")
				}
				imageChoice.ImageURL = url
			}
		}
		// A Laravel for Rust app's own image is usually a release build
		// with its binary in the WORKDIR: mounting the folder over it
		// would hide the binary.
		if project.ChoosesMount(proj.Runtime, imageChoice.ImageType) {
			mount, err := chooseMount(flags.mount, imageChoice.ImageSource == "pull")
			if err != nil {
				return err
			}
			imageChoice.Mount = mount
		}

		if proj.IsPHP() && !useDockerfile && imageChoice.ImageType != "custom" {
			if framework := project.DetectFramework(proj.Path); framework != "" {
				fmt.Printf(utils.Colorize("[INFO]", utils.ColorBlue)+" Detected a %s project - using the %s-optimized image\n", framework, framework)
				imageChoice.Framework = framework
			}
		}
	}

	// Select PHP version if not specified - only meaningful for the
	// prebuilt path (a custom Dockerfile or pulled image brings its own PHP
	// version; this CLI doesn't choose it for either), so skip the prompt
	// entirely when imageChoice picked one of those.
	// A Laravel for Rust app has no PHP version and no server root: the
	// binary serves its own public/ folder.
	if !proj.IsPHP() && len(args) > 0 && project.ValidatePHPVersion(args[0]) {
		fmt.Printf(utils.Colorize("[INFO]", utils.ColorBlue)+" Ignoring PHP %s: '%s' is %s\n", args[0], proj.Name, proj.Kind())
	}
	var promptErr error
	phpVersion := startPHPVersion(proj, imageChoice, args, func() string {
		version, err := utils.Choose("Select PHP Version", project.GetAvailablePHPVersions(), phpVersionHint)
		promptErr = err
		return version
	})
	if promptErr != nil {
		return promptErr
	}

	// Collect server root path (default to "/app")
	serverRoot := "/app/public"
	if proj.Status == "not initialized" && proj.IsPHP() {
		// Only asked on first start
		input := flags.serverRoot
		if input == "" {
			input, err = utils.Ask("Enter server root path (default: /app/public): ", serverRootFlagHint)
			if err != nil {
				return err
			}
		}
		if input != "" {
			serverRoot = input
		}
	} else if flags.serverRoot != "" && proj.Status == "not initialized" {
		fmt.Printf(utils.Colorize("[INFO]", utils.ColorBlue)+" Ignoring --server-root: '%s' is %s, which serves its own files\n", proj.Name, proj.Kind())
	}
	if proj.Status == "not initialized" {
		if flags.port != "" && imageChoice.Port == "" {
			fmt.Println(utils.Colorize("[INFO]", utils.ColorBlue) + " Ignoring --port: only an app on its own image listens on a port of its choosing")
		}
		if flags.mount != "" && imageChoice.Mount == "" {
			fmt.Println(utils.Colorize("[INFO]", utils.ColorBlue) + " Ignoring --mount: this image always gets the project folder at /app")
		}
	}

	// Setup cleanup function that will be called on any failure
	//
	// Only a container this start created is removed: an existing one holds
	// the project's settings in its labels, so it's left as it is.
	isNew := proj.Status == "not initialized"
	cleanupOnFailure := func(reason string) {
		if !isNew {
			return
		}
		fmt.Printf(utils.Colorize("[CLEANUP]", utils.ColorCyan)+" Cleaning up after failure: %s\n", reason)
		containerName := proj.Container

		// Try to stop the container first
		if stopErr := h.docker.Run("stop", containerName); stopErr != nil {
			// Don't log if container doesn't exist
			if !strings.Contains(stopErr.Error(), "No such container") {
				fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Failed to stop container: %v\n", stopErr)
			}
		}

		// Force remove the container
		if removeErr := h.docker.Run("rm", "-f", containerName); removeErr != nil {
			// Don't log if container doesn't exist
			if !strings.Contains(removeErr.Error(), "No such container") {
				fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Failed to remove container: %v\n", removeErr)
			}
		}
	}

	// Ensure global services are running
	if err := h.services.EnsureRunning(); err != nil {
		return fmt.Errorf("failed to start global services: %w", err)
	}

	runsOn := "PHP " + shownPHPVersion(phpVersion, proj.PHPVersion, h.config.DefaultPHPVersion)
	if !proj.IsPHP() {
		runsOn = proj.RuntimeName()
	}
	fmt.Printf(utils.Colorize("[STARTING]", utils.ColorCyan)+" Starting project '%s' with %s...\n", proj.Name, runsOn)

	if err := h.projects.Start(phpVersion, imageChoice, serverRoot); err != nil {
		cleanupOnFailure("project start failed")
		return fmt.Errorf("failed to start project: %w", err)
	}

	// The vhost written below imports snippets from the base Caddyfile, and
	// EnsureRunning skips rewriting it when services are already up - after
	// an ingot update that would leave Caddy unable to load the new vhost.
	if err := h.services.WriteBaseConfig(); err != nil {
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Failed to update the base Caddyfile: %v\n", err)
	}

	// The SSL setup below rewrites the vhost, which also clears an `ingot
	// stop`; without SSL, clear it directly (the base config was just
	// written, so skip clearStopped's rewrite).
	if !h.config.EnableSSL {
		if err := h.ssl.SetProjectStopped(proj.Name, false); err != nil {
			fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Failed to re-enable waking for the project: %v\n", err)
		}
	}

	// Setup SSL for project
	if h.config.EnableSSL {
		if err := h.ssl.SetupProjectSSL(proj.Name); err != nil {
			// SSL setup failed - cleanup and return error
			fmt.Printf(utils.Colorize("[ERROR]", utils.ColorRed)+" Failed to setup SSL certificate: %v\n", err)
			cleanupOnFailure("SSL certificate setup failed")

			return fmt.Errorf("project startup failed due to SSL certificate error. Please check:\n"+
				"  1. Caddy container is running (ingot global status)\n"+
				"  2. CA certificate exists (ingot cert verify)\n"+
				"  3. Try running: ingot global restart\n"+
				"Error details: %w", err)
		}

		// The certificate just generated is only valid in the browser if the
		// CA that signed it is trusted on this host - that's a separate,
		// one-time step (`ingot cert install`) that can be skipped or
		// interrupted independently of SSL setup succeeding here. Surface it
		// now rather than let the user discover it as a silent "Not Secure"
		// warning in Chrome.
		if !h.ssl.IsCertificateInstalled() {
			fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow) + " The CA certificate isn't trusted on this machine yet - your browser will show this site as untrusted.\n")
			fmt.Println("   Run 'ingot cert install' to trust it, then restart your browser.")
		}
	}

	// Refresh project status after successful start
	project, err := h.projects.GetCurrentProject()
	if err != nil {
		cleanupOnFailure("failed to get project status after start")
		return fmt.Errorf("failed to get project status: %w", err)
	}

	// Only show success message if we have valid project info
	if project.Status == "running" && project.URL != "" {
		// With SSL on, the vhost just written is the https one.
		if !h.config.EnableSSL {
			h.setAddressesOrWarn(project)
		}
		fmt.Printf(utils.Colorize("[SUCCESS]", utils.ColorGreen)+" Project started successfully with %s\n", project.RuntimeName())
		fmt.Printf(utils.Colorize("[WEB]", utils.ColorBlue)+" Access your project at: %s\n", project.URL)
		return h.showProjectStatus(project)
	}

	// Something went wrong if we get here
	cleanupOnFailure("project started but status is unclear")
	return fmt.Errorf("project started but status is unclear. Run 'ingot status' to check")
}

// renameOldContainers renames project containers made by older versions,
// ingot_php_<name>, to ingot_project_<name>, and points their vhosts at the
// new names. It waits for a waker at this version (Refresh moves it), since
// an older one looks containers up by the old names only. Every lookup
// accepts both names, so a container left unrenamed keeps working.
func (h *Handler) renameOldContainers() {
	current, err := h.services.IdleCurrent()
	if err != nil {
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Project containers keep their old names, which still work: %v\n", err)
		return
	}
	if !current {
		fmt.Println(utils.Colorize("[WARNING]", utils.ColorYellow) + " Project containers keep their old names (ingot_php_<name>) until the idle waker runs this version. Run 'ingot global refresh' again.")
		return
	}
	repoint, err := h.ssl.VhostRepointer()
	if err != nil {
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Project containers keep their old names, which still work: %v\n", err)
		return
	}
	renamed, err := h.projects.RenameOldContainers(repoint)
	if err != nil {
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Project containers keep their old names, which still work: %v\n", err)
	}
	if len(renamed) == 0 {
		return
	}
	if h.docker.IsContainerRunning(config.ProxyContainer()) {
		if err := h.ssl.ReloadCaddy(); err != nil {
			fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Couldn't reload Caddy after renaming project containers: %v. Run 'ingot global restart'.\n", err)
		}
	}
	fmt.Printf(utils.Colorize("[INFO]", utils.ColorBlue)+" Renamed %d project container(s) from ingot_php_<name> to ingot_project_<name>\n", len(renamed))
}

// startPHPVersion is the PHP version `ingot start` asks Start for. A
// non-PHP project has none (""). Otherwise a valid version argument wins,
// as it always has, custom image or not. A new PHP project on the prebuilt
// image is asked (prompt). Everything else gets "", and Start keeps the
// version on the project's container (or the default for a new project),
// so an existing project set with `ingot php` isn't rebuilt on the default
// version.
func startPHPVersion(proj *project.Project, imageChoice project.ImageChoice, args []string, prompt func() string) string {
	if !proj.IsPHP() {
		return ""
	}
	if len(args) > 0 && project.ValidatePHPVersion(args[0]) {
		return args[0]
	}
	if proj.Status == "not initialized" && imageChoice.ImageType != "custom" {
		return prompt()
	}
	return ""
}

// shownPHPVersion is the version the start message names: the one chosen,
// else the one on the project's container, else the default that Start
// uses for a new project with none (such as one on a custom image).
func shownPHPVersion(chosen, stored, defaultVersion string) string {
	if chosen != "" {
		return chosen
	}
	if stored != "" {
		return stored
	}
	return defaultVersion
}

// promptForBuildArgs asks for a value for each ARG a Dockerfile declares
// with no default, rather than silently feeding it something like a
// GITHUB_TOKEN from the environment - a build-arg's value (e.g. a credential for a
// private package registry) isn't necessarily something the user wants used
// for an arbitrary local build without being asked first. Returns nil if the
// Dockerfile declares no such ARGs.
//
// given holds --build-arg values; an arg there isn't asked for, and an
// empty value builds without it.
func promptForBuildArgs(dockerfilePath string, given map[string]string) (map[string]string, error) {
	argNames := project.DetectBuildArgs(dockerfilePath)
	// Before the early return, so a typo is reported even when the
	// Dockerfile needs no args at all.
	for _, name := range slices.Sorted(maps.Keys(given)) {
		if !slices.Contains(argNames, name) {
			fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" --build-arg %s isn't used: --build-arg only sets ARGs the Dockerfile declares without a default\n", name)
		}
	}
	if len(argNames) == 0 {
		return nil, nil
	}

	fmt.Println("This Dockerfile declares build arguments with no default value:")
	buildArgs := make(map[string]string)
	for _, name := range argNames {
		if value, ok := given[name]; ok {
			if value != "" {
				fmt.Printf("  %s: from --build-arg\n", name)
				buildArgs[name] = value
			}
			continue
		}
		if project.IsSecretBuildArg(name) {
			// Set but empty builds without it, as on a rebuild.
			if value, set := project.SecretBuildArgEnv(name); value != "" {
				fmt.Printf("  %s: using %s%s\n", name, project.BuildArgEnvPrefix, strings.ToUpper(name))
				buildArgs[name] = value
				continue
			} else if set {
				fmt.Printf("  %s: %s%s is empty, building without it\n", name, project.BuildArgEnvPrefix, strings.ToUpper(name))
				continue
			}
		}
		value, err := utils.Ask(fmt.Sprintf("  %s (leave blank to skip): ", name), fmt.Sprintf("--build-arg %s=<value> (or %s= to build without it)", name, name))
		if err != nil {
			return nil, err
		}
		if value != "" {
			buildArgs[name] = value
		}
	}
	return buildArgs, nil
}

// chooseAppImage asks, on a new app project's first start, which image to
// run and which port the app listens on. An app has no prebuilt image, so
// it's the project's Dockerfile or one to pull. If detection got it wrong,
// it can run as PHP instead.
func (h *Handler) chooseAppImage(proj *project.Project, flags setupFlags) (project.ImageChoice, error) {
	const (
		useDockerfile = "Use this project's Dockerfile"
		pullImage     = "Pull an image"
		usePHP        = "Run it as a PHP project instead"
	)
	fmt.Println(utils.Colorize("[INFO]", utils.ColorBlue) + " No PHP found: this project runs from its own image")

	options := []string{pullImage, usePHP}
	if project.HasDockerfile(proj.Path) {
		options = []string{useDockerfile, pullImage, usePHP}
	}

	choice := project.ImageChoice{Runtime: project.RuntimeApp, ImageType: "custom"}
	defaultPort := ""
	selected := map[string]string{"dockerfile": useDockerfile, "pull": pullImage, "prebuilt": usePHP}[flags.image]
	if selected == "" {
		var err error
		if selected, err = utils.Choose("Which image should it run?", options, appImageFlagHint); err != nil {
			return choice, err
		}
	}
	switch selected {
	case useDockerfile:
		dockerfile := filepath.Join(proj.Path, "Dockerfile")
		if !project.HasDockerfile(proj.Path) {
			return choice, fmt.Errorf("--image dockerfile: no Dockerfile found in %s", proj.Path)
		}
		choice.ImageSource = "build"
		choice.DockerfilePath = "Dockerfile"
		choice.BuildContext = "."
		buildArgs, err := promptForBuildArgs(dockerfile, flags.buildArgs)
		if err != nil {
			return choice, err
		}
		choice.BuildArgs = buildArgs
		defaultPort = project.DockerfileExposedPort(dockerfile)
	case pullImage:
		choice.ImageSource = "pull"
		choice.ImageURL = flags.imageURL
		if choice.ImageURL == "" {
			url, err := utils.Ask("Image to pull (e.g. myuser/myimage:tag): ", pullURLFlagHint)
			if err != nil {
				return choice, err
			}
			choice.ImageURL = url
		}
		if choice.ImageURL == "" {
			return choice, fmt.Errorf("no image specified")
		}
		defaultPort = h.projects.ImageExposedPort(choice.ImageURL)
	default:
		return project.ImageChoice{Runtime: project.RuntimePHP}, nil
	}

	var err error
	if choice.Port, err = choosePort(flags.port, defaultPort); err != nil {
		return choice, err
	}
	if choice.Mount, err = chooseMount(flags.mount, choice.ImageSource == "pull"); err != nil {
		return choice, err
	}
	return choice, nil
}

// chooseMount returns how an app's code (or a Laravel for Rust app's, on
// its own image) reaches its container: the --mount value when given, else
// the answer to a question. A Dockerfile is usually the app's build, so
// running what it built comes first; a pulled image is more often a stock
// runtime (node, golang) that needs the code mounted.
func chooseMount(given string, pulled bool) (string, error) {
	if given != "" {
		return given, nil
	}
	const (
		asBuilt = "Run what the image built (run 'ingot rebuild' after changes)"
		mounted = "Mount this folder at the image's working directory (for a dev server that reloads on changes)"
	)
	options := []string{asBuilt, mounted}
	if pulled {
		options = []string{mounted, asBuilt}
	}
	choice, err := utils.Choose("How should the container get your code?", options, mountFlagHint)
	if err != nil {
		return "", err
	}
	if choice == mounted {
		return project.MountWorkdir, nil
	}
	return project.MountNone, nil
}

// choosePort returns the port the app listens on: the --port value when
// given, else the answer to a question offering the one its image exposes,
// else 80, asked until it's valid.
func choosePort(given, exposed string) (string, error) {
	if given != "" {
		return given, nil
	}
	def := exposed
	if def == "" {
		def = project.DefaultPort
	}
	for {
		input, err := utils.Ask(fmt.Sprintf("Port the app listens on inside its container (default: %s): ", def), portFlagHint)
		if err != nil {
			return "", err
		}
		if input == "" {
			return def, nil
		}
		if project.ValidatePort(input) {
			return input, nil
		}
		fmt.Println(utils.Colorize("[ERROR]", utils.ColorRed) + " Enter a number from 1 to 65535")
	}
}

// handleImage switches the current project's image mode (prebuilt, build
// from its Dockerfile, or pull a specific image) without needing to remove
// and recreate the project from scratch - the same switch handleStart offers
// on first init, available again any time after.
func (h *Handler) handleImage(args []string) error {
	flags, args, err := takeSetupFlags(args)
	if err != nil {
		return err
	}
	if flags.name != "" || flags.image != "" || flags.serverRoot != "" {
		return fmt.Errorf("ingot image takes the mode as an argument (ingot image prebuilt|dockerfile|pull <image>), and only --port, --mount and --build-arg")
	}
	proj, err := h.projects.GetCurrentProject()
	if err != nil {
		return err
	}

	if proj.Status == "not initialized" {
		return fmt.Errorf("project not initialized. Run 'ingot start' first")
	}

	mode := ""
	if len(args) > 0 {
		mode = args[0]
	} else {
		modes := []string{"prebuilt", "dockerfile", "pull"}
		if proj.IsApp() {
			modes = []string{"dockerfile", "pull"} // an app has no prebuilt image
		}
		if mode, err = utils.Choose("Switch to which image mode?", modes, "a mode: ingot image prebuilt|dockerfile|pull <image>"); err != nil {
			return err
		}
	}

	var imageChoice project.ImageChoice
	switch mode {
	case "prebuilt":
		if proj.IsApp() {
			return fmt.Errorf("'%s' is %s, and there's no prebuilt one. Use 'ingot image dockerfile' or 'ingot image pull <image>'", proj.Name, proj.Kind())
		}
		imageChoice.ImageType = "prebuilt"
		if !proj.IsPHP() {
			break
		}
		if framework := project.DetectFramework(proj.Path); framework != "" {
			fmt.Printf(utils.Colorize("[INFO]", utils.ColorBlue)+" Detected a %s project - using the %s-optimized image\n", framework, framework)
			imageChoice.Framework = framework
		}

	case "dockerfile":
		if !project.HasDockerfile(proj.Path) {
			return fmt.Errorf("no Dockerfile found in %s", proj.Path)
		}
		imageChoice.ImageType = "custom"
		imageChoice.ImageSource = "build"
		imageChoice.DockerfilePath = "Dockerfile"
		imageChoice.BuildContext = "."
		if imageChoice.BuildArgs, err = promptForBuildArgs(filepath.Join(proj.Path, "Dockerfile"), flags.buildArgs); err != nil {
			return err
		}

	case "pull":
		imageURL := ""
		if len(args) > 1 {
			imageURL = args[1]
		} else {
			if imageURL, err = utils.Ask("Image to pull (e.g. myuser/myimage:tag): ", "the image: ingot image pull <image>"); err != nil {
				return err
			}
		}
		if imageURL == "" {
			return fmt.Errorf("no image specified")
		}
		imageChoice.ImageType = "custom"
		imageChoice.ImageSource = "pull"
		imageChoice.ImageURL = imageURL

	default:
		return fmt.Errorf("unknown image mode '%s'. Use: prebuilt, dockerfile, or pull", mode)
	}

	// A different image may listen somewhere else: offer its port, falling
	// back to the one the project uses now.
	if proj.IsApp() {
		exposed := ""
		if imageChoice.ImageSource == "build" {
			exposed = project.DockerfileExposedPort(filepath.Join(proj.Path, imageChoice.DockerfilePath))
		} else {
			exposed = h.projects.ImageExposedPort(imageChoice.ImageURL)
		}
		if exposed == "" {
			exposed = proj.AppPort()
		}
		if imageChoice.Port, err = choosePort(flags.port, exposed); err != nil {
			return err
		}
	}
	if project.ChoosesMount(proj.Runtime, imageChoice.ImageType) {
		// The new image may need the code mounted where the old one
		// didn't, or the other way round.
		if imageChoice.Mount, err = chooseMount(flags.mount, imageChoice.ImageSource == "pull"); err != nil {
			return err
		}
	}

	fmt.Printf(utils.Colorize("[RESTARTING]", utils.ColorCyan)+" Switching '%s' to %s...\n", proj.Name, mode)
	if err := h.projects.ChangeImage(imageChoice); err != nil {
		return fmt.Errorf("failed to switch image: %w", err)
	}
	if imageChoice.Port != "" && imageChoice.Port != proj.AppPort() {
		h.retargetPort(proj.Name, imageChoice.Port)
	}

	h.clearStopped(proj.Name)
	fmt.Println(utils.Colorize("[SUCCESS]", utils.ColorGreen) + " Image switched successfully")
	updated, err := h.projects.GetCurrentProject()
	if err != nil {
		return err
	}
	return h.showProjectStatus(updated)
}

// handleStop stops the current project until the next `ingot start`: it
// ends the share and marks the vhost stopped, so a visit doesn't start it
// again the way it would a project that went to sleep for being idle.
func (h *Handler) handleStop() error {
	return h.stopProject(true)
}

// stopProject stops the current project. A restart passes manual=false: the
// project is coming straight back, so its share keeps working (the tunnel
// points at Caddy, not the container, so it keeps its URL) and its vhost
// isn't marked stopped.
func (h *Handler) stopProject(manual bool) error {
	project, err := h.projects.GetCurrentProject()
	if err != nil {
		return err
	}
	// Before anything else: stopping ends the share, and a linked app isn't
	// Ingot's to stop.
	if project.Status == "not initialized" {
		l, err := h.ssl.ReadLink(project.Name)
		if errors.Is(err, ssl.ErrLinkUnreadable) {
			return err
		}
		if err == nil && l != nil {
			return fmt.Errorf("'%s' is linked to port %s. Ingot doesn't run the app, so stop or restart it yourself. Run 'ingot unlink' to stop serving it", project.Name, l.Port)
		}
	}

	fmt.Printf(utils.Colorize("[STOPPING]", utils.ColorYellow)+" Stopping project '%s'...\n", project.Name)

	// Mark the vhost stopped before stopping the container: while the app
	// shuts down Caddy's requests fail, and with the wake snippet still in
	// place a polling tab would have the waker start it straight back up.
	marked := false
	if manual {
		h.stopShareQuietly(project.Name)
		if err := h.markStopped(project.Name, true); err != nil {
			fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Failed to mark the project stopped, so a visit may start it again: %v\n", err)
		} else {
			marked = true
		}
	}

	if err := h.projects.Stop(); err != nil {
		// Still running: don't leave it marked stopped, or once it next
		// goes idle a visit would show the "stopped" page.
		if marked {
			h.ssl.SetProjectStopped(project.Name, false)
		}
		return fmt.Errorf("failed to stop project: %w", err)
	}

	fmt.Println(utils.Colorize("[SUCCESS]", utils.ColorGreen) + " Project stopped")
	if marked {
		fmt.Println("  It stays stopped until 'ingot start'.")
	}
	return nil
}

// handleRestart restarts the current project
func (h *Handler) handleRestart() error {
	if err := h.stopProject(false); err != nil {
		return err
	}
	if err := h.handleStart(); err != nil {
		// The share was kept for the project coming back; it didn't.
		h.stopShareQuietly(h.currentProjectName())
		return err
	}
	return nil
}

// handleRebuild forces the current project's container to be recreated from
// a freshly resolved image. Start already detects a stale prebuilt/pulled
// image on its own; this is for when you've just edited a custom Dockerfile
// (image=build) and want that picked up immediately rather than only on the
// next PHP-version change.
func (h *Handler) handleRebuild() error {
	project, err := h.projects.GetCurrentProject()
	if err != nil {
		return err
	}

	if err := h.projects.Rebuild(); err != nil {
		return fmt.Errorf("failed to rebuild project: %w", err)
	}

	h.clearStopped(project.Name)
	fmt.Printf(utils.Colorize("[SUCCESS]", utils.ColorGreen)+" '%s' rebuilt and running\n", project.Name)
	return nil
}

// handleRemove removes the current project
func (h *Handler) handleRemove() error {
	project, err := h.projects.GetCurrentProject()
	if err != nil {
		return err
	}

	if project.Status == "not initialized" {
		if l, err := h.ssl.ReadLink(project.Name); err == nil && l != nil {
			return fmt.Errorf("'%s' is linked to port %s, not run by Ingot. Run 'ingot unlink' to remove the link", project.Name, l.Port)
		}
		return fmt.Errorf("no project to remove")
	}

	if ok, err := utils.Confirm(fmt.Sprintf("Remove project '%s'?", project.Name)); err != nil {
		return err
	} else if !ok {
		fmt.Println("Remove cancelled")
		return nil
	}

	fmt.Printf("🗑 Removing project '%s'...\n", project.Name)

	// Remove SSL certificates and vhost configuration
	fmt.Println("🔒 Cleaning up SSL certificates...")
	if err := h.ssl.RemoveProjectSSL(project.Name); err != nil {
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Failed to clean up SSL certificates: %v\n", err)
	}

	fmt.Println(utils.Colorize("[WEB]", utils.ColorBlue) + " Removing vhost configuration...")
	if err := h.ssl.RemoveProjectVhost(project.Name); err != nil {
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Failed to remove vhost configuration: %v\n", err)
	}

	h.stopShareQuietly(project.Name)

	// Remove project
	if err := h.projects.Remove(true); err != nil {
		return fmt.Errorf("failed to remove project: %w", err)
	}

	fmt.Println(utils.Colorize("[SUCCESS]", utils.ColorGreen) + " Project removed")
	return nil
}

// handleStatus shows the current status
func (h *Handler) handleStatus() error {
	return h.showStatus()
}

// handleList lists all projects
func (h *Handler) handleList() error {
	projects, err := h.projects.List()
	if err != nil {
		return fmt.Errorf("failed to list projects: %w", err)
	}
	h.setAddressesOrWarn(projects...)
	links, err := h.ssl.ListLinks()
	if err != nil {
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Couldn't read linked projects: %v\n", err)
	}
	// Telling asleep from stopped costs a throwaway container, so only look
	// (once) when some project is down and ingot_idle could wake it. If the
	// vhosts can't be read, call none of them asleep rather than all of
	// them.
	waking := false
	var stopped map[string]bool
	if h.docker.IsContainerRunning(services.IdleContainer()) {
		for _, proj := range projects {
			if proj.Status == "stopped" {
				if s, err := h.ssl.StoppedProjects(); err == nil {
					waking, stopped = true, s
				}
				break
			}
		}
	}
	isAsleep := func(proj *project.Project) bool {
		return proj.Status == "stopped" && waking && !stopped[proj.Name]
	}

	if h.json {
		out := listJSON{Projects: []projectJSON{}, Links: []linkJSON{}}
		for _, proj := range projects {
			out.Projects = append(out.Projects, toProjectJSON(proj, isAsleep(proj)))
		}
		for _, l := range links {
			out.Links = append(out.Links, toLinkJSON(l, listening(l.Port)))
		}
		return h.emit(out)
	}

	if len(projects) == 0 && len(links) == 0 {
		fmt.Println("No projects found")
		return nil
	}

	fmt.Printf("Found %d project(s):\n\n", len(projects)+len(links))
	for _, proj := range projects {
		asleep := isAsleep(proj)
		fmt.Printf("  %s (%s)\n", proj.Name, h.formatProjectStatus(proj.Status, asleep))
		fmt.Printf("    Runtime: %s\n", proj.RuntimeName())
		fmt.Printf("    Path: %s\n", proj.Path)
		if proj.Status == "running" || asleep {
			fmt.Printf("    URL: %s\n", proj.URL)
		}
		fmt.Println()
	}
	for _, l := range links {
		fmt.Printf("  %s (%s)\n", l.Project, utils.Colorize("[LINKED]", utils.ColorBlue))
		h.printLink(l, "    ")
		fmt.Println()
	}

	return nil
}

// handlePHPVersion changes PHP version for the current project
func (h *Handler) handlePHPVersion(args []string) error {
	proj, err := h.projects.GetCurrentProject()
	if err != nil {
		return err
	}

	if proj.Status == "not initialized" {
		return fmt.Errorf("project not initialized. Run 'ingot start' first")
	}

	if !proj.IsPHP() {
		return fmt.Errorf("'%s' is %s, which has no PHP version", proj.Name, proj.Kind())
	}

	// PHP version only means anything on the prebuilt path - it's just the
	// tag on ghcr.io/aliasproject/php. A custom Dockerfile or pulled image
	// brings its own PHP version baked in, so changing this label wouldn't
	// actually change anything running; better to say so plainly than let
	// someone pick a version and wonder why nothing happened.
	if proj.ImageType == "custom" {
		fmt.Printf(utils.Colorize("[INFO]", utils.ColorBlue)+" '%s' is running a custom image (%s), not the prebuilt PHP image - PHP version isn't something ingot controls here.\n", proj.Name, proj.ImageSource)
		fmt.Println("Run 'ingot image prebuilt' first if you want to switch back and manage the PHP version through ingot.")
		return nil
	}

	fmt.Printf("Current PHP version: %s\n", proj.PHPVersion)

	// Select new version
	newVersion := ""
	if len(args) > 0 && project.ValidatePHPVersion(args[0]) {
		newVersion = args[0]
	} else {
		if newVersion, err = utils.Choose("Select new PHP version", project.GetAvailablePHPVersions(), "a version: ingot php 8.4"); err != nil {
			return err
		}
	}

	if newVersion == proj.PHPVersion {
		fmt.Printf(utils.Colorize("[SUCCESS]", utils.ColorGreen)+" Already using PHP %s\n", newVersion)
		return nil
	}

	fmt.Printf(utils.Colorize("[RESTARTING]", utils.ColorCyan)+" Changing PHP version to %s...\n", newVersion)

	if err := h.projects.ChangePHPVersion(newVersion); err != nil {
		return fmt.Errorf("failed to change PHP version: %w", err)
	}

	h.clearStopped(proj.Name)
	fmt.Printf(utils.Colorize("[SUCCESS]", utils.ColorGreen)+" PHP version changed to %s\n", newVersion)
	fmt.Println("Run 'ingot start' to start with the new version")
	return nil
}

// handleServerRoot changes server root for the current project
func (h *Handler) handleServerRoot(args []string) error {
	proj, err := h.projects.GetCurrentProject()
	if err != nil {
		return err
	}

	if proj.Status == "not initialized" {
		return fmt.Errorf("project not initialized. Run 'ingot start' first")
	}

	if !proj.IsPHP() {
		return fmt.Errorf("'%s' is %s, which serves its own files and has no server root", proj.Name, proj.Kind())
	}

	// Get current server root from config
	currentServerRoot := proj.ServerRoot
	if currentServerRoot == "" {
		currentServerRoot = "public" // default
	}

	fmt.Printf("Current server root: %s\n", currentServerRoot)

	// Get new server root
	newServerRoot := ""
	if len(args) > 0 && args[0] != "" {
		newServerRoot = args[0]
	} else {
		input, err := utils.Ask("Enter new server root path: ", "a path: ingot server-root public")
		if err != nil {
			return err
		}
		if input == "" {
			fmt.Println(utils.Colorize("[ERROR]", utils.ColorRed) + " Server root cannot be empty")
			return nil
		}
		newServerRoot = input
	}

	if newServerRoot == currentServerRoot {
		fmt.Printf(utils.Colorize("[SUCCESS]", utils.ColorGreen)+" Already using server root: %s\n", newServerRoot)
		return nil
	}

	fmt.Printf(utils.Colorize("[RESTARTING]", utils.ColorCyan)+" Changing server root to %s...\n", newServerRoot)

	if err := h.projects.ChangeServerRoot(newServerRoot); err != nil {
		return fmt.Errorf("failed to change server root: %w", err)
	}

	fmt.Printf(utils.Colorize("[SUCCESS]", utils.ColorGreen)+" Server root changed to %s\n", newServerRoot)
	if proj.Status != "running" {
		fmt.Println("Run 'ingot start' to start with the new server root")
	}
	return nil
}

// handleEnv manages the env vars injected into the project container:
//
//	ingot env list
//	ingot env set KEY=VALUE [KEY2=VALUE2 ...]
//	ingot env unset KEY [KEY2 ...]
//
// Values persist in the container's ingot.project.env label; set/unset
// recreate the container so the change takes effect immediately.
func (h *Handler) handleEnv(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("missing env subcommand. Use: env list | env set KEY=VALUE ... | env unset KEY ...")
	}

	proj, err := h.projects.GetCurrentProject()
	if err != nil {
		return err
	}

	if proj.Status == "not initialized" {
		return fmt.Errorf("project not initialized. Run 'ingot start' first")
	}

	switch args[0] {
	case "list", "ls":
		if h.json {
			env := proj.Env
			if env == nil {
				env = map[string]string{}
			}
			return h.emit(envJSON{Project: proj.Name, Env: env})
		}
		if len(proj.Env) == 0 {
			fmt.Println("No env vars set. Use 'ingot env set KEY=VALUE' to add one")
			return nil
		}
		for _, key := range project.SortedEnvKeys(proj.Env) {
			fmt.Printf("%s=%s\n", key, proj.Env[key])
		}
		return nil

	case "set":
		if len(args) < 2 {
			return fmt.Errorf("missing env vars. Use: env set KEY=VALUE [KEY2=VALUE2 ...]")
		}
		vars := make(map[string]string, len(args)-1)
		for _, arg := range args[1:] {
			key, value, err := project.ParseEnvPair(arg)
			if err != nil {
				return err
			}
			vars[key] = value
		}

		if err := h.projects.SetEnv(vars); err != nil {
			return fmt.Errorf("failed to set env vars: %w", err)
		}

		for _, key := range project.SortedEnvKeys(vars) {
			fmt.Printf(utils.Colorize("[SUCCESS]", utils.ColorGreen)+" Set %s\n", key)
		}
		h.printEnvApplied(proj)
		return nil

	case "unset", "rm", "remove":
		if len(args) < 2 {
			return fmt.Errorf("missing keys. Use: env unset KEY [KEY2 ...]")
		}
		keys := args[1:]
		var missing []string
		for _, key := range keys {
			if _, ok := proj.Env[key]; !ok {
				missing = append(missing, key)
			}
		}
		for _, key := range missing {
			fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" %s is not set\n", key)
		}
		if len(missing) == len(keys) {
			return nil
		}

		if err := h.projects.UnsetEnv(keys); err != nil {
			return fmt.Errorf("failed to unset env vars: %w", err)
		}

		for _, key := range keys {
			if _, ok := proj.Env[key]; ok {
				fmt.Printf(utils.Colorize("[SUCCESS]", utils.ColorGreen)+" Unset %s\n", key)
			}
		}
		h.printEnvApplied(proj)
		return nil

	default:
		return fmt.Errorf("unknown env subcommand %q. Use: env list | env set KEY=VALUE ... | env unset KEY ...", args[0])
	}
}

// printEnvApplied tells the user what SetEnv/UnsetEnv just did to the
// container, based on the state it was in before the change.
func (h *Handler) printEnvApplied(proj *project.Project) {
	if proj.Status == "running" {
		fmt.Println(utils.Colorize("[RESTARTING]", utils.ColorCyan) + " Container recreated to apply the change")
	} else {
		fmt.Println("Run 'ingot start' to start with the new env vars")
	}
}

// handleContainerExec executes a command in the project container (for backward compatibility)
func (h *Handler) handleContainerExec(command string, args []string) error {
	project, err := h.projects.GetCurrentProject()
	if err != nil {
		return err
	}

	if project.Status == "not initialized" {
		return fmt.Errorf("unknown command: %s (project not initialized)", command)
	}

	if err := h.wakeForCommand(); err != nil {
		return err
	}

	// Prepare command for execution
	execCommand := append([]string{command}, args...)
	err = h.projects.Exec(execCommand, true)
	if err != nil {
		// If the error indicates the command wasn't found, provide a helpful message
		if strings.Contains(err.Error(), "not found") {
			return fmt.Errorf("'%s' is not an ingot command or available in the container\nTry 'ingot help' for available commands or 'ingot shell' to explore the container", command)
		}
	}
	return err
}

// handleExec explicitly executes a command in the project container
func (h *Handler) handleExec(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("no command specified. Usage: ingot exec <command> [args...]")
	}

	project, err := h.projects.GetCurrentProject()
	if err != nil {
		return err
	}

	if project.Status == "not initialized" {
		return fmt.Errorf("project not initialized. Run 'ingot start' first")
	}

	if err := h.wakeForCommand(); err != nil {
		return err
	}

	err = h.projects.Exec(args, false)
	if err != nil {
		// The project manager already provides a good error message
		return err
	}
	return nil
}

// handleShell opens an interactive shell in the project container
func (h *Handler) handleShell(args []string) error {
	fs := flag.NewFlagSet("shell", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	userFlag := fs.String("user", "", "Run the shell as a specific user (name or uid:gid). Defaults to your host user.")

	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("shell: %w", err)
	}

	project, err := h.projects.GetCurrentProject()
	if err != nil {
		return err
	}

	if project.Status == "not initialized" {
		return fmt.Errorf("project not initialized. Run 'ingot start' first")
	}

	if err := h.wakeForCommand(); err != nil {
		return err
	}

	if *userFlag != "" {
		fmt.Printf("📂 Opening shell in %s container as user '%s'...\n", project.Name, *userFlag)
	} else {
		fmt.Printf("📂 Opening shell in %s container...\n", project.Name)
	}

	return h.projects.OpenShell(*userFlag)
}

// logsOptions are `ingot logs [container] [--no-follow] [--tail N]`.
type logsOptions struct {
	container string // "" for the current project's
	follow    bool
	tail      string // "" for all lines
}

// parseLogsArgs reads the logs flags. Following is the default; an agent
// or script passes --no-follow to get the lines so far and an exit.
func parseLogsArgs(args []string) (logsOptions, error) {
	opts := logsOptions{follow: true}
	tailGiven := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--no-follow":
			opts.follow = false
		case a == "-f" || a == "--follow":
			opts.follow = true
		case a == "--tail" || a == "-n":
			if i+1 >= len(args) {
				return opts, fmt.Errorf("%s needs a number of lines", a)
			}
			i++
			opts.tail, tailGiven = args[i], true
		case strings.HasPrefix(a, "--tail="):
			opts.tail, tailGiven = strings.TrimPrefix(a, "--tail="), true
		case strings.HasPrefix(a, "-"):
			return opts, fmt.Errorf("unknown logs option %s. Use: ingot logs [container] [--no-follow] [--tail N]", a)
		case opts.container == "":
			opts.container = a
		default:
			return opts, fmt.Errorf("logs takes one container, got %s and %s", opts.container, a)
		}
	}
	if tailGiven {
		// Digits only (Atoi would also take "+5", which goes to docker as
		// is), and some: an empty value (an unset $N) isn't "everything".
		if opts.tail == "" || len(opts.tail) > 9 || strings.Trim(opts.tail, "0123456789") != "" {
			return opts, fmt.Errorf("--tail needs a number of lines, got %q", opts.tail)
		}
	}
	return opts, nil
}

// dockerArgs are the `docker logs` arguments for container.
func (o logsOptions) dockerArgs(container string) []string {
	args := []string{"logs"}
	if o.follow {
		args = append(args, "-f")
	}
	if o.tail != "" {
		args = append(args, "--tail", o.tail)
	}
	return append(args, container)
}

// handleLogs shows container logs
func (h *Handler) handleLogs(args []string) error {
	opts, err := parseLogsArgs(args)
	if err != nil {
		return err
	}

	container := opts.container
	if container == "" {
		// Show project logs
		project, err := h.projects.GetCurrentProject()
		if err != nil {
			return err
		}

		if project.Status == "not initialized" {
			return fmt.Errorf("project not initialized")
		}
		container = project.Container
	} else if !config.Owns(container) {
		// Show specific container logs. "proxy" and "ingot_proxy" both
		// mean this namespace's proxy; a name outside the namespace is
		// never read.
		container = config.Name(strings.TrimPrefix(container, "ingot_"))
	}

	return h.docker.StreamOutput(
		func(line string) { fmt.Println(line) },
		opts.dockerArgs(container)...,
	)
}

// handleNetworkHelp shows network configuration help
func (h *Handler) handleNetworkHelp() error {
	hostIP, err := services.GetHostIP()
	if err != nil {
		fmt.Println("Could not determine host IP address")
		return nil
	}

	fmt.Printf("Host IP: %s\n\n", hostIP)
	fmt.Println("NETWORK ACCESS OPTIONS:")
	fmt.Println("\n1. Router DNS Configuration (Recommended):")
	fmt.Printf("   Configure your router to forward *.test domains to %s:%s\n", hostIP, h.config.Ports().DNS)
	fmt.Println("\n2. Device DNS Configuration:")
	fmt.Printf("   Set your device's DNS server to %s\n", hostIP)
	fmt.Println("\n3. Direct IP Access:")
	fmt.Printf("   Access projects directly via http://%s or https://%s\n", hostIP, hostIP)
	fmt.Println("\n4. Hosts File (Manual):")
	fmt.Println("   Add entries to your hosts file for each project:")
	fmt.Printf("   %s    project-name.test\n", hostIP)

	return nil
}

// handleDNSCleanup cleans up DNS configuration
func (h *Handler) handleDNSCleanup() error {
	fmt.Println(utils.Colorize("[CLEANUP]", utils.ColorCyan) + " Cleaning up DNS configuration...")
	if err := utils.CleanupDNS(); err != nil {
		return fmt.Errorf("failed to cleanup DNS: %w", err)
	}
	fmt.Println(utils.Colorize("[SUCCESS]", utils.ColorGreen) + " DNS configuration cleaned up")
	return nil
}

// handleDNSSetup sets up DNS resolver configuration for .test domains
func (h *Handler) handleDNSSetup() error {
	fmt.Println(utils.Colorize("[NETWORK]", utils.ColorCyan) + " Setting up DNS resolver for .test domains...")
	if err := utils.SetupTestDomainResolver(); err != nil {
		return fmt.Errorf("failed to setup DNS resolver: %w", err)
	}
	fmt.Println(utils.Colorize("[SUCCESS]", utils.ColorGreen) + " DNS resolver configured. .test domains will now resolve correctly.")
	return nil
}

// handleDatabaseAdd adds a database service. args are an optional type and
// version; whatever is missing is asked for.
func (h *Handler) handleDatabaseAdd(args []string) error {
	if len(args) > 2 {
		return fmt.Errorf("too many arguments. Usage: ingot database add [type] [version]")
	}

	var dbType string
	if len(args) > 0 {
		if dbType = services.ParseDatabaseType(args[0]); dbType == "" {
			return fmt.Errorf("unknown database type %q: use mysql or postgresql", args[0])
		}
	} else {
		choice, err := utils.Choose("Select database type", []string{"MySQL", "PostgreSQL"}, "the type and version: ingot database add mysql 9.7")
		if err != nil {
			return err
		}
		dbType = services.ParseDatabaseType(choice)
	}
	selected := services.DatabaseDisplayName(dbType)
	// The database type is also its name (ingot_mysql, ingot_postgresql).
	name := dbType

	versions := services.DatabaseVersions[dbType]
	var version string
	if len(args) > 1 {
		version = args[1]
		if !slices.Contains(versions, version) {
			return fmt.Errorf("%s %s isn't offered. Choose one of: %s", selected, version, strings.Join(versions, ", "))
		}
	} else {
		var err error
		if version, err = utils.Choose(fmt.Sprintf("Select %s version", selected), versions, fmt.Sprintf("the version (%s): ingot database add %s %s", strings.Join(versions, ", "), dbType, versions[0])); err != nil {
			return err
		}
	}

	fmt.Printf(utils.Colorize("[STARTING]", utils.ColorCyan)+" Adding %s '%s' (version %s)...\n", selected, name, version)

	if err := h.services.AddDatabase(name, dbType, version); err != nil {
		return fmt.Errorf("failed to add database: %w", err)
	}

	// Database port will be assigned automatically and shown by AddDatabase
	if dbType == "mysql" {
		fmt.Println(utils.Colorize("[USER]", utils.ColorCyan) + " User: root (no password)")
	} else {
		fmt.Println(utils.Colorize("[USER]", utils.ColorCyan) + " User: ingot, Password: ingot, Database: ingot")
	}

	return nil
}

// handleDatabaseRemove removes a database service: the one named in args
// (mysql or postgresql), or the one chosen from a list.
func (h *Handler) handleDatabaseRemove(args []string) error {
	if len(args) > 1 {
		return fmt.Errorf("too many arguments. Usage: ingot database remove [mysql|postgresql]")
	}
	databases, err := h.services.GetDatabases()
	if err != nil {
		return fmt.Errorf("failed to get databases: %w", err)
	}

	if len(databases) == 0 {
		fmt.Println("No databases configured")
		return nil
	}

	// Create list with database info
	dbOptions := make([]string, len(databases))
	for i, db := range databases {
		// Show name, type, and status
		dbType := "MySQL"
		if strings.Contains(db.Image, "postgres") {
			dbType = "PostgreSQL"
		}
		status := "stopped"
		if db.Status == "running" {
			status = "running"
		}
		dbOptions[i] = fmt.Sprintf("%s (%s - %s)", db.Name, dbType, status)
	}

	var selectedName string
	if len(args) == 1 {
		selectedName = services.ParseDatabaseType(args[0])
		found := false
		for _, db := range databases {
			found = found || db.Name == selectedName
		}
		if !found {
			names := make([]string, len(databases))
			for i, db := range databases {
				names[i] = db.Name
			}
			return fmt.Errorf("no database %q. Configured: %s", args[0], strings.Join(names, ", "))
		}
	} else {
		selected, err := utils.Choose("Select database to remove", dbOptions, "the database: ingot database remove <mysql|postgresql>")
		if err != nil {
			return err
		}
		// Extract the name from the selection
		selectedName = strings.Split(selected, " (")[0]
	}

	if ok, err := utils.Confirm(fmt.Sprintf("Remove database '%s'? Its data is kept.", selectedName)); err != nil {
		return err
	} else if !ok {
		fmt.Println("Remove cancelled")
		return nil
	}

	fmt.Printf(utils.Colorize("[REMOVING]", utils.ColorYellow)+" Removing '%s'...\n", selectedName)

	volume, err := h.services.RemoveDatabase(selectedName)
	if err != nil {
		return fmt.Errorf("failed to remove database: %w", err)
	}

	fmt.Printf(utils.Colorize("[SUCCESS]", utils.ColorGreen)+" Database '%s' removed. Its data is kept in the Docker volume %s: 'ingot database add' with the same version uses it again, and 'docker volume rm %s' deletes it.\n", selectedName, volume, volume)
	return nil
}

// handleDatabaseList lists database services
func (h *Handler) handleDatabaseList() error {
	databases, err := h.services.GetDatabases()
	if err != nil {
		return fmt.Errorf("failed to get databases: %w", err)
	}
	if h.json {
		return h.emit(toDatabasesJSON(databases))
	}

	if len(databases) == 0 {
		fmt.Println("No databases configured")
		fmt.Println("\nUse 'ingot database add' to add a database")
		return nil
	}

	fmt.Printf("Found %d database(s):\n\n", len(databases))
	for _, db := range databases {
		status := utils.Colorize("[STOPPED]", utils.ColorRed) + " stopped"
		if db.Status == "running" {
			status = utils.Colorize("[RUNNING]", utils.ColorGreen) + " running"
		}

		// Determine database type from image
		dbType := "MySQL"
		if strings.Contains(db.Image, "postgres") {
			dbType = "PostgreSQL"
		}

		fmt.Printf("  %s (%s) - %s\n", db.Name, dbType, status)
		fmt.Printf("    Image: %s\n", db.Image)
		if len(db.Ports) > 0 {
			fmt.Printf("    Port: %s\n", strings.Join(db.Ports, ", "))
		}
		fmt.Println()
	}

	return nil
}

// Helper methods for displaying information

func (h *Handler) showVersion() error {
	if h.json {
		return h.emit(newVersionJSON())
	}
	fmt.Printf("Ingot v%s\n", config.Version)
	return nil
}

func (h *Handler) showHelp() error {
	ShowHelp()
	return nil
}

// setAddresses gives each project that's served over HTTP only (`ingot cert
// remove`) its http:// address. It costs one throwaway container however
// many projects there are, so only commands that show or use the address
// call it. On an error the projects keep their https addresses.
func (h *Handler) setAddresses(projects ...*project.Project) error {
	if len(projects) == 0 {
		return nil
	}
	httpOnly, err := h.ssl.HTTPOnlyProjects()
	if err != nil {
		return err
	}
	for _, p := range projects {
		if httpOnly[p.Name] {
			p.URL = h.config.SiteURL(p.Name, false)
		}
	}
	return nil
}

// setAddressesOrWarn is setAddresses for text output.
func (h *Handler) setAddressesOrWarn(projects ...*project.Project) {
	if err := h.setAddresses(projects...); err != nil {
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: The address may be wrong: %v\n", err)
	}
}

func (h *Handler) showStatus() error {
	if h.json {
		return h.emit(h.statusJSON())
	}
	fmt.Printf("Ingot v%s - System Status\n", config.Version)
	fmt.Println(strings.Repeat("=", 50))

	// Installation status
	fmt.Printf("\n" + utils.Colorize("[PACKAGE]", utils.ColorCyan) + " Installation:\n")
	fmt.Printf("  Binary: %s %s\n", config.IngotBinary, utils.BoolStatus(h.config.IsInstalled()))

	// Global services status
	fmt.Printf("\n" + utils.Colorize("[WEB]", utils.ColorBlue) + " Global Services:\n")
	svcs, _ := h.services.Status()
	for _, svc := range svcs {
		statusIcon := utils.Colorize("[STOPPED]", utils.ColorRed)
		if svc.Status == "running" {
			statusIcon = utils.Colorize("[RUNNING]", utils.ColorGreen)
		}
		fmt.Printf("  %s %s: %s\n", statusIcon, svc.Name, svc.Status)
	}

	// Current project status
	project, err := h.projects.GetCurrentProject()
	if err == nil && project.Status == "not initialized" {
		if l, err := h.ssl.ReadLink(project.Name); err == nil && l != nil {
			fmt.Printf("\n" + utils.Colorize("[DIRECTORY]", utils.ColorCyan) + " Current Project:\n")
			fmt.Printf("  Name: %s\n", l.Project)
			h.printLink(l, "  ")
			if sh, err := h.share.Get(l.Project); err == nil && sh != nil {
				fmt.Printf("  Shared: %s\n", formatShare(sh, h.share.TunnelRunning(sh)))
			}
		}
	}
	if err == nil && project.Status != "not initialized" {
		fmt.Printf("\n" + utils.Colorize("[DIRECTORY]", utils.ColorCyan) + " Current Project:\n")
		fmt.Printf("  Name: %s\n", project.Name)
		fmt.Printf("  Runtime: %s\n", project.RuntimeName())
		if project.ChoosesMount() {
			fmt.Printf("  Code: %s\n", project.DescribeMount())
		}
		asleep := h.projectAsleep(project.Name, project.Status)
		fmt.Printf("  Status: %s\n", h.formatProjectStatus(project.Status, asleep))
		if project.Status == "running" || asleep {
			h.setAddressesOrWarn(project)
			fmt.Printf("  URL: %s\n", project.URL)
		}
		fmt.Printf("  Idle: %s\n", h.describeIdle(project.Idle))
		if sh, err := h.share.Get(project.Name); err == nil && sh != nil {
			fmt.Printf("  Shared: %s\n", formatShare(sh, h.share.TunnelRunning(sh)))
		}
	}

	// Network information
	if hostIP, err := services.GetHostIP(); err == nil {
		fmt.Printf("\n" + utils.Colorize("[NETWORK]", utils.ColorCyan) + " Network:\n")
		fmt.Printf("  Host IP: %s\n", hostIP)
		fmt.Printf("  DNS Port: %s\n", h.config.Ports().DNS)
	}

	fmt.Println()
	return nil
}

func (h *Handler) showProjectStatus(project *project.Project) error {
	status, err := h.projects.GetStatus()
	if err != nil {
		return err
	}

	fmt.Printf("Project: %s\n", status.Name)
	fmt.Printf("Runtime: %s\n", project.RuntimeName())
	if project.ChoosesMount() {
		fmt.Printf("Code: %s\n", project.DescribeMount())
	}
	fmt.Printf("Status: %s\n", utils.FormatStatus(status.State))

	if status.State == "running" {
		h.setAddressesOrWarn(project)
		fmt.Printf("URL: %s\n", project.URL)
		if status.Uptime != "" {
			fmt.Printf("Uptime: %s\n", status.Uptime)
		}
	}

	if len(status.Databases) > 0 {
		fmt.Printf("Databases: %s\n", strings.Join(status.Databases, ", "))
	}

	return nil
}

func (h *Handler) showServicesStatus() error {
	services, err := h.services.Status()
	if err != nil {
		return err
	}

	fmt.Println("\nGlobal Services Status:")
	fmt.Println(strings.Repeat("-", 50))

	for _, svc := range services {
		statusIcon := utils.Colorize("[STOPPED]", utils.ColorRed)
		if svc.Status == "running" {
			statusIcon = utils.Colorize("[RUNNING]", utils.ColorGreen)
		}

		fmt.Printf("%s %s\n", statusIcon, svc.Name)
		fmt.Printf("   Container: %s\n", svc.Container)
		fmt.Printf("   Status: %s\n", svc.Status)
		if len(svc.Ports) > 0 {
			fmt.Printf("   Ports: %s\n", strings.Join(svc.Ports, ", "))
		}
	}

	return nil
}

// ShowHelp displays the help message
func ShowHelp() {
	fmt.Printf(`Ingot v%s - Local dev environments for any language

USAGE:
  ingot [command] [options]

Each project folder gets a <folder>.test address. Ingot runs it in a container
(PHP, Laravel for Rust, or any app with a Dockerfile or image), or serves an
app you run yourself on this computer ('ingot link').

COMMANDS:
  Projects:
    start [version]    Start the project, setting it up on first run. The
                        version is a PHP version (PHP projects only); with
                        none, an existing project keeps its own.
                        --name <name> names a new project (<name>.test)
                        instead of after its folder. The first start's
                        questions have flags too: --image prebuilt|
                        dockerfile|pull:<image>, --mount none|workdir|
                        <path>, --port <port>, --server-root <path>,
                        --build-arg NAME=VALUE (repeat it)
    stop               Stop the current project until the next start
    restart            Restart the current project
    rebuild            Force-recreate the container from a fresh image
                        (e.g. after editing a custom Dockerfile)
    remove [--yes]     Remove the current project
    status             Show project status
    list               List all projects
    image [mode]       Switch image mode: dockerfile, pull <image>, or
                        prebuilt (PHP and Laravel for Rust only); takes
                        --port, --mount and --build-arg like start
    link <port>        Serve an app running on this computer at this
                        folder's .test address
    unlink             Stop serving the linked app
    env list           Show env vars injected into the container
    env set K=V ...    Set one or more env vars (recreates the container)
    env unset K ...    Remove one or more env vars (recreates the container)
    share [--auth u:p] Share the project at a public URL (Cloudflare Tunnel)
    share stop         Stop sharing the current project
    share list         List every active share
    idle               Show when the project is stopped for being idle
    idle off|on|<dur>  Never stop it / use INGOT_IDLE_TIMEOUT / own timeout

  Apps (any language, from a Dockerfile or image):
    port [port]        Show or change the port the app listens on
    mount [setting]    Show or change how the app gets its code: none,
                        workdir, or an absolute path (also for a Laravel
                        for Rust app on its own image)

  PHP projects:
    php [version]      Change the PHP version (prebuilt image only)
    server-root [path] Change the server root

  Machine Lifecycle:
    pause              Stop every ingot container (projects + global services)
    resume             Restart exactly what was paused

  Container Commands:
    exec <cmd>         Execute command in project container
    shell [--user=<u>] Open interactive shell in container
    logs [container]   Show container logs; follows them unless --no-follow,
                        and --tail N shows only the last N lines

  Global Services:
    global start       Start global services (DNS, Caddy, Mail)
    global stop        Stop global services
    global restart     Restart global services
    global refresh     Update the proxy's config and pages and the idle waker (runs after update)
    global status      Show services status

  Database:
    database add       Add a database service (type and version optional)
    database remove [type]  Remove a database service (mysql or postgresql)
    database list      List database services

  SSL Certificates:
    cert install       Install the CA certificate
    cert verify        Verify certificate installation
    cert debug         Debug certificate issues
    cert remove        Remove SSL certificate (fallback to HTTP)
    cert repair        Regenerate all vhosts (no container start) + restart Caddy
    cert renew [--all] Issue a new certificate for this project (or every
                        project) from the current CA + reload Caddy

  Network:
    network-help       Show network configuration help
    dns-setup          Set up DNS resolver for .test domains
    dns-cleanup        Clean up DNS configuration

  System:
    doctor             Check Docker, registry access, DNS, services, SSL,
                        and the current project, with a fix for each failure
    install            Install Ingot
    update             Update to latest version
    check-update       Check for available updates
    uninstall          Uninstall Ingot
    version            Show version information
    help               Show this help message

OUTPUT:
  --json               Print one JSON document instead of text, for scripts
                        and agents: status, list, database list, share list,
                        idle, env list, doctor and version. Other messages go
                        to stderr. Example: ingot status --json
  Colour is off when the output isn't a terminal or NO_COLOR is set.

NO QUESTIONS (scripts and agents):
  Every question has a flag or argument. Without a terminal on stdin, a
  question that has no answer fails with an error naming the flag, rather
  than guessing. --yes (or INGOT_ASSUME_YES=1) answers yes/no confirmations.
  Example: ingot start 8.4 --server-root /app/public
           ingot remove --yes

QUICK START:
  1. Go to your project folder
  2. Run 'ingot start'. The first run detects what the project is and asks
     only what applies: for PHP, the image (if there's a Dockerfile), PHP
     version and server root; for an app, the image, its port and how it
     gets your code
  3. Open https://<folder>.test
  Or, for an app you run yourself: start it, then 'ingot link <port>'

EXAMPLES:
  ingot start              # Start the project in this folder
  ingot start 8.3          # Start a PHP project with PHP 8.3
  ingot start --name gps   # In a monorepo's server/ folder: https://gps.test
  ingot php 8.2            # Change a PHP project to PHP 8.2
  ingot server-root public # Serve a PHP project from 'public'
  ingot image dockerfile   # Build from the project's own Dockerfile
  ingot image prebuilt     # Switch back to the prebuilt image
  ingot port 3000          # The app in this project's image listens on 3000
  ingot mount workdir      # Mount the code where the image's dev server runs
  ingot link 5173          # Serve the Vite server on port 5173 at https://<folder>.test
  ingot env set APP_DEBUG=true DB_HOST=ingot_mysql  # Inject env vars
  ingot env unset APP_DEBUG # Remove an env var
  ingot share              # Get a public URL for the current project
  ingot share --auth demo:secret  # Same, behind a username/password
  ingot idle off           # Keep a project with a queue worker running
  ingot exec npm run dev   # Run a command in the container
  ingot shell              # Open shell as your host user
  ingot shell --user=root  # Open shell as root
  ingot database add postgresql 17  # Add PostgreSQL 17, no questions
  ingot pause              # Stop everything, free up all CPU/RAM
  ingot resume             # Bring back exactly what was paused
  ingot doctor             # Diagnose why something isn't working
  ingot update             # Update to latest version

For more information, visit: https://github.com/aliasproject/ingot
`, config.Version)
}
