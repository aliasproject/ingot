//go:build e2e

// The end-to-end test runs the real ingot binary against a real Docker
// engine, the way a script or agent would: no terminal, no questions, state
// read from --json. It creates everything in its own INGOT_NAMESPACE, on its own
// ports, and checks that nothing outside it changed.
//
// It never runs install, dns-setup or cert install, which change the machine:
// curl's --resolve and -k stand in for the resolver and the trusted CA.
//
// CI runs it (the e2e job in .github/workflows/ci.yml, which shows the
// settings it needs). The build tag keeps it out of `go test ./...`.

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	commandTimeout = 5 * time.Minute // a first start pulls its image
	pageTimeout    = time.Minute
)

// mysqlCheck signs in to the MySQL host it's given as Laravel and WordPress
// do with Ingot's settings (root, empty password), then creates, fills and
// reads a table. It prints the server's version, how root signs in and the
// row. MySQL takes a while to set itself up on its first start.
const mysqlCheck = `<?php
for ($i = 0; ; $i++) {
    try {
        $db = new PDO("mysql:host=$argv[1]", "root", "", [PDO::ATTR_ERRMODE => PDO::ERRMODE_EXCEPTION]);
        break;
    } catch (PDOException $e) {
        if ($i == 60) throw $e;
        sleep(1);
    }
}
$db->exec("CREATE DATABASE app");
$db->exec("CREATE TABLE app.t (id INT PRIMARY KEY, name VARCHAR(20))");
$db->exec("INSERT INTO app.t VALUES (42, 'row-42')");
$plugin = $db->query("SELECT plugin FROM mysql.user WHERE user = 'root' AND host = '%'")->fetchColumn();
$name = $db->query("SELECT name FROM app.t")->fetchColumn();
$version = implode(".", array_slice(explode(".", $db->query("SELECT VERSION()")->fetchColumn()), 0, 2));
echo "MySQL $version $plugin $name\n";
`

