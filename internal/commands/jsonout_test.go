package commands

import (
	"bytes"
	"encoding/json"
	"flag"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/aliasproject/ingot/internal/config"
	"github.com/aliasproject/ingot/internal/project"
	"github.com/aliasproject/ingot/internal/services"
	"github.com/aliasproject/ingot/internal/share"
	"github.com/aliasproject/ingot/internal/ssl"
)

var update = flag.Bool("update", false, "rewrite the --json golden files in testdata/json")

// golden compares v, as --json prints it, with testdata/json/<name>.golden.
// The version is replaced by a placeholder so a release doesn't change the
// files.
func golden(t *testing.T, name string, v any) {
	t.Helper()
	var buf bytes.Buffer
	if err := writeJSON(&buf, v); err != nil {
		t.Fatal(err)
	}
	got := strings.ReplaceAll(buf.String(), `"`+config.Version+`"`, `"<version>"`)
	if !json.Valid([]byte(got)) {
		t.Fatalf("%s isn't valid JSON:\n%s", name, got)
	}
	path := filepath.Join("testdata", "json", name+".golden")
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with -update to create it)", err)
	}
	if got != string(want) {
		t.Errorf("%s --json output changed. If on purpose, run go test ./internal/commands -run JSON -update\ngot:\n%s\nwant:\n%s", name, got, want)
	}
}

func fixtureProject() *project.Project {
	return &project.Project{Name: "blog", Path: "/home/dev/blog", Status: "running", URL: "https://blog.test", Runtime: project.RuntimePHP}
}

func TestJSONVersion(t *testing.T) {
	golden(t, "version", newVersionJSON())
}

func TestJSONStatus(t *testing.T) {
	pj := toProjectJSON(fixtureProject(), false)
	pj.Idle = project.DescribeIdle("", "30m")
	pj.Share = toShareJSON(&share.Share{Project: "blog", URL: "https://blog.example.com", Mode: share.ModeNamed, Auth: true}, true)
	golden(t, "status", statusJSON{
		Version:   config.Version,
		Installed: true,
		Binary:    config.IngotBinary,
		Services: servicesJSON([]*services.Service{
			{Name: "dns", Container: "ingot_dns", Status: "running", Image: "ghcr.io/aliasproject/dns:latest", Ports: []string{"5354:53"}},
			{Name: "idle", Container: "ingot_idle", Status: "not found"},
		}),
		Project: &pj,
		Network: networkJSON{HostIP: "192.0.2.10", DNSPort: "5354"},
	})

	// A folder with a link and no project.
	lj := toLinkJSON(&ssl.Link{Project: "vite", Port: "5173", Path: "/home/dev/vite", HTTPS: true}, false)
	golden(t, "status-link", statusJSON{Version: config.Version, Binary: config.IngotBinary, Services: []serviceJSON{}, Link: &lj, Network: networkJSON{DNSPort: "5354"}})
}

func TestJSONList(t *testing.T) {
	stopped := fixtureProject()
	stopped.Name, stopped.Status, stopped.Runtime = "shop", "stopped", project.RuntimeLaravelRust
	golden(t, "list", listJSON{
		Projects: []projectJSON{toProjectJSON(fixtureProject(), false), toProjectJSON(stopped, true)},
		Links:    []linkJSON{toLinkJSON(&ssl.Link{Project: "vite", Port: "5173", Path: "/home/dev/vite", HTTPS: true}, true)},
	})
	golden(t, "list-empty", listJSON{Projects: []projectJSON{}, Links: []linkJSON{}})
}

func TestJSONDatabaseList(t *testing.T) {
	golden(t, "database-list", toDatabasesJSON([]*services.Service{
		{Name: "mysql", Container: "ingot_mysql", Image: "mysql:8.0", Status: "running", Ports: []string{"3306:3306"}},
		{Name: "postgresql", Container: "ingot_postgresql", Image: "postgres:16", Status: "not found"},
	}))
	golden(t, "database-list-empty", toDatabasesJSON(nil))
}

func TestJSONShareList(t *testing.T) {
	golden(t, "share-list", sharesJSON{Shares: []shareJSON{
		*toShareJSON(&share.Share{Project: "blog", URL: "https://abc.trycloudflare.com", Mode: share.ModeQuick}, true),
		*toShareJSON(&share.Share{Project: "shop", URL: "https://shop.example.com", Mode: share.ModeNamed, Auth: true}, false),
	}})
}

func TestJSONIdle(t *testing.T) {
	golden(t, "idle", idleJSON{Project: "blog", Setting: "2h", GlobalTimeout: "30m", Description: project.DescribeIdle("2h", "30m"), WakerRunning: true})
}

func TestJSONEnvList(t *testing.T) {
	golden(t, "env-list", envJSON{Project: "blog", Env: map[string]string{"APP_DEBUG": "true", "DB_HOST": "ingot_mysql"}})
}

func TestJSONDoctor(t *testing.T) {
	r := &doctorReport{quiet: true}
	r.section("DOCKER")
	r.ok("Docker daemon responding (server %s)", "29.0.0")
	r.section("SERVICES")
	r.warn("ingot_idle isn't running", "ingot global start")
	r.fail("ingot_proxy is not running", "ingot global restart")
	r.info("2 projects")
	golden(t, "doctor", r.json())

	var out bytes.Buffer
	if err := r.finish(&out); err == nil {
		t.Error("doctor --json with a failed check didn't fail")
	}
	if !json.Valid(out.Bytes()) {
		t.Errorf("doctor --json printed invalid JSON:\n%s", out.String())
	}
}

