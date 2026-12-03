package project

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestDetectRuntime(t *testing.T) {
	cases := []struct {
		name, cargo, want string
	}{
		{"no Cargo.toml", "", RuntimePHP},
		{"inline dependency", "[dependencies]\nlaravel-rust = { version = \"=0.1.3\", features = [\"minijinja\"] }\n", RuntimeLaravelRust},
		{"plain version", "[dependencies]\nlaravel-rust=\"0.1\"\n", RuntimeLaravelRust},
		{"dependency table", "[dependencies.laravel-rust]\nversion = \"0.1\"\n", RuntimeLaravelRust},
		{"workspace inheritance", "[dependencies]\nlaravel-rust.workspace = true\n", RuntimeLaravelRust},
		{"dotted version", "[dependencies]\nlaravel-rust.version = \"0.1\"\n", RuntimeLaravelRust},
		{"quoted key", "[dependencies]\n\"laravel-rust\" = \"0.1\"\n", RuntimeLaravelRust},
		{"workspace dependencies", "[workspace.dependencies]\nlaravel-rust = \"0.1\"\n", RuntimeLaravelRust},
		{"target table", "[target.'cfg(unix)'.dependencies.laravel-rust]\nversion = \"0.1\"\n", RuntimeLaravelRust},
		{"underscore spelling", "[dependencies]\nlaravel_rust = \"0.1\"\n", RuntimeLaravelRust},
		{"renamed dependency", "[dependencies]\nfw = { package = \"laravel-rust\", version = \"0.1\" }\n", RuntimeLaravelRust},
		{"package named like it", "[package]\nname = \"laravel-rust\"\n", RuntimeApp},
		{"other Rust app", "[dependencies]\naxum = \"0.8\"\n", RuntimeApp},
		{"commented out", "[dependencies]\n# laravel-rust = \"0.1\"\n", RuntimeApp},
		{"similar name", "[dependencies]\nlaravel-rust-extra = \"0.1\"\n", RuntimeApp},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if c.cargo != "" {
				if err := os.WriteFile(filepath.Join(dir, "Cargo.toml"), []byte(c.cargo), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if got := DetectRuntime(dir); got != c.want {
				t.Errorf("DetectRuntime = %q, want %q", got, c.want)
			}
		})
	}
}

func TestDetectRuntimeFromFiles(t *testing.T) {
	cases := []struct {
		name  string
		files []string
		want  string
	}{
		{"empty folder", nil, RuntimePHP},
		{"plain HTML", []string{"index.html"}, RuntimePHP},
		{"Go module", []string{"go.mod"}, RuntimeApp},
		{"Node app", []string{"package.json"}, RuntimeApp},
		{"Dockerfile only", []string{"Dockerfile"}, RuntimeApp},
		{"Python app", []string{"pyproject.toml"}, RuntimeApp},
		{"Laravel with a package.json", []string{"composer.json", "package.json", "Dockerfile"}, RuntimePHP},
		{"PHP file in the root", []string{"index.php", "package.json"}, RuntimePHP},
		{"PHP file in public", []string{"public/index.php", "Dockerfile"}, RuntimePHP},
		{"PHP docroot named web", []string{"web/index.php", "Dockerfile"}, RuntimePHP},
		{"PHP docroot named htdocs", []string{"htdocs/index.php", "package.json"}, RuntimePHP},
		{"PHP only in node_modules", []string{"node_modules/pkg/x.php", "package.json"}, RuntimeApp},
		{"PHP two folders down", []string{"tools/scripts/x.php", "go.mod"}, RuntimeApp},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Glob metacharacters in the path mustn't hide a .php file.
			dir := filepath.Join(t.TempDir(), "site [old]*")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			for _, f := range c.files {
				path := filepath.Join(dir, f)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if got := DetectRuntime(dir); got != c.want {
				t.Errorf("DetectRuntime = %q, want %q", got, c.want)
			}
		})
	}
}