func TestEndToEnd(t *testing.T) {
	e := setup(t)

	nowhere := e.folder("empty", nil)
	x := e.folder("x", map[string]string{
		"public/index.php": `<?php echo "x on PHP ", PHP_MAJOR_VERSION, ".", PHP_MINOR_VERSION;`,
		"web/index.php":    `<?php echo "x from web";`,
	})
	server := e.folder("server", map[string]string{
		"package.json": "{}",
		// httpd ignores SIGTERM as PID 1, so each recreate would wait out
		// docker stop's ten seconds.
		"Dockerfile": "FROM busybox:1.37\nSTOPSIGNAL SIGKILL\nWORKDIR /www\nCOPY index.html .\n" +
			"CMD exec httpd -f -p $PORT -h .\n",
		"index.html": "api as built",
	})
	web := e.folder("web", nil)

	e.step("version, help and network-help", func() {
		if v := decode[struct{ Version string }](e, nowhere.ingot("version --json")); v.Version == "" {
			t.Error("version --json has no version")
		}
		e.contains(nowhere.ingot("help"), "COMMANDS:")
		e.contains(nowhere.ingot("network-help"), "NETWORK ACCESS OPTIONS")
	})

	e.step("global start", func() {
		nowhere.ingot("global start")
		st := nowhere.status()
		e.servicesRun(st)
		if st.Project != nil {
			t.Errorf("an empty folder has a project: %+v", st.Project)
		}
		e.contains(nowhere.ingot("global status"), e.prefix+"proxy")
	})

	e.step("start a PHP project with no questions", func() {
		x.ingot("start 8.4 --server-root /app/public")
		p := x.project("running")
		if p.Name != "x" {
			t.Errorf("project name = %q, want x", p.Name)
		}
		if want := "https://x.test:" + os.Getenv("INGOT_HTTPS_PORT"); p.URL != want {
			t.Errorf("project url = %q, want %q", p.URL, want)
		}
		x.serves("x on PHP 8.4")
		if l := e.list(); len(l.Projects) != 1 || l.Projects[0].Name != "x" {
			t.Errorf("list --json = %+v, want only x", l)
		}
	})

	e.step("exec, shell and logs", func() {
		e.contains(x.ingot("exec php -v"), "PHP 8.4")
		e.contains(x.ingotTTY("shell", "echo shell-$((40+2)); exit\n"), "shell-42")
		x.ingot("logs --no-follow --tail 5")
		x.ingot("logs proxy --no-follow --tail 5")
	})

	e.step("env", func() {
		x.ingot("env set GREETING=hello OTHER=1")
		e.contains(x.ingot("exec printenv GREETING"), "hello")
		x.ingot("env unset OTHER")
		env := decode[struct{ Env map[string]string }](e, x.ingot("env list --json")).Env
		if len(env) != 1 || env["GREETING"] != "hello" {
			t.Errorf("env list --json = %v, want only GREETING=hello", env)
		}
	})

	e.step("idle", func() {
		type idle struct {
			Setting      string
			WakerRunning bool `json:"waker_running"`
		}
		x.ingot("idle off")
		if got := decode[idle](e, x.ingot("idle --json")); got.Setting != "off" || !got.WakerRunning {
			t.Errorf("idle --json after idle off = %+v", got)
		}
		x.ingot("idle 2h")
		if got := decode[idle](e, x.ingot("idle --json")); got.Setting != "2h" {
			t.Errorf("idle --json after idle 2h = %+v", got)
		}
		x.ingot("idle on")
		if got := decode[idle](e, x.ingot("idle --json")); got.Setting != "" {
			t.Errorf("idle --json after idle on = %+v", got)
		}
	})

	e.step("server-root and php", func() {
		x.ingot("server-root /app/web")
		x.serves("x from web")
		x.ingot("server-root /app/public")
		x.ingot("php 8.3")
		x.serves("x on PHP 8.3")
	})

	e.step("stop, start, restart and rebuild", func() {
		x.ingot("stop")
		if p := x.project("stopped"); p.Asleep {
			t.Error("a project stopped by hand is reported asleep")
		}
		x.serves("x is stopped")
		x.ingot("start")
		x.serves("x on PHP 8.3")
		x.ingot("restart")
		x.serves("x on PHP 8.3")
		x.ingot("rebuild")
		x.serves("x on PHP 8.3")
	})

	e.step("certificates", func() {
		e.contains(x.ingot("cert verify"), "CA certificate exists in Docker volume")
		e.contains(x.ingot("cert debug"), "CA exists in volume")
		x.ingot("cert renew")
		x.ingot("cert renew --all")
		x.ingot("cert repair")
		x.serves("x on PHP 8.3")

		x.ingot("cert remove")
		plain := "http://x.test:" + os.Getenv("INGOT_HTTP_PORT")
		if got := x.project("running").URL; got != plain {
			t.Errorf("status --json url after cert remove = %q, want %q", got, plain)
		}
		if l := e.list(); len(l.Projects) != 1 || l.Projects[0].URL != plain {
			t.Errorf("list --json after cert remove = %+v, want x at %s", l, plain)
		}
		x.serves("x on PHP 8.3")
		e.contains(x.ingotExit(1, "doctor --json"), plain)
		x.ingot("start")
		x.serves("x on PHP 8.3")
	})

	e.step("share list and stop, with nothing shared", func() {
		if s := decode[struct{ Shares []any }](e, x.ingot("share list --json")); len(s.Shares) != 0 {
			t.Errorf("share list --json = %v, want none", s.Shares)
		}
		e.contains(x.ingot("share stop"), "is not shared")
	})

	e.step("an app from its own Dockerfile", func() {
		server.ingot("start --name api --image dockerfile --port 3000 --mount none")
		if p := server.project("running"); p.Name != "api" {
			t.Errorf("project name = %q, want api", p.Name)
		}
		server.serves("api as built")

		server.ingot("port 3001")
		e.contains(server.ingot("port"), "3001")
		server.serves("api as built")

		server.write("index.html", "api from the folder")
		server.ingot("mount workdir")
		server.serves("api from the folder")

		server.write("index.html", "api rebuilt")
		server.ingot("image dockerfile --port 3000 --mount none")
		server.serves("api rebuilt")
	})

	e.step("link an app running on this computer", func() {
		app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			io.WriteString(w, "linked app")
		}))
		defer app.Close()
		_, port, _ := net.SplitHostPort(app.Listener.Addr().String())

		web.ingot("link %s", port)
		st := web.status()
		if st.Link == nil || st.Link.Port != port || !st.Link.AppRunning {
			t.Fatalf("status --json link = %+v, want port %s running", st.Link, port)
		}
		e.serves(st.Link.URL, "linked app")

		web.ingot("unlink")
		if st := web.status(); st.Link != nil {
			t.Errorf("status --json still has the link after unlink: %+v", st.Link)
		}
	})

	e.step("pause and resume", func() {
		nowhere.ingot("pause")
		e.nothingRuns()
		nowhere.ingot("resume")
		e.servicesRun(nowhere.status())
		x.project("running")
		x.serves("x on PHP 8.3")
		server.serves("api rebuilt")
	})

	type databases struct {
		Databases []struct {
			Type, Status string
			Ports        []string
		}
	}
	e.step("database add", func() {
		nowhere.ingot("database add postgresql 17")
		dbs := decode[databases](e, nowhere.ingot("database list --json")).Databases
		if len(dbs) != 1 || dbs[0].Type != "postgresql" || dbs[0].Status != "running" {
			t.Fatalf("database list --json = %+v, want postgresql running", dbs)
		}
		if ports := strings.Join(dbs[0].Ports, " "); !strings.Contains(ports, os.Getenv("INGOT_DATABASE_PORT")) {
			t.Errorf("database ports = %q, want %s", ports, os.Getenv("INGOT_DATABASE_PORT"))
		}
		e.eventually("PostgreSQL accepts connections", func() error {
			_, err := e.docker("exec", e.prefix+"postgresql", "pg_isready", "-U", "ingot")
			return err
		})
		x.serves("x on PHP 8.3")
	})

	e.step("add MySQL from the menus and use it from PHP", func() {
		// The first choices: MySQL, then its default version.
		nowhere.ingotTTY("database add", "1\n1\n")
		x.write("db.php", mysqlCheck)
		e.contains(x.ingot("exec php /app/db.php %s", e.prefix+"mysql"), "MySQL 9.7 caching_sha2_password row-42")
	})

	e.step("global refresh and restart", func() {
		nowhere.ingot("global refresh")
		nowhere.ingot("global restart")
		e.servicesRun(nowhere.status(), "mysql", "postgresql")
		x.serves("x on PHP 8.3")
	})

	e.step("doctor", func() {
		// It exits 1 here, for what only the commands this test mustn't run
		// would set up: the installed binary, the resolver and the trusted
		// CA. Anything else failing is a bug.
		out := nowhere.ingotExit(1, "doctor --json")
		report := decode[struct {
			Checks []struct{ Section, Status, Message, Fix string }
		}](e, out)
		if len(report.Checks) == 0 {
			t.Error("doctor --json has no checks")
		}
		for _, c := range report.Checks {
			hostFix := strings.HasPrefix(c.Fix, "ingot install") || strings.HasPrefix(c.Fix, "ingot dns-setup") || strings.HasPrefix(c.Fix, "ingot cert install")
			if c.Status == "fail" && !hostFix {
				t.Errorf("doctor: %s: %s (fix: %s)", c.Section, c.Message, c.Fix)
			}
		}
	})

	e.step("remove everything", func() {
		nowhere.ingot("database remove postgresql --yes")
		nowhere.ingot("database remove mysql --yes")
		if dbs := decode[databases](e, nowhere.ingot("database list --json")).Databases; len(dbs) != 0 {
			t.Errorf("database list --json after removing it = %+v", dbs)
		}
		server.ingot("remove --yes")
		address := x.project("running").URL
		x.ingot("rm --yes")
		for _, f := range []*folder{x, server} {
			if p := f.status().Project; p != nil {
				t.Errorf("status --json still has %s after removing it: %+v", f.name, p)
			}
		}
		if l := e.list(); len(l.Projects) != 0 || len(l.Links) != 0 {
			t.Errorf("list --json after removing everything = %+v", l)
		}
		e.serves(address, "No project here")
	})

	e.step("global stop", func() {
		nowhere.ingot("global stop")
		e.nothingRuns()
	})
}

