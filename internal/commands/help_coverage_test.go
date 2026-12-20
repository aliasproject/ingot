package commands

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// untestedCommands are the commands in `ingot help` that no test runs, each
// with the reason. They change the machine itself, so a test run would leave
// the trust store, the DNS resolver or /usr/local/bin altered. That they
// refuse to run with INGOT_NAMESPACE set is tested
// (TestNamespacedHandlerRefusesHostCommands).
var untestedCommands = map[string]string{
	"install":      "copies the binary to /usr/local/bin, sets up the DNS resolver and trusts the CA, with sudo",
	"cert install": "adds the CA to the system's and browsers' trust stores, with sudo",
	"dns-setup":    "rewrites the system's DNS resolver configuration, with sudo",
	"dns-cleanup":  "removes the system's DNS resolver configuration, with sudo",
}

// testRunners are the functions tests run commands with. The command is
// their first string literal: run(h, "start 8.4"), p.ingot("rm --yes").
var testRunners = []string{"run", "ingot", "ingotTTY", "ingotExit"}

// Every command `ingot help` lists is run by a unit test in this package or
// by the end-to-end test (e2e), or is in untestedCommands with the reason.
//
// It reads the tests' source, so it knows that a test runs the command, not
// how much the test checks (uninstall's only checks that it asks first). It
// sees only what help lists: a new command has to be added there.
func TestEveryHelpCommandHasATest(t *testing.T) {
	listed := helpCommands(captureStdout(t, ShowHelp))
	// Guards the parser: a change to help's layout mustn't empty the list.
	for _, known := range []string{"start", "env set", "share", "share stop", "database remove", "cert install", "help"} {
		if !slices.Contains(listed, known) {
			t.Fatalf("%q not found in help's COMMANDS; commands found: %q", known, listed)
		}
	}

	tested := testedCommands(t, listed)
	for _, command := range listed {
		reason, untested := untestedCommands[command]
		switch {
		case untested && strings.TrimSpace(reason) == "":
			t.Errorf("untestedCommands[%q] needs a reason", command)
		case untested && tested[command] != "":
			t.Errorf("%q is in untestedCommands but %s runs it; take it out", command, tested[command])
		case !untested && tested[command] == "":
			t.Errorf("`ingot help` lists %q but no test runs it. Add it to the end-to-end test (e2e/e2e_test.go) or a unit test here with run(h, %q)", command, command)
		}
	}
	for command := range untestedCommands {
		if !slices.Contains(listed, command) {
			t.Errorf("untestedCommands has %q, which `ingot help` doesn't list", command)
		}
	}
}

func TestHelpCommands(t *testing.T) {
	help := `USAGE:
  ingot [command]

COMMANDS:
  Projects:
    start [version]    Start the project
                        --name <name> names it
    remove [--yes]     Remove it
    env set K=V ...    Set env vars
    share [--auth u:p] Share it
    share stop         Stop sharing
    idle               Show it
    idle off|on|<dur>  Change it

OUTPUT:
    not-a-command      Nothing
`
	want := []string{"start", "remove", "env set", "share", "share stop", "idle"}
	if got := helpCommands(help); !slices.Equal(got, want) {
		t.Errorf("helpCommands = %q, want %q", got, want)
	}
}

func TestCommandIn(t *testing.T) {
	listed := []string{"env set", "share", "share stop", "start"}
	for line, want := range map[string]string{
		"start 8.4 --server-root /app": "start",
		"share":                        "share",
		"share --auth a:b":             "share",
		"share stop":                   "share stop",
		"env set A=1":                  "env set",
		"env":                          "",
		"unknown":                      "",
	} {
		if got := commandIn(line, listed); got != want {
			t.Errorf("commandIn(%q) = %q, want %q", line, got, want)
		}
	}
}

var (
	// helpCommandLine is a command in help's COMMANDS: indented four
	// spaces (a group's title has two, a description's next line more).
	helpCommandLine = regexp.MustCompile(`^ {4}([a-z].*)$`)
	commandWord     = regexp.MustCompile(`^[a-z][a-z-]*$`)
)

// helpCommands lists the commands in help's COMMANDS section, without their
// arguments: "start", "env set", "share stop".
func helpCommands(help string) []string {
	var commands []string
	in := false
	for _, line := range strings.Split(help, "\n") {
		if line != "" && line[0] != ' ' {
			in = line == "COMMANDS:"
			continue
		}
		m := helpCommandLine.FindStringSubmatch(line)
		if !in || m == nil {
			continue
		}
		usage, _, _ := strings.Cut(m[1], "  ") // the description follows
		var words []string
		for _, word := range strings.Fields(usage) {
			if !commandWord.MatchString(word) {
				break
			}
			words = append(words, word)
		}
		if command := strings.Join(words, " "); !slices.Contains(commands, command) {
			commands = append(commands, command)
		}
	}
	return commands
}

// commandIn returns the listed command an argument line runs, the longest
// that matches: "share stop", not "share".
func commandIn(line string, listed []string) string {
	words := strings.Fields(line)
	for n := min(2, len(words)); n > 0; n-- {
		if command := strings.Join(words[:n], " "); slices.Contains(listed, command) {
			return command
		}
	}
	return ""
}

// testedCommands maps each listed command a test runs to the file that does,
// from the source: the end-to-end test runs in its own CI job.
func testedCommands(t *testing.T, listed []string) map[string]string {
	t.Helper()
	tested := map[string]string{}
	for _, dir := range []string{".", filepath.Join("..", "..", "e2e")} {
		files, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
		if err != nil || len(files) == 0 {
			t.Fatalf("no test files in %s (%v)", dir, err)
		}
		for _, file := range files {
			parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(parsed, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				name := ""
				switch fn := call.Fun.(type) {
				case *ast.Ident:
					name = fn.Name
				case *ast.SelectorExpr:
					name = fn.Sel.Name
				}
				if !slices.Contains(testRunners, name) {
					return true
				}
				for _, arg := range call.Args {
					if lit, ok := arg.(*ast.BasicLit); ok && lit.Kind == token.STRING {
						line, _ := strconv.Unquote(lit.Value)
						if command := commandIn(line, listed); command != "" {
							tested[command] = file
						}
						break
					}
				}
				return true
			})
		}
	}
	return tested
}