func TestAppPortAndEnv(t *testing.T) {
	app := &Project{Name: "api", Runtime: RuntimeApp, Port: "3000", Env: map[string]string{"PORT": "9", "DEBUG": "1"}}
	if got := app.AppPort(); got != "3000" {
		t.Errorf("AppPort = %q, want 3000", got)
	}
	env := containerEnv(app)
	if env["PORT"] != "3000" || env["DEBUG"] != "1" {
		t.Errorf("env = %v, want PORT=3000 (infra wins) and DEBUG=1", env)
	}
	for _, k := range []string{"SERVER_NAME", "SERVER_ROOT", "HTTPS", "SERVER_HOST", "APP_URL"} {
		if _, ok := env[k]; ok {
			t.Errorf("app env has %s, which only PHP or Laravel for Rust set", k)
		}
	}
	if !app.IsReservedEnvKey("PORT") || app.IsReservedEnvKey("SERVER_ROOT") {
		t.Error("an app should reserve PORT and nothing else")
	}
	if got := appPortLabel(app); got != "3000" {
		t.Errorf("port label = %q, want 3000", got)
	}

	if got := (&Project{Runtime: RuntimeApp}).AppPort(); got != DefaultPort {
		t.Errorf("app with no port: AppPort = %q, want %s", got, DefaultPort)
	}
	php := &Project{Runtime: RuntimePHP, Port: "3000"}
	if got := php.AppPort(); got != DefaultPort {
		t.Errorf("PHP AppPort = %q, want %s whatever the field says", got, DefaultPort)
	}
	if got := appPortLabel(php); got != "" {
		t.Errorf("PHP port label = %q, want empty", got)
	}
}

func TestContainerEnvLaravelRust(t *testing.T) {
	p := &Project{Name: "gps", Runtime: RuntimeLaravelRust, Env: map[string]string{"SERVER_PORT": "8001", "MAIL_HOST": "ingot_mail"}}
	env := containerEnv(p)
	want := map[string]string{
		"SERVER_HOST": "0.0.0.0",
		"SERVER_PORT": "80", // the infra value wins over a stray user one
		"PORT":        "80",
		"APP_URL":     "https://gps.test",
		"MAIL_HOST":   "ingot_mail",
	}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("%s = %q, want %q", k, env[k], v)
		}
	}
	for _, k := range []string{"SERVER_NAME", "SERVER_ROOT", "HTTPS"} {
		if _, ok := env[k]; ok {
			t.Errorf("%s is set for a Laravel for Rust project", k)
		}
	}

	// APP_URL is only a default: `ingot env set` replaces it.
	p.Env["APP_URL"] = "https://gps.example.com"
	if got := containerEnv(p)["APP_URL"]; got != "https://gps.example.com" {
		t.Errorf("APP_URL = %q, want the user's value", got)
	}
}

func TestContainerEnvPHPUnchanged(t *testing.T) {
	for _, runtime := range []string{"", RuntimePHP} {
		p := &Project{Name: "shop", Runtime: runtime, ServerRoot: "public"}
		env := containerEnv(p)
		want := map[string]string{"SERVER_NAME": ":80", "SERVER_ROOT": "public", "HTTPS": "on", "PORT": "80"}
		if len(env) != len(want) {
			t.Errorf("runtime %q: env = %v, want %v", runtime, env, want)
		}
		for k, v := range want {
			if env[k] != v {
				t.Errorf("runtime %q: %s = %q, want %q", runtime, k, env[k], v)
			}
		}
	}
}

func TestIsReservedEnvKey(t *testing.T) {
	php := &Project{Runtime: RuntimePHP}
	rust := &Project{Runtime: RuntimeLaravelRust}
	if !php.IsReservedEnvKey("SERVER_ROOT") || php.IsReservedEnvKey("SERVER_PORT") {
		t.Error("PHP reserves its own infra vars only")
	}
	if !rust.IsReservedEnvKey("SERVER_PORT") || rust.IsReservedEnvKey("SERVER_ROOT") || rust.IsReservedEnvKey("APP_URL") {
		t.Error("Laravel for Rust reserves SERVER_HOST/SERVER_PORT/PORT, not APP_URL or PHP's vars")
	}
}

func TestRuntimeVolumes(t *testing.T) {
	rust := &Project{Runtime: RuntimeLaravelRust, ImageType: "prebuilt"}
	got := runtimeVolumes(rust)
	want := []string{
		"ingot_cargo_registry:/usr/local/cargo/registry",
		"ingot_cargo_git:/usr/local/cargo/git",
		"ingot_cargo_build:/usr/local/cargo/build",
	}
	if !slices.Equal(got, want) {
		t.Errorf("runtimeVolumes = %v, want %v", got, want)
	}
	if v := runtimeVolumes(&Project{Runtime: RuntimeLaravelRust, ImageType: "custom"}); v != nil {
		t.Errorf("custom image got cache volumes %v", v)
	}
	if v := runtimeVolumes(&Project{Runtime: RuntimePHP}); v != nil {
		t.Errorf("PHP project got cache volumes %v", v)
	}
}
