package commands

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/aliasproject/ingot/internal/config"
	"github.com/aliasproject/ingot/internal/project"
	"github.com/aliasproject/ingot/internal/services"
	"github.com/aliasproject/ingot/internal/share"
	"github.com/aliasproject/ingot/internal/ssl"
)

// JSON output (--json) for the commands an agent reads state from: status,
// list, database list, share list, idle, env list, doctor and version. Each
// prints one JSON document on stdout; anything else the command prints
// (warnings, progress) goes to stderr, so stdout always parses. The shapes
// are pinned by golden files in testdata/json: change one only on purpose,
// with `go test ./internal/commands -run JSON -update`.

// jsonCommands are the commands --json works with: the command, and for
// compound commands the subcommand ("" when the command takes none).
var jsonCommands = map[string][]string{
	"status":    {""},
	"list":      {""},
	"ls":        {""},
	"database":  {"list", "ls"},
	"share":     {"list", "ls"},
	"idle":      {""},
	"env":       {"list", "ls"},
	"doctor":    {""},
	"version":   {""},
	"-v":        {""},
	"--version": {""},
}

// takeJSONFlag removes --json from args (without the program name) and
// reports whether it was there. It's accepted first (ingot --json status)
// or anywhere after a command that supports it (ingot database list
// --json). For any other command it's an error rather than ignored, and
// it's never taken from the arguments of exec, shell or a command run in
// the container, where --json may belong to the program run.
func takeJSONFlag(args []string) ([]string, bool, error) {
	asked := false
	if len(args) > 0 && args[0] == "--json" {
		asked, args = true, args[1:]
	}
	if len(args) == 0 {
		if asked {
			return args, true, fmt.Errorf("--json needs a command: %s", jsonCommandList())
		}
		return args, false, nil
	}

	subs, supported := jsonCommands[args[0]]
	if !supported {
		if asked {
			return args, true, fmt.Errorf("%s has no --json output. Commands with one: %s", args[0], jsonCommandList())
		}
		return args, false, nil
	}

	kept := []string{args[0]}
	for _, a := range args[1:] {
		if a == "--json" {
			asked = true
			continue
		}
		kept = append(kept, a)
	}
	if !asked {
		return args, false, nil
	}

	sub := ""
	if len(kept) > 1 && subs[0] != "" {
		sub = kept[1]
	}
	for _, s := range subs {
		if s == sub {
			return kept, true, nil
		}
	}
	return kept, true, fmt.Errorf("%s has no --json output. Commands with one: %s", strings.Join(kept[:min(2, len(kept))], " "), jsonCommandList())
}

func jsonCommandList() string {
	return "status, list, database list, share list, idle, env list, doctor, version"
}

// writeJSON prints v as indented JSON.
func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// emit prints a --json document on the real stdout (see Execute).
func (h *Handler) emit(v any) error {
	return writeJSON(h.jsonOut, v)
}

// versionJSON is `ingot version --json`.
type versionJSON struct {
	Version string `json:"version"`
}

// serviceJSON is one global service or database.
type serviceJSON struct {
	Name      string   `json:"name"`
	Container string   `json:"container"`
	Status    string   `json:"status"`
	Image     string   `json:"image,omitempty"`
	Ports     []string `json:"ports"`
}

func servicesJSON(svcs []*services.Service) []serviceJSON {
	out := []serviceJSON{}
	for _, s := range svcs {
		ports := s.Ports
		if ports == nil {
			ports = []string{}
		}
		out = append(out, serviceJSON{Name: s.Name, Container: s.Container, Status: s.Status, Image: s.Image, Ports: ports})
	}
	return out
}

// shareJSON is a project's active share.
type shareJSON struct {
	Project       string `json:"project"`
	URL           string `json:"url"`
	Mode          string `json:"mode"`
	Auth          bool   `json:"auth"`
	TunnelRunning bool   `json:"tunnel_running"`
}

func toShareJSON(sh *share.Share, running bool) *shareJSON {
	if sh == nil {
		return nil
	}
	return &shareJSON{Project: sh.Project, URL: sh.URL, Mode: sh.Mode, Auth: sh.Auth, TunnelRunning: running}
}

// linkJSON is a linked project: an app run on this computer.
type linkJSON struct {
	Project string `json:"project"`
	Port    string `json:"port"`
	Path    string `json:"path"`
	URL     string `json:"url"`
	// AppRunning: something listens on the port.
	AppRunning bool `json:"app_running"`
}

func toLinkJSON(l *ssl.Link, appRunning bool) linkJSON {
	return linkJSON{Project: l.Project, Port: l.Port, Path: l.Path, URL: l.URL(), AppRunning: appRunning}
}

// projectJSON is a project in `list` and `status`.
type projectJSON struct {
	Name    string `json:"name"`
	Runtime string `json:"runtime"`
	// Status is running, stopped, or not initialized.
	Status string `json:"status"`
	// Asleep: stopped, and the idle waker starts it on the next visit.
	Asleep bool   `json:"asleep"`
	Path   string `json:"path"`
	URL    string `json:"url"`
	// Idle describes the scale-to-zero setting (status only).
	Idle string `json:"idle,omitempty"`
	// Code says how the project's folder reaches the container, for the
	// runtimes that choose (status only).
	Code  string     `json:"code,omitempty"`
	Share *shareJSON `json:"share,omitempty"`
}

func toProjectJSON(p *project.Project, asleep bool) projectJSON {
	return projectJSON{Name: p.Name, Runtime: p.RuntimeName(), Status: p.Status, Asleep: asleep, Path: p.Path, URL: p.URL}
}

// listJSON is `ingot list --json`.
type listJSON struct {
	Projects []projectJSON `json:"projects"`
	Links    []linkJSON    `json:"links"`
}

