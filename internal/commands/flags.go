package commands

import (
	"fmt"
	"strings"

	"github.com/aliasproject/ingot/internal/project"
)

// setupFlags answer the questions `ingot start` asks on a project's first
// start, and those `ingot image` asks, so neither needs a terminal:
//
//	--image prebuilt|dockerfile|pull:<image>   which image to run
//	--mount none|workdir|<absolute path>       how the code reaches the container
//	--port <port>                              where an app listens
//	--server-root <path>                       a PHP project's server root
//	--build-arg NAME=VALUE                     a Dockerfile ARG with no default
//	                                           (repeat it; NAME= skips the arg)
type setupFlags struct {
	name       string
	image      string // "prebuilt", "dockerfile" or "pull"
	imageURL   string // with image "pull"
	mount      string
	port       string
	serverRoot string
	buildArgs  map[string]string
}

// any reports whether a flag other than --name was given.
func (f setupFlags) any() bool {
	return f.image != "" || f.mount != "" || f.port != "" || f.serverRoot != "" || f.buildArgs != nil
}

// takeSetupFlags removes the setup flags from args and returns them with
// the arguments left.
func takeSetupFlags(args []string) (setupFlags, []string, error) {
	var f setupFlags
	var rest []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		key, value, hasValue := strings.Cut(a, "=")
		switch key {
		case "--name", "--image", "--mount", "--port", "--server-root", "--build-arg":
		default:
			rest = append(rest, a)
			continue
		}
		if !hasValue {
			if i+1 >= len(args) {
				return f, nil, fmt.Errorf("%s needs a value. %s", key, setupFlagUsage[key])
			}
			i++
			value = args[i]
		}
		if value == "" && key != "--build-arg" {
			return f, nil, fmt.Errorf("%s needs a value. %s", key, setupFlagUsage[key])
		}

		switch key {
		case "--name":
			f.name = value
		case "--image":
			switch {
			case value == "prebuilt" || value == "dockerfile":
				f.image = value
			case strings.HasPrefix(value, "pull:") && len(value) > len("pull:"):
				f.image, f.imageURL = "pull", strings.TrimPrefix(value, "pull:")
			default:
				return f, nil, fmt.Errorf("--image %q isn't one of prebuilt, dockerfile or pull:<image>", value)
			}
		case "--mount":
			m := project.NormalizeMount(value)
			if err := project.ValidateMount(m); err != nil {
				return f, nil, fmt.Errorf("--mount: %w", err)
			}
			f.mount = m
		case "--port":
			if !project.ValidatePort(value) {
				return f, nil, fmt.Errorf("--port %q isn't a port from 1 to 65535", value)
			}
			f.port = value
		case "--server-root":
			f.serverRoot = value
		case "--build-arg":
			name, val, ok := strings.Cut(value, "=")
			if !ok || name == "" {
				return f, nil, fmt.Errorf("--build-arg %q needs NAME=VALUE (NAME= to build without it)", value)
			}
			if f.buildArgs == nil {
				f.buildArgs = map[string]string{}
			}
			f.buildArgs[name] = val
		}
	}
	return f, rest, nil
}

var setupFlagUsage = map[string]string{
	"--name":        "For example: ingot start --name myapp",
	"--image":       "Use prebuilt, dockerfile or pull:<image>",
	"--mount":       "Use none, workdir or an absolute path",
	"--port":        "For example: --port 3000",
	"--server-root": "For example: --server-root /app/public",
	"--build-arg":   "Use NAME=VALUE",
}

// Flags named by the errors when a question can't be asked.
const (
	imageFlagHint      = "--image prebuilt|dockerfile|pull:<image>"
	appImageFlagHint   = "--image dockerfile|pull:<image> (or --image prebuilt to run it as PHP)"
	mountFlagHint      = "--mount none|workdir|<absolute path>"
	portFlagHint       = "--port <port>"
	serverRootFlagHint = "--server-root <path> (the default is /app/public)"
	pullURLFlagHint    = "--image pull:<image>"
	phpVersionHint     = "a PHP version, for example: ingot start 8.4"
)

// takeYesFlag removes --yes (or -y) from args (without the program name):
// first, for any command, or anywhere after a command that asks for
// confirmation. It's never taken from exec's or a container command's
// own arguments.
func takeYesFlag(args []string) ([]string, bool) { return TakeYesFlag(args) }

// TakeYesFlag is takeYesFlag, for main.
func TakeYesFlag(args []string) ([]string, bool) {
	yes := false
	if len(args) > 0 && (args[0] == "--yes" || args[0] == "-y") {
		yes, args = true, args[1:]
	}
	if len(args) == 0 {
		return args, yes
	}
	switch args[0] {
	case "remove", "rm", "uninstall", "install", "database":
	default:
		return args, yes
	}
	kept := []string{}
	for _, a := range args {
		if a == "--yes" || a == "-y" {
			yes = true
			continue
		}
		kept = append(kept, a)
	}
	return kept, yes
}
