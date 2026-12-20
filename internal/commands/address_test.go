package commands

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aliasproject/ingot/internal/config"
)

// After `ingot cert remove` a project is served over HTTP only, and every
// command that gives its address must say so.
func TestAddressFollowsTheVhost(t *testing.T) {
	for _, tc := range []struct{ firstLine, want string }{
		{"site.test {", "https://site.test"},
		{"http://site.test {", "http://site.test"},
	} {
		h, fake, dir := closedStdin(t, "index.php")
		name := filepath.Base(dir)
		container := config.Name("project_" + name)
		fake.SetContainers(container)
		fake.SetRunning(container)
		fake.SetRunOutput("in *.caddyfile", name+".caddyfile\t"+tc.firstLine)

		output := func(command string) string {
			t.Helper()
			h.json = false
			var err error
			out := captureStdout(t, func() { err = run(h, command) })
			if err != nil {
				t.Fatalf("ingot %s: %v", command, err)
			}
			return out
		}

		var st statusJSON
		if err := json.Unmarshal([]byte(output("status --json")), &st); err != nil || st.Project == nil || st.Project.URL != tc.want {
			t.Errorf("status --json: project = %+v (%v), want url %s", st.Project, err, tc.want)
		}
		var l listJSON
		if err := json.Unmarshal([]byte(output("list --json")), &l); err != nil || len(l.Projects) != 1 || l.Projects[0].URL != tc.want {
			t.Errorf("list --json: %+v (%v), want url %s", l, err, tc.want)
		}
		for _, command := range []string{"status", "list"} {
			if out := output(command); !strings.Contains(out, "URL: "+tc.want+"\n") {
				t.Errorf("%s doesn't give %s:\n%s", command, tc.want, out)
			}
		}
		out := captureStdout(t, func() { h.Execute([]string{"ingot"}) })
		if !strings.Contains(out, "URL: "+tc.want+"\n") {
			t.Errorf("ingot with no command doesn't give %s:\n%s", tc.want, out)
		}
	}
}
