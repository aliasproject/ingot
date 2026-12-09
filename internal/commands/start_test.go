package commands

import (
	"reflect"
	"testing"

	"github.com/aliasproject/ingot/internal/project"
)

func TestStartPHPVersion(t *testing.T) {
	prebuilt := project.ImageChoice{}
	custom := project.ImageChoice{ImageType: "custom"}

	tests := []struct {
		name       string
		proj       project.Project
		choice     project.ImageChoice
		args       []string
		want       string
		wantPrompt bool
	}{
		{
			// ALI-2485: this used to be the default version, which made
			// Start recreate a project set to 8.3 on 8.4.
			name: "existing project, no argument keeps its version",
			proj: project.Project{Runtime: project.RuntimePHP, Status: "running", PHPVersion: "8.3"},
			want: "",
		},
		{
			name: "stopped project, no argument keeps its version",
			proj: project.Project{Runtime: project.RuntimePHP, Status: "stopped", PHPVersion: "8.3"},
			want: "",
		},
		{
			name: "existing project, version argument",
			proj: project.Project{Runtime: project.RuntimePHP, Status: "running", PHPVersion: "8.3"},
			args: []string{"8.5"},
			want: "8.5",
		},
		{
			name: "existing project, argument that isn't a version",
			proj: project.Project{Runtime: project.RuntimePHP, Status: "running", PHPVersion: "8.3"},
			args: []string{"latest"},
			want: "",
		},
		{
			name:       "new project on the prebuilt image is asked",
			proj:       project.Project{Runtime: project.RuntimePHP, Status: "not initialized"},
			choice:     prebuilt,
			want:       "8.2",
			wantPrompt: true,
		},
		{
			name: "new project with a version argument isn't asked",
			proj: project.Project{Runtime: project.RuntimePHP, Status: "not initialized"},
			args: []string{"8.4"},
			want: "8.4",
		},
		{
			name:   "new project on a custom image isn't asked",
			proj:   project.Project{Runtime: project.RuntimePHP, Status: "not initialized"},
			choice: custom,
			want:   "",
		},
		{
			name: "Laravel for Rust project has no PHP version",
			proj: project.Project{Runtime: project.RuntimeLaravelRust, Status: "not initialized"},
			args: []string{"8.4"},
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prompted := false
			got := startPHPVersion(&tt.proj, tt.choice, tt.args, func() string {
				prompted = true
				return "8.2"
			})
			if got != tt.want {
				t.Errorf("startPHPVersion() = %q, want %q", got, tt.want)
			}
			if prompted != tt.wantPrompt {
				t.Errorf("prompted = %v, want %v", prompted, tt.wantPrompt)
			}
		})
	}
}

func TestShownPHPVersion(t *testing.T) {
	tests := []struct{ chosen, stored, want string }{
		{"8.5", "8.3", "8.5"}, // version argument or prompt
		{"", "8.3", "8.3"},    // existing project keeps its version
		{"", "", "8.4"},       // new project on a custom image: Start's default
	}
	for _, tt := range tests {
		if got := shownPHPVersion(tt.chosen, tt.stored, "8.4"); got != tt.want {
			t.Errorf("shownPHPVersion(%q, %q) = %q, want %q", tt.chosen, tt.stored, got, tt.want)
		}
	}
}

func TestSetupFlagsName(t *testing.T) {
	cases := []struct {
		args     []string
		name     string
		rest     []string
		wantsErr bool
	}{
		{[]string{"8.3"}, "", []string{"8.3"}, false},
		{[]string{"--name", "gps"}, "gps", nil, false},
		{[]string{"--name=gps", "8.3"}, "gps", []string{"8.3"}, false},
		{[]string{"8.3", "--name", "gps"}, "gps", []string{"8.3"}, false},
		{[]string{"--name", "a", "--name", "b"}, "b", nil, false},
		{[]string{"--name"}, "", nil, true},
		{[]string{"--name="}, "", nil, true},
		{[]string{"--name", ""}, "", nil, true},
	}
	for _, c := range cases {
		f, rest, err := takeSetupFlags(c.args)
		name := f.name
		if err != nil {
			rest = nil
		}
		if (err != nil) != c.wantsErr || name != c.name || !reflect.DeepEqual(rest, c.rest) {
			t.Errorf("takeSetupFlags(%q) = %q, %q, %v; want %q, %q, error %v", c.args, name, rest, err, c.name, c.rest, c.wantsErr)
		}
	}
}