type projectStatus struct {
	Name, Status, URL string
	Asleep            bool
}

type linkStatus struct {
	Port, URL  string
	AppRunning bool `json:"app_running"`
}

type status struct {
	Services []struct{ Name, Status string }
	Project  *projectStatus
	Link     *linkStatus
	Warnings []string
}

type list struct {
	Projects []projectStatus
	Links    []linkStatus
}

type env struct {
	t      *testing.T
	bin    string
	prefix string // what this namespace's Docker names start with
	root   string
}

// setup checks the run can't touch a real Ingot, and at the end removes what
// it made (or, after a failure, leaves it to be looked at).
func setup(t *testing.T) *env {
	t.Helper()
	if err := checkSettings(os.Getenv); err != nil {
		t.Fatal(err)
	}
	namespace, bin := os.Getenv("INGOT_NAMESPACE"), os.Getenv("INGOT_E2E_BIN")

	e := &env{t: t, bin: bin, prefix: "ingot-" + namespace + "_", root: t.TempDir()}
	if left := e.everything(); len(left) != 0 {
		t.Fatalf("namespace %q is already in use, by: %v", namespace, left)
	}
	outside := e.realSetup()
	t.Cleanup(func() {
		if after := e.realSetup(); after != outside {
			t.Errorf("Ingot's containers, networks or volumes outside namespace %q changed.\nbefore:\n%s\nafter:\n%s", namespace, outside, after)
		}
		if t.Failed() {
			t.Logf("left for debugging, in namespace %q: %v", namespace, e.everything())
			return
		}
		e.cleanUp()
	})
	return e
}

