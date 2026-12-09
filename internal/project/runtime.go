package project

import (
	"bufio"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/aliasproject/ingot/internal/config"
	"github.com/aliasproject/ingot/internal/idle"
)

// Runtimes a project can run on, stored in the ingot.project.runtime label.
// A missing label means PHP: every project created before runtimes existed
// is a PHP one. RuntimeApp is any other app (Go, Node, Rust, ...): it runs
// from the project's own Dockerfile or an image it names, on the port the
// app listens on, and Ingot knows nothing else about it.
const (
	RuntimePHP         = "php"
	RuntimeLaravelRust = "laravel-rust"
	RuntimeApp         = "app"
)

// DefaultPort is the port Ingot proxies to when a project names none: what
// the PHP and Laravel for Rust images listen on, and what a project created
// before ports existed has.
const DefaultPort = "80"

const runtimeLabel = idle.RuntimeLabel

// LaravelRustImage is the prebuilt dev image for Laravel for Rust projects:
// the Rust toolchain, Node and the laravel CLI, running `laravel dev` against
// /app (ALI-2447). One constant until that ticket settles the tag scheme.
const LaravelRustImage = "ghcr.io/aliasproject/laravel-rust:dev"

// LaravelRustCargoHome is CARGO_HOME in the Laravel for Rust image. Its
// downloaded crates and compiled dependencies live in volumes shared by
// every Laravel for Rust project (cargoCacheVolumes), so recreating a
// container doesn't mean compiling the framework again. The volumes cover
// only the cache folders, not CARGO_HOME itself: that also holds the cargo
// and rustc binaries, which a volume would pin to whichever image first
// filled it.
const LaravelRustCargoHome = "/usr/local/cargo"

// cargoCacheVolumes maps Ingot's cargo cache volumes to the folders under
// CARGO_HOME they hold. build/ is where new Laravel for Rust apps point
// Cargo's build-dir ({cargo-cache-home}/build/laravel-rust).
// The names carry the namespace (config.Name).
var cargoCacheVolumes = []struct{ volume, dir string }{
	{"cargo_registry", "registry"},
	{"cargo_git", "git"},
	{"cargo_build", "build"},
}

// IsPHP reports whether the project runs on PHP, the default runtime.
func (p *Project) IsPHP() bool {
	return p.Runtime == "" || p.Runtime == RuntimePHP
}

// IsApp reports whether the project runs from its own image on its own
// port (RuntimeApp).
func (p *Project) IsApp() bool {
	return p.Runtime == RuntimeApp
}

// AppPort is the port the project's server listens on inside its container,
// where Caddy, shares and the idle waker send requests. Only an app project
// chooses it; PHP and Laravel for Rust always listen on DefaultPort.
func (p *Project) AppPort() string {
	if p.IsApp() && p.Port != "" {
		return p.Port
	}
	return DefaultPort
}

// RuntimeName is the runtime as shown to people.
func (p *Project) RuntimeName() string {
	if p.Runtime == RuntimeLaravelRust {
		return "Laravel for Rust"
	}
	if p.IsApp() {
		return "its own image on port " + p.AppPort()
	}
	if p.PHPVersion == "" {
		return "PHP"
	}
	return "PHP " + p.PHPVersion
}

// Kind names the project's runtime in a sentence: "'shop' is <Kind>".
func (p *Project) Kind() string {
	switch {
	case p.Runtime == RuntimeLaravelRust:
		return "a Laravel for Rust app"
	case p.IsApp():
		return "an app that runs from its own image"
	default:
		return "a PHP app"
	}
}

// laravelRustDepRe matches laravel-rust as a dependency in Cargo.toml: as a
// key in any dependency table (`laravel-rust = ...`, `"laravel-rust" = ...`,
// or dotted, as in `laravel-rust.workspace = true`), as a table of its own
// under [dependencies], [workspace.dependencies],
// [target.<cfg>.dependencies] and the like, or renamed with
// `package = "laravel-rust"`. Cargo treats - and _ in a crate name as the
// same, so both spellings count.
var laravelRustDepRe = regexp.MustCompile(`^\s*("laravel[-_]rust"|laravel[-_]rust)\s*[.=]|^\s*\[[^\]]*dependencies\s*\.\s*("laravel[-_]rust"|laravel[-_]rust)\s*\]|\bpackage\s*=\s*"laravel[-_]rust"`)

// DetectRuntime picks a new project's runtime from its root folder:
//   - a Cargo.toml that depends on laravel-rust is a Laravel for Rust app;
//   - any sign of PHP (composer.json, or a .php file in the root or a
//     folder directly under it, such as public/, web/ or htdocs/) is PHP, even next to a package.json or Dockerfile, as in most
//     Laravel and WordPress projects;
//   - a Dockerfile or another language's manifest with no PHP in sight is
//     an app, run from its own image;
//   - anything else (an empty folder, plain HTML) is PHP, whose image
//     serves static files too.
func DetectRuntime(projectPath string) string {
	if dependsOnLaravelRust(projectPath) {
		return RuntimeLaravelRust
	}
	if hasPHP(projectPath) {
		return RuntimePHP
	}
	for _, name := range appMarkers {
		if _, err := os.Stat(filepath.Join(projectPath, name)); err == nil {
			return RuntimeApp
		}
	}
	return RuntimePHP
}