// statusJSON is `ingot status --json`.
type statusJSON struct {
	Version   string        `json:"version"`
	Installed bool          `json:"installed"`
	Binary    string        `json:"binary"`
	Services  []serviceJSON `json:"services"`
	// Project is the current folder's project; Link the current folder's
	// link. Both are null when the folder has neither.
	Project *projectJSON `json:"project"`
	Link    *linkJSON    `json:"link"`
	Network networkJSON  `json:"network"`
	// Warnings are lookups that failed, so a missing service list or a
	// null project isn't taken for "none".
	Warnings []string `json:"warnings,omitempty"`
}

type networkJSON struct {
	// HostIP is empty when it couldn't be detected.
	HostIP  string `json:"host_ip"`
	DNSPort string `json:"dns_port"`
}

// databasesJSON is `ingot database list --json`.
type databasesJSON struct {
	Databases []databaseJSON `json:"databases"`
}

type databaseJSON struct {
	Name   string   `json:"name"`
	Type   string   `json:"type"`
	Image  string   `json:"image"`
	Status string   `json:"status"`
	Ports  []string `json:"ports"`
}

func toDatabasesJSON(dbs []*services.Service) databasesJSON {
	out := databasesJSON{Databases: []databaseJSON{}}
	for _, db := range dbs {
		dbType := "mysql"
		if strings.Contains(db.Image, "postgres") {
			dbType = "postgresql"
		}
		ports := db.Ports
		if ports == nil {
			ports = []string{}
		}
		out.Databases = append(out.Databases, databaseJSON{Name: db.Name, Type: dbType, Image: db.Image, Status: db.Status, Ports: ports})
	}
	return out
}

// sharesJSON is `ingot share list --json`.
type sharesJSON struct {
	Shares []shareJSON `json:"shares"`
}

// idleJSON is `ingot idle --json`.
type idleJSON struct {
	Project string `json:"project"`
	// Setting is the project's own setting: "" (the global timeout),
	// "off", or a duration such as "2h".
	Setting string `json:"setting"`
	// GlobalTimeout is the INGOT_IDLE_TIMEOUT the running waker uses; ""
	// for its default.
	GlobalTimeout string `json:"global_timeout"`
	Description   string `json:"description"`
	WakerRunning  bool   `json:"waker_running"`
}

// envJSON is `ingot env list --json`.
type envJSON struct {
	Project string            `json:"project"`
	Env     map[string]string `json:"env"`
}

// doctorJSON is `ingot doctor --json`.
type doctorJSON struct {
	Version  string        `json:"version"`
	Checks   []doctorCheck `json:"checks"`
	Passed   int           `json:"passed"`
	Warnings int           `json:"warnings"`
	Failed   int           `json:"failed"`
}

// doctorCheck is one line of the doctor report.
type doctorCheck struct {
	Section string `json:"section"`
	// Status is ok, warn, fail, or info (a note that isn't a check).
	Status  string `json:"status"`
	Message string `json:"message"`
	Fix     string `json:"fix,omitempty"`
}

func newVersionJSON() versionJSON { return versionJSON{Version: config.Version} }

// statusJSON gathers what `ingot status` shows.
func (h *Handler) statusJSON() statusJSON {
	out := statusJSON{
		Version:   config.Version,
		Installed: h.config.IsInstalled(),
		Binary:    config.IngotBinary,
		Services:  []serviceJSON{},
		Network:   networkJSON{DNSPort: h.config.Ports().DNS},
	}
	if svcs, err := h.services.Status(); err == nil {
		out.Services = servicesJSON(svcs)
	} else {
		out.Warnings = append(out.Warnings, "services: "+err.Error())
	}

	proj, err := h.projects.GetCurrentProject()
	if err != nil {
		out.Warnings = append(out.Warnings, "project: "+err.Error())
	}
	if err == nil && proj.Status == "not initialized" {
		if l, err := h.ssl.ReadLink(proj.Name); err == nil && l != nil {
			lj := toLinkJSON(l, listening(l.Port))
			out.Link = &lj
		}
	}
	if err == nil && proj.Status != "not initialized" {
		if err := h.setAddresses(proj); err != nil {
			out.Warnings = append(out.Warnings, "project url: "+err.Error())
		}
		pj := toProjectJSON(proj, h.projectAsleep(proj.Name, proj.Status))
		pj.Idle = h.describeIdle(proj.Idle)
		if proj.ChoosesMount() {
			pj.Code = proj.DescribeMount()
		}
		if sh, err := h.share.Get(proj.Name); err == nil && sh != nil {
			pj.Share = toShareJSON(sh, h.share.TunnelRunning(sh))
		}
		out.Project = &pj
	}

	if hostIP, err := services.GetHostIP(); err == nil {
		out.Network.HostIP = hostIP
	}
	return out
}

// NoDockerCommand names the command in args (without the program name) when
// it runs without Docker: "doctor" or "version" (also -v, --version), with
// whether --json was asked for. "" for any other command.
func NoDockerCommand(args []string) (string, bool) {
	rest, asJSON, err := takeJSONFlag(args)
	if err != nil || len(rest) == 0 {
		return "", false
	}
	switch rest[0] {
	case "doctor":
		return "doctor", asJSON
	case "version", "-v", "--version":
		return "version", asJSON
	}
	return "", false
}

// WantsJSON reports whether args (without the program name) ask for
// --json output, valid or not.
func WantsJSON(args []string) bool {
	_, asJSON, _ := takeJSONFlag(args)
	return asJSON
}

// PrintVersion prints the version, as `ingot version [--json]` does.
func PrintVersion(asJSON bool) {
	if asJSON {
		writeJSON(os.Stdout, newVersionJSON())
		return
	}
	fmt.Printf("Ingot v%s\n", config.Version)
}