// step runs one part of the test and stops the test if it fails: later steps
// build on it.
func (e *env) step(name string, f func()) {
	e.t.Helper()
	start := time.Now()
	e.t.Logf("=== %s", name)
	f()
	if e.t.Failed() {
		e.t.Fatalf("%s failed", name)
	}
	e.t.Logf("    %s: %.1fs", name, time.Since(start).Seconds())
}

// folder is a project folder under the test's temporary one.
type folder struct {
	e    *env
	name string
	path string
}

func (e *env) folder(name string, files map[string]string) *folder {
	e.t.Helper()
	f := &folder{e: e, name: name, path: filepath.Join(e.root, name)}
	if err := os.MkdirAll(f.path, 0o755); err != nil {
		e.t.Fatal(err)
	}
	for file, content := range files {
		f.write(file, content)
	}
	return f
}

func (f *folder) write(file, content string) {
	f.e.t.Helper()
	path := filepath.Join(f.path, file)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.e.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		f.e.t.Fatal(err)
	}
}

// ingot runs a command in the folder, with no terminal, and returns its
// stdout. format is split at spaces into arguments.
//
// TestEveryHelpCommandHasATest (internal/commands) reads the commands passed
// to ingot, ingotExit and ingotTTY from this file, so write them as literals.
func (f *folder) ingot(format string, args ...any) string {
	f.e.t.Helper()
	return f.ingotExit(0, format, args...)
}

// ingotExit is ingot for a command that should exit with code.
func (f *folder) ingotExit(code int, format string, args ...any) string {
	f.e.t.Helper()
	line := fmt.Sprintf(format, args...)
	return f.exec(code, "ingot "+line, nil, f.e.bin, strings.Fields(line)...)
}

// ingotTTY runs an interactive command in a pseudo-terminal (script, from
// util-linux) and types input.
func (f *folder) ingotTTY(line, input string) string {
	f.e.t.Helper()
	return f.exec(0, "ingot "+line, strings.NewReader(input), "script", "-qec", f.e.bin+" "+line, "/dev/null")
}

func (f *folder) exec(code int, shown string, stdin io.Reader, name string, args ...string) string {
	f.e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir, cmd.Stdin = f.path, stdin
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) || cmd.ProcessState.ExitCode() != code {
		f.e.t.Fatalf("%s (in %s/): %v, want exit code %d\nstdout:\n%s\nstderr:\n%s", shown, f.name, err, code, stdout.String(), stderr.String())
	}
	return stdout.String()
}

func (f *folder) status() status {
	f.e.t.Helper()
	st := decode[status](f.e, f.ingot("status --json"))
	if len(st.Warnings) != 0 {
		f.e.t.Errorf("status --json in %s/ has warnings: %v", f.name, st.Warnings)
	}
	return st
}

// project returns the folder's project, which must have this status.
func (f *folder) project(want string) projectStatus {
	f.e.t.Helper()
	p := f.status().Project
	if p == nil || p.Status != want {
		f.e.t.Fatalf("status --json in %s/: project = %+v, want one that's %s", f.name, p, want)
	}
	return *p
}

// serves waits for the folder's project to answer with text at the address
// status --json gives.
func (f *folder) serves(text string) {
	f.e.t.Helper()
	p := f.status().Project
	if p == nil {
		f.e.t.Fatalf("%s/ has no project", f.name)
	}
	f.e.serves(p.URL, text)
}

// serves waits for address to answer with text. --resolve stands in for
// `ingot dns-setup`, -k for `ingot cert install`.
func (e *env) serves(address, text string) {
	e.t.Helper()
	u, err := url.Parse(address)
	if err != nil || u.Port() == "" {
		e.t.Fatalf("address %q has no port (%v)", address, err)
	}
	e.eventually(fmt.Sprintf("%s answers %q", address, text), func() error {
		out, err := exec.Command("curl", "-sSk", "--max-time", "10", "--resolve", u.Host+":127.0.0.1", address).CombinedOutput()
		if err != nil {
			return fmt.Errorf("curl: %v: %s", err, out)
		}
		if !strings.Contains(string(out), text) {
			return fmt.Errorf("got %q", out)
		}
		return nil
	})
}