// appMarkers are files in a project's root that mean an app in a language
// other than PHP, or one that brings its own image.
var appMarkers = []string{
	"Dockerfile", "go.mod", "package.json", "Cargo.toml", "deno.json",
	"pyproject.toml", "requirements.txt", "Gemfile", "mix.exs",
}

// hasPHP reports whether the project looks like a PHP project: a
// composer.json, or a .php file in its root or a folder directly under it,
// wherever its document root is (public/, web/, htdocs/, ...). Dependency
// and VCS folders don't count: an app's node_modules can hold a stray .php.
func hasPHP(projectPath string) bool {
	if _, err := os.Stat(filepath.Join(projectPath, "composer.json")); err == nil {
		return true
	}
	entries, err := os.ReadDir(projectPath)
	if err != nil {
		return false
	}
	if hasPHPFile(entries) {
		return true
	}
	for _, e := range entries {
		if !e.IsDir() || skipPHPSearch[e.Name()] {
			continue
		}
		if sub, err := os.ReadDir(filepath.Join(projectPath, e.Name())); err == nil && hasPHPFile(sub) {
			return true
		}
	}
	return false
}

// hasPHPFile reports whether a folder listing has a .php file. It matches
// names rather than globbing, so a project path with [, * or ? in it works.
func hasPHPFile(entries []os.DirEntry) bool {
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".php") {
			return true
		}
	}
	return false
}

// skipPHPSearch are folders hasPHP doesn't look in.
var skipPHPSearch = map[string]bool{".git": true, "node_modules": true, "target": true, "vendor": true}

// dependsOnLaravelRust reports whether the project's Cargo.toml depends on
// laravel-rust.
func dependsOnLaravelRust(projectPath string) bool {
	f, err := os.Open(filepath.Join(projectPath, "Cargo.toml"))
	if err != nil {
		return false
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if i := strings.Index(line, "#"); i >= 0 {
			line = line[:i]
		}
		if laravelRustDepRe.MatchString(line) {
			return true
		}
	}
	return false
}

// runtimeEnv returns the infra env vars createContainer sets for the
// project's runtime, after the user's own (`ingot env set`) so they always
// win. PORT is set for every runtime: a custom image's Caddyfile can
// reference {$PORT} with no fallback (see createContainer).
//
// For Laravel for Rust, SERVER_HOST and SERVER_PORT make the app listen
// where Caddy proxies to; the framework reads them, and real env vars take
// precedence over the app's .env. APP_URL isn't here: it's a default the
// user can override, set in defaultEnv.
func runtimeEnv(project *Project) map[string]string {
	if project.IsApp() {
		// The only thing Ingot knows about an app is where it listens.
		return map[string]string{"PORT": project.AppPort()}
	}
	if project.Runtime == RuntimeLaravelRust {
		return map[string]string{
			"SERVER_HOST": "0.0.0.0",
			"SERVER_PORT": "80",
			"PORT":        "80",
		}
	}
	return map[string]string{
		"SERVER_NAME": ":80",
		"SERVER_ROOT": project.ServerRoot,
		"HTTPS":       "on",
		"PORT":        "80",
	}
}

// defaultEnv returns env vars createContainer sets before the user's own, so
// `ingot env set` can replace them. A Laravel for Rust app builds absolute
// URLs from APP_URL, and its .env usually points at localhost:8000, which is
// wrong under Ingot. Unlike most keys (see Project.Env), this one is worth
// shadowing .env for, because only Ingot knows the project's address.
//
// A project that chooses its mount (an app, or Laravel for Rust on its own
// image) and has its folder mounted runs as the host user (see
// createContainer), which a stock image (golang, node) has no passwd entry
// for, so Docker leaves HOME as "/", where that user can't write: go's
// build cache and npm's cache would fail. HOME=/tmp gives them somewhere
// writable.
func defaultEnv(project *Project) map[string]string {
	env := map[string]string{}
	if project.ChoosesMount() && project.runsAsHostUser() {
		env["HOME"] = "/tmp"
	}
	if project.Runtime == RuntimeLaravelRust {
		env["APP_URL"] = fmt.Sprintf("https://%s.test", project.Name)
	}
	if len(env) == 0 {
		return nil
	}
	return env
}

// containerEnv is the project container's environment: Ingot's defaults,
// then the user's own vars (`ingot env set`), then the runtime's infra vars,
// each layer replacing the one before.
func containerEnv(project *Project) map[string]string {
	env := make(map[string]string, len(project.Env)+4)
	maps.Copy(env, defaultEnv(project))
	maps.Copy(env, project.Env)
	maps.Copy(env, runtimeEnv(project))
	return env
}

// runtimeVolumes returns the volumes the runtime's prebuilt image needs on
// top of the project's own bind mount. A custom image keeps its caches
// wherever it likes, so it gets none.
func runtimeVolumes(project *Project) []string {
	if project.Runtime != RuntimeLaravelRust || project.ImageType == "custom" {
		return nil
	}
	volumes := make([]string, 0, len(cargoCacheVolumes))
	for _, v := range cargoCacheVolumes {
		volumes = append(volumes, config.Name(v.volume)+":"+LaravelRustCargoHome+"/"+v.dir)
	}
	return volumes
}