func TestTakeJSONFlag(t *testing.T) {
	for _, tc := range []struct {
		args   string
		rest   string
		asJSON bool
		err    bool
	}{
		{"status", "status", false, false},
		{"--json status", "status", true, false},
		{"status --json", "status", true, false},
		{"database list --json", "database list", true, false},
		{"--json database ls", "database ls", true, false},
		{"share list --json", "share list", true, false},
		{"env list --json", "env list", true, false},
		{"idle --json", "idle", true, false},
		{"idle 2h --json", "idle 2h", true, false},
		{"doctor --json", "doctor", true, false},
		{"version --json", "version", true, false},
		{"--json --version", "--version", true, false},
		// Not supported: an error, not silently ignored.
		{"--json start", "start", true, true},
		{"env set A=1 --json", "env set A=1", true, true},
		{"database add --json", "database add", true, true},
		{"--json", "", true, true},
		// The program run in the container keeps its own --json.
		{"exec php artisan route:list --json", "exec php artisan route:list --json", false, false},
		{"composer show --json", "composer show --json", false, false},
	} {
		rest, asJSON, err := takeJSONFlag(strings.Fields(tc.args))
		if strings.Join(rest, " ") != tc.rest || asJSON != tc.asJSON || (err != nil) != tc.err {
			t.Errorf("takeJSONFlag(%q) = %q, %v, %v; want %q, %v, error %v", tc.args, strings.Join(rest, " "), asJSON, err, tc.rest, tc.asJSON, tc.err)
		}
	}
}

// --json prints only the JSON document on stdout. The zero Handler has no
// Docker client, so this runs nothing but the version.
func TestExecuteJSONWritesOnlyJSONToStdout(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	err = (&Handler{}).Execute([]string{"ingot", "version", "--json"})
	os.Stdout = stdout
	w.Close()
	out, _ := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	var got versionJSON
	if err := json.Unmarshal(out, &got); err != nil || got.Version != config.Version {
		t.Fatalf("stdout = %q (%v), want only {\"version\": %q}", out, err, config.Version)
	}
}

func TestNoDockerCommand(t *testing.T) {
	for args, want := range map[string]struct {
		cmd    string
		asJSON bool
	}{
		"doctor":           {"doctor", false},
		"doctor --json":    {"doctor", true},
		"--json version":   {"version", true},
		"-v":               {"version", false},
		"--version --json": {"version", true},
		"status":           {"", false},
		"--json start":     {"", false},
	} {
		cmd, asJSON := NoDockerCommand(strings.Fields(args))
		if cmd != want.cmd || asJSON != want.asJSON {
			t.Errorf("NoDockerCommand(%q) = %q, %v; want %q, %v", args, cmd, asJSON, want.cmd, want.asJSON)
		}
	}
}

func TestParseLogsArgsEmptyTail(t *testing.T) {
	// An unset $N: `ingot logs --tail "$N"` must fail, not dump everything.
	for _, args := range [][]string{{"--tail", ""}, {"-n", ""}, {"--tail="}, {"--tail", "12345678901234567890"}} {
		if _, err := parseLogsArgs(args); err == nil {
			t.Errorf("parseLogsArgs(%q) accepted", args)
		}
	}
}

func TestParseLogsArgs(t *testing.T) {
	for _, tc := range []struct {
		args string
		want []string // docker args for container "c", or nil for an error
		name string
	}{
		{"", []string{"logs", "-f", "c"}, ""},
		{"--no-follow", []string{"logs", "c"}, ""},
		{"--no-follow --tail 50", []string{"logs", "--tail", "50", "c"}, ""},
		{"proxy --tail=20", []string{"logs", "-f", "--tail", "20", "c"}, "proxy"},
		{"--tail", nil, ""},
		{"--tail many", nil, ""},
		{"--tail=", nil, ""},
		{"--tail +5", nil, ""},
		{"--tail -1", nil, ""},
		{"--bogus", nil, ""},
		{"a b", nil, ""},
	} {
		opts, err := parseLogsArgs(strings.Fields(tc.args))
		if tc.want == nil {
			if err == nil {
				t.Errorf("parseLogsArgs(%q) accepted", tc.args)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseLogsArgs(%q): %v", tc.args, err)
			continue
		}
		if got := opts.dockerArgs("c"); !reflect.DeepEqual(got, tc.want) || opts.container != tc.name {
			t.Errorf("parseLogsArgs(%q) = %v (container %q), want %v (%q)", tc.args, got, opts.container, tc.want, tc.name)
		}
	}
}

// main skips the first-run installer for these, so its banners never
// reach a --json caller's stdout.
func TestWantsJSON(t *testing.T) {
	for args, want := range map[string]bool{
		"status --json":  true,
		"--json list":    true,
		"--json exec ls": true, // an error later, but still a JSON caller
		"status":         false,
		"exec ls --json": false,
		"database list":  false,
		"":               false,
	} {
		if got := WantsJSON(strings.Fields(args)); got != want {
			t.Errorf("WantsJSON(%q) = %v, want %v", args, got, want)
		}
	}
}
