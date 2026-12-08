package project

import "testing"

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
	exists := func(p string) bool { return p == "/repo/server" || p == "/other/gps" }
	cases := []struct {
		name         string
		started, cwd string
		explicit     bool
		want         string
	}{
		{"this folder's own container", "/other/gps", "/other/gps", false, ""},
		{"another live folder's, by folder name", "/repo/server", "/other/server", false, "/repo/server"},
		{"another live folder's, by --name", "/repo/server", "/other/x", true, "/repo/server"},
		{"started from a folder since moved", "/gone/server", "/repo2/server", false, ""},
		{"no path label, folder name", "", "/repo/shop", false, ""},
		{"no path label, --name", "", "/repo/server", true, "another folder"},
	}
	for _, c := range cases {
		if got := otherFolder(c.started, c.cwd, c.explicit, exists); got != c.want {
			t.Errorf("%s: otherFolder = %q, want %q", c.name, got, c.want)
		}
	}
}
