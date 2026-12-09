package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/aliasproject/ingot/internal/commands"
	"github.com/aliasproject/ingot/internal/config"
	"github.com/aliasproject/ingot/internal/docker"
	"github.com/aliasproject/ingot/internal/utils"
)

func main() {
	// A bad INGOT_NAMESPACE or port setting would make names or ports that
	// collide with the real setup's, so nothing runs with one.
	if err := config.ValidateNamespace(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	// Initialize configuration
	cfg := config.Get()
	if err := cfg.ValidatePorts(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	// Initialize Docker client
	dockerClient, err := docker.NewClient()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error initializing Docker client:", err)
		// Docker not available - show helpful message
		if len(os.Args) > 1 && (os.Args[1] == "help" || os.Args[1] == "-h" || os.Args[1] == "--help") {
			commands.ShowHelp()
			return
		}
		// `doctor` is exactly the command someone reaches for when Docker
		// is the problem, so it must still produce a report without it;
		// `version` needs no Docker at all.
		if cmd, asJSON := commands.NoDockerCommand(os.Args[1:]); cmd == "doctor" {
			commands.DoctorWithoutDocker(err, asJSON)
			os.Exit(1)
		} else if cmd == "version" {
			commands.PrintVersion(asJSON)
			return
		}
		if errors.Is(err, docker.ErrPermissionDenied) {
			fmt.Fprintf(os.Stderr, "Error: the Docker socket exists, but your user doesn't have permission to use it\n")
			fmt.Fprintf(os.Stderr, "To fix, use one of these (most secure first):\n")
			for _, fix := range commands.DockerPermissionFixes(docker.SocketFromError(err)) {
				fmt.Fprintf(os.Stderr, "  - %s\n", fix)
			}
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "Error: Docker is not installed or not running\n")
		fmt.Fprintf(os.Stderr, "Please ensure Docker is installed and running\n")
		os.Exit(1)
	}

	// Create command handler
	handler := commands.NewHandler(dockerClient, cfg)

	// --yes is read here too: the first-run installer below runs before
	// Execute and asks its own confirmation.
	if rest, yes := commands.TakeYesFlag(os.Args[1:]); yes {
		utils.AssumeYes = true
		os.Args = append(os.Args[:1:1], rest...)
	}

	// Check if this is an install command
	if len(os.Args) > 1 && os.Args[1] == "install" {
		if err := handler.Execute(os.Args); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		return
	}

	// Check for first-time installation. version and doctor never
	// install anything, and --json output is only ever the JSON: neither
	// runs the installer, whose banners would go to stdout. Not in a
	// namespace either: the installer changes the host (binary, resolver,
	// trust store), and a namespaced run is a test beside the real setup,
	// which needs no install.
	noDocker, _ := commands.NoDockerCommand(os.Args[1:])
	needsInstall := !cfg.IsInstalled() && noDocker == "" && config.Namespace() == ""
	if needsInstall && commands.WantsJSON(os.Args[1:]) {
		// status reports "installed": false itself; anything else fails
		// without touching stdout.
		if len(os.Args) > 1 && (os.Args[1] == "status" || os.Args[1] == "--json" && len(os.Args) > 2 && os.Args[2] == "status") {
			if err := handler.Execute(os.Args); err != nil {
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
				os.Exit(1)
			}
			return
		}
		fmt.Fprintln(os.Stderr, "Error: Ingot isn't set up yet. Run 'ingot install' first")
		os.Exit(1)
	}
	if needsInstall {
		fmt.Println(utils.Colorize("[INGOT]", utils.ColorCyan) + " Welcome to Ingot! Installing for first-time use...")
		installer := commands.NewInstaller(dockerClient, cfg, handler.GetServices(), handler.GetSSL())
		if err := installer.Install(); err != nil {
			fmt.Fprintf(os.Stderr, "Error during installation: %v\n", err)
			fmt.Fprintln(os.Stderr, "Run 'ingot install' to retry - it resumes from wherever this left off.")
			os.Exit(1)
		}
		fmt.Println("\n" + utils.Colorize("[SUCCESS]", utils.ColorGreen) + " Installation complete! You can now use Ingot.")
		fmt.Println("\nRun 'ingot help' to see available commands.")
		return
	}

	// Execute command
	if err := handler.Execute(os.Args); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
