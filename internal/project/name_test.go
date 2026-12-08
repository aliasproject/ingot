package project

import (
	"os"
	"path/filepath"
	"testing"
)

func TestValidateProjectName(t *testing.T) {
	for _, ok := range []string{"gps", "my-app", "a", "app2"} {
		if err := ValidateProjectName(ok); err != nil {
			t.Errorf("ValidateProjectName(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", "GPS", "-gps", "gps-", "my_app", "a.b", "../x"} {
		if err := ValidateProjectName(bad); err == nil {
			t.Errorf("ValidateProjectName(%q) = nil, want an error", bad)
		}
	}
}

func TestPickProjectName(t *testing.T) {
	cases := []struct {
		folder   string
		names    []string
		want     string
		labelled bool
	}{
		{"server", nil, "server", false},
		{"server", []string{"gps"}, "gps", true},
		{"server", []string{"gps", "server"}, "server", true},
	}
	for _, c := range cases {
		got, labelled := pickProjectName(c.folder, c.names)
		if got != c.want || labelled != c.labelled {
			t.Errorf("pickProjectName(%q, %v) = %q, %v; want %q, %v", c.folder, c.names, got, labelled, c.want, c.labelled)
		}
	}
}

func TestResolveProjectName(t *testing.T) {
	if got, err := resolveProjectName("server", false, ""); got != "server" || err != nil {
		t.Errorf("no --name: got %q, %v", got, err)
	}
	if got, err := resolveProjectName("server", false, "gps"); got != "gps" || err != nil {
		t.Errorf("--name on a new folder: got %q, %v", got, err)
	}
	if got, err := resolveProjectName("gps", true, "gps"); got != "gps" || err != nil {
		t.Errorf("--name matching the folder's project: got %q, %v", got, err)
	}
	if _, err := resolveProjectName("server", true, "gps"); err == nil {
		t.Error("--name on a folder that already has another project: want an error")
	}
}

func TestOtherFolder(t *testing.T) {
	root := t.TempDir()
	server := filepath.Join(root, "repo", "server")
	other := filepath.Join(root, "other", "server")
	link := filepath.Join(root, "link")
	for _, d := range []string{server, other} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(server, link); err != nil {
		t.Fatal(err)
	}
	// Under a file, so stat fails with ENOTDIR rather than "doesn't exist":
	// a folder that can't be checked.
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	unreadable := filepath.Join(file, "server")

	cases := []struct {
		name         string
		started, cwd string
		explicit     bool
		want         string
	}{
		{"this folder's own container", server, server, false, ""},
		{"another live folder's, by folder name", server, other, false, server},
		{"another live folder's, by --name", server, other, true, server},
		{"the same folder through a symlink", link, server, false, ""},
		{"started from a folder since moved", filepath.Join(root, "gone", "server"), other, false, ""},
		{"started from a folder that can't be checked", unreadable, other, false, unreadable},
		{"no path label, folder name", "", other, false, ""},
		{"no path label, --name", "", other, true, "another folder (an older Ingot's)"},
	}
	for _, c := range cases {
		if got := otherFolder(c.started, c.cwd, c.explicit); got != c.want {
			t.Errorf("%s: otherFolder = %q, want %q", c.name, got, c.want)
		}
	}
}