func (e *env) eventually(what string, f func() error) {
	e.t.Helper()
	deadline := time.Now().Add(pageTimeout)
	for {
		err := f()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("not within %s: %s. Last try: %v", pageTimeout, what, err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func (e *env) contains(out, want string) {
	e.t.Helper()
	if !strings.Contains(out, want) {
		e.t.Errorf("output doesn't have %q:\n%s", want, out)
	}
}

// servicesRun checks the global services, and any databases named, are the
// ones status --json lists, all running.
func (e *env) servicesRun(st status, databases ...string) {
	e.t.Helper()
	var names []string
	for _, s := range st.Services {
		names = append(names, s.Name)
		if s.Status != "running" {
			e.t.Errorf("service %s is %s, want running", s.Name, s.Status)
		}
	}
	want := append([]string{"caddy", "dns", "idle", "mail"}, databases...)
	slices.Sort(names)
	slices.Sort(want)
	if !slices.Equal(names, want) {
		e.t.Errorf("status --json services = %v, want %v", names, want)
	}
}

// nothingRuns waits for docker ps to list none of the namespace's
// containers: it can still show one for a moment after docker stop returns.
func (e *env) nothingRuns() {
	e.t.Helper()
	e.eventually("every container has stopped", func() error {
		if up := e.owned("ps"); len(up) != 0 {
			return fmt.Errorf("still running: %v", up)
		}
		return nil
	})
}

func (e *env) list() list {
	e.t.Helper()
	f := &folder{e: e, name: ".", path: e.root}
	return decode[list](e, f.ingot("list --json"))
}

// decode reads a --json document, which must be all of stdout.
func decode[T any](e *env, out string) T {
	e.t.Helper()
	var v T
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		e.t.Fatalf("stdout isn't one JSON document: %v\n%s", err, out)
	}
	return v
}

func (e *env) docker(args ...string) (string, error) {
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("docker %s: %w: %s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out)), nil
}

// owned lists the names in this namespace that a docker list command
// ("ps", "ps -a", "volume ls", ...) gives.
func (e *env) owned(list string) []string {
	e.t.Helper()
	return e.named(list, e.prefix)
}

func (e *env) named(list, prefix string) []string {
	e.t.Helper()
	format := "{{.Name}}"
	switch strings.Fields(list)[0] {
	case "ps":
		format = "{{.Names}}"
	case "images":
		format = "{{.Repository}}:{{.Tag}}"
	}
	out, err := e.docker(append(strings.Fields(list), "--format", format)...)
	if err != nil {
		e.t.Fatal(err)
	}
	var names []string
	for _, name := range strings.Fields(out) {
		if strings.HasPrefix(name, prefix) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// everything lists all this namespace has in Docker.
func (e *env) everything() []string {
	e.t.Helper()
	return slices.Concat(e.owned("ps -a"), e.owned("volume ls"), e.owned("network ls"), e.named("images", "local/"+e.prefix))
}

// realSetup describes the un-namespaced Ingot's containers, with when each
// was started, and its networks and volumes. CI puts stand-ins there.
func (e *env) realSetup() string {
	e.t.Helper()
	lines := slices.Concat(e.named("volume ls", "ingot_"), e.named("network ls", "ingot_"))
	for _, name := range e.named("ps -a", "ingot_") {
		state, err := e.docker("inspect", "--format", "{{.Name}} {{.Id}} {{.State.Status}} {{.State.StartedAt}}", name)
		if err != nil {
			e.t.Fatal(err)
		}
		lines = append(lines, state)
	}
	return strings.Join(lines, "\n")
}

// cleanUp removes what's in the namespace, by exact name.
func (e *env) cleanUp() {
	e.t.Helper()
	for _, kind := range []struct {
		names  []string
		remove []string
	}{
		{e.owned("ps -a"), []string{"rm", "-f", "-v"}},
		{e.owned("volume ls"), []string{"volume", "rm"}},
		{e.owned("network ls"), []string{"network", "rm"}},
		{e.named("images", "local/"+e.prefix), []string{"image", "rm"}},
	} {
		if len(kind.names) == 0 {
			continue
		}
		if _, err := e.docker(append(kind.remove, kind.names...)...); err != nil {
			e.t.Error(err)
		}
	}
	if left := e.everything(); len(left) != 0 {
		e.t.Errorf("left behind: %v", left)
	}
}
