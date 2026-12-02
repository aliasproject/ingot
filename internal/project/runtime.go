package project

import (
	"bufio"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Runtimes a project can run on, stored in the ingot.project.runtime label.
// A missing label means PHP: every project created before runtimes existed
// is a PHP one.
const (
	RuntimePHP         = "php"
	RuntimeLaravelRust = "laravel-rust"
)

const runtimeLabel = "ingot.project.runtime"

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
var cargoCacheVolumes = []struct{ volume, dir string }{
	{"ingot_cargo_registry", "registry"},
	{"ingot_cargo_git", "git"},
	{"ingot_cargo_build", "build"},
}

// IsPHP reports whether the project runs on PHP, the default runtime.
func (p *Project) IsPHP() bool {
	return p.Runtime == "" || p.Runtime == RuntimePHP
}

// RuntimeName is the runtime as shown to people.
func (p *Project) RuntimeName() string {
	if p.Runtime == RuntimeLaravelRust {
		return "Laravel for Rust"
	}
	if p.PHPVersion == "" {
		return "PHP"
	}
	return "PHP " + p.PHPVersion
}

// laravelRustDepRe matches laravel-rust as a dependency in Cargo.toml: as a
// key in any dependency table (`laravel-rust = ...`, `"laravel-rust" = ...`,
// or dotted, as in `laravel-rust.workspace = true`), as a table of its own
// under [dependencies], [workspace.dependencies],
// [target.<cfg>.dependencies] and the like, or renamed with
// `package = "laravel-rust"`. Cargo treats - and _ in a crate name as the
// same, so both spellings count.
var laravelRustDepRe = regexp.MustCompile(`^\s*("laravel[-_]rust"|laravel[-_]rust)\s*[.=]|^\s*\[[^\]]*dependencies\s*\.\s*("laravel[-_]rust"|laravel[-_]rust)\s*\]|\bpackage\s*=\s*"laravel[-_]rust"`)

// DetectRuntime inspects the project root for a runtime other than PHP. A
// Cargo.toml that depends on laravel-rust is a Laravel for Rust app; anything
// else, including a Cargo.toml without it, is PHP.
func DetectRuntime(projectPath string) string {
	f, err := os.Open(filepath.Join(projectPath, "Cargo.toml"))
	if err != nil {
		return RuntimePHP
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if i := strings.Index(line, "#"); i >= 0 {
			line = line[:i]
		}
		if laravelRustDepRe.MatchString(line) {
			return RuntimeLaravelRust
		}
	}
	return RuntimePHP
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
func defaultEnv(project *Project) map[string]string {
	if project.Runtime == RuntimeLaravelRust {
		return map[string]string{"APP_URL": fmt.Sprintf("https://%s.test", project.Name)}
	}
	return nil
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
		volumes = append(volumes, v.volume+":"+LaravelRustCargoHome+"/"+v.dir)
	}
	return volumes
}
