package commands

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/aliasproject/ingot/internal/config"
	"github.com/aliasproject/ingot/internal/docker/dockertest"
	"github.com/aliasproject/ingot/internal/utils"
)

func TestTakeSetupFlags(t *testing.T) {
	f, rest, err := takeSetupFlags(strings.Fields("8.4 --image pull:node:22 --mount=workdir --port 3000 --server-root /app/web --build-arg A=1 --build-arg B= --name api"))
	if err != nil {
		t.Fatal(err)
	}
	want := setupFlags{name: "api", image: "pull", imageURL: "node:22", mount: "workdir", port: "3000", serverRoot: "/app/web", buildArgs: map[string]string{"A": "1", "B": ""}}
	if !reflect.DeepEqual(f, want) || !reflect.DeepEqual(rest, []string{"8.4"}) {
		t.Errorf("takeSetupFlags = %+v, %q; want %+v, [8.4]", f, rest, want)
	}
	for _, bad := range []string{"--image", "--image pull:", "--image docker", "--mount relative", "--mount /", "--port 0", "--port x", "--build-arg NOVALUE", "--server-root", "--name="} {
		if _, _, err := takeSetupFlags(strings.Fields(bad)); err == nil {
			t.Errorf("takeSetupFlags(%q) accepted", bad)
		}
	}
}

func TestTakeYesFlag(t *testing.T) {
	for args, want := range map[string]struct {
		rest string
		yes  bool
	}{
		"--yes remove":                  {"remove", true},
		"-y uninstall":                  {"uninstall", true},
		"remove --yes":                  {"remove", true},
		"database remove mysql -y":      {"database remove mysql", true},
		"remove":                        {"remove", false},
		"exec rm -y file":               {"exec rm -y file", false},
		"apt-get install -y curl":       {"apt-get install -y curl", false},
		"--yes exec apt-get install -y": {"exec apt-get install -y", true},
	} {
		rest, yes := takeYesFlag(strings.Fields(args))
		if strings.Join(rest, " ") != want.rest || yes != want.yes {
			t.Errorf("takeYesFlag(%q) = %q, %v; want %q, %v", args, strings.Join(rest, " "), yes, want.rest, want.yes)
		}
	}
}

// closedStdin runs commands in a fresh project folder with no terminal on
// stdin, against a fake docker.
func closedStdin(t *testing.T, files ...string) (*Handler, *dockertest.Fake, string) {
	t.Helper()
	savedTerm, savedYes := utils.StdinIsTerminal, utils.AssumeYes
	t.Cleanup(func() { utils.StdinIsTerminal, utils.AssumeYes = savedTerm, savedYes })
	utils.StdinIsTerminal = func() bool { return false }
	utils.AssumeYes = false

	dir := filepath.Join(t.TempDir(), "site")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	wd, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(wd) })

	client, fake := dockertest.New(t)
	// Global services can't start in the fake, so a command that gets past
	// its questions stops there, quickly.
	fake.FailCommands("compose")
	return NewHandler(client, config.Get()), fake, dir
}

func run(h *Handler, args string) error {
	return h.Execute(append([]string{"ingot"}, strings.Fields(args)...))
}

func wantNeedsAnswer(t *testing.T, err error, flag string) {
	t.Helper()
	var na *utils.NeedsAnswerError
	if !errors.As(err, &na) || !strings.Contains(err.Error(), flag) {
		t.Fatalf("err = %v, want one naming %s", err, flag)
	}
}

func wantAnswered(t *testing.T, err error) {
	t.Helper()
	var na *utils.NeedsAnswerError
	if errors.As(err, &na) {
		t.Fatalf("still asked a question: %v", err)
	}
}

func TestStartPHPWithoutATerminal(t *testing.T) {
	h, _, _ := closedStdin(t, "index.php")
	wantNeedsAnswer(t, run(h, "start"), "ingot start 8.4")
	wantNeedsAnswer(t, run(h, "start 8.4"), "--server-root")
	wantAnswered(t, run(h, "start 8.4 --server-root /app/public"))
}

func TestStartPHPWithADockerfileWithoutATerminal(t *testing.T) {
	h, _, _ := closedStdin(t, "index.php", "Dockerfile")
	wantNeedsAnswer(t, run(h, "start"), "--image")
	// A custom image brings its own PHP, so no version is asked for.
	wantAnswered(t, run(h, "start --image dockerfile --server-root /app/public"))
	wantAnswered(t, run(h, "start 8.3 --image prebuilt --server-root /app/public"))
}

func TestStartAppWithoutATerminal(t *testing.T) {
	h, _, _ := closedStdin(t, "package.json")
	wantNeedsAnswer(t, run(h, "start"), "--image")
	wantNeedsAnswer(t, run(h, "start --image pull:node:22"), "--port")
	wantNeedsAnswer(t, run(h, "start --image pull:node:22 --port 3000"), "--mount")
	wantAnswered(t, run(h, "start --image pull:node:22 --port 3000 --mount workdir"))
}

func TestRemoveWithoutATerminal(t *testing.T) {
	h, fake, dir := closedStdin(t, "index.php")
	container := config.Name("project_" + filepath.Base(dir))
	fake.SetContainers(container)
	fake.SetRunning(container)

	wantNeedsAnswer(t, run(h, "remove"), "--yes")
	for _, call := range fake.Calls() {
		if call[0] == "rm" || call[0] == "stop" {
			t.Fatalf("removed without an answer: %v", call)
		}
	}

	run(h, "remove --yes")
	removed := false
	for _, call := range fake.Calls() {
		removed = removed || (call[0] == "rm" && call[len(call)-1] == container)
	}
	if !removed {
		t.Errorf("remove --yes didn't remove %s: %v", container, fake.Calls())
	}
}

func TestDatabaseCommandsWithoutATerminal(t *testing.T) {
	h, fake, _ := closedStdin(t)
	mysql, postgres := config.Name("mysql"), config.Name("postgresql")
	fake.SetContainers(mysql, postgres)
	fake.SetInspect(mysql, `[{"Id":"m","Name":"/`+mysql+`","Config":{"Image":"mysql:8.0","Labels":{"ingot.service.type":"database","ingot.database.type":"mysql","ingot.database.version":"8.0","ingot.database.port":"3306"}},"State":{"Status":"running","Running":true}}]`)
	fake.SetInspect(postgres, `[{"Id":"p","Name":"/`+postgres+`","Config":{"Image":"postgres:16","Labels":{"ingot.service.type":"database","ingot.database.type":"postgresql","ingot.database.version":"16","ingot.database.port":"5432"}},"State":{"Status":"running","Running":true}}]`)

	wantNeedsAnswer(t, run(h, "database add"), "ingot database add mysql 9.7")
	wantNeedsAnswer(t, run(h, "database add mysql"), "the version (9.7, 8.4, 8.0): ingot database add mysql 9.7")
	wantNeedsAnswer(t, run(h, "database remove"), "ingot database remove <mysql|postgresql>")
	wantNeedsAnswer(t, run(h, "database remove mysql"), "--yes")
	if err := run(h, "database remove mariadb --yes"); err == nil || !strings.Contains(err.Error(), "no database") {
		t.Errorf("removing a database that isn't there: %v", err)
	}
}

// Installing again must not offer another version of a database that's
// already there: it would start on a new, empty volume.
func TestInstallerSeesAnExistingDatabase(t *testing.T) {
	h, fake, _ := closedStdin(t)
	mysql := config.Name("mysql")
	fake.SetContainers(mysql)
	fake.SetInspect(mysql, `[{"Id":"m","Name":"/`+mysql+`","Config":{"Image":"mysql:8.0","Labels":{"ingot.service.type":"database","ingot.database.type":"mysql","ingot.database.version":"8.0","ingot.database.port":"3306"}},"State":{"Status":"running","Running":true}}]`)
	// The config is shared by every test in the package.
	forget := func() {
		h.config.RemoveDatabase("mysql")
		h.config.RemoveDatabase("postgresql")
	}
	forget()
	t.Cleanup(forget)

	i := NewInstaller(h.docker, h.config, h.services, h.ssl)
	if got := i.databaseVersion("mysql"); got != "8.0" {
		t.Errorf("databaseVersion(mysql) = %q, want 8.0", got)
	}
	if got := i.databaseVersion("postgresql"); got != "" {
		t.Errorf("databaseVersion(postgresql) = %q, want none", got)
	}
}

func TestUninstallWithoutATerminal(t *testing.T) {
	h, fake, _ := closedStdin(t)
	wantNeedsAnswer(t, run(h, "uninstall"), "--yes")
	if calls := fake.Calls(); len(calls) != 0 {
		t.Errorf("uninstall ran docker without an answer: %v", calls)
	}
}

// On a first start, INGOT_BUILD_ARG_<NAME> set but empty builds without
// the arg, as on a rebuild; unset, it's a question that needs a flag.
func TestFirstStartBuildArgsWithoutATerminal(t *testing.T) {
	saved := utils.StdinIsTerminal
	t.Cleanup(func() { utils.StdinIsTerminal = saved })
	utils.StdinIsTerminal = func() bool { return false }

	dockerfile := filepath.Join(t.TempDir(), "Dockerfile")
	if err := os.WriteFile(dockerfile, []byte("FROM alpine\nARG NPM_TOKEN\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := promptForBuildArgs(dockerfile, nil)
	wantNeedsAnswer(t, err, "--build-arg NPM_TOKEN=")

	t.Setenv("INGOT_BUILD_ARG_NPM_TOKEN", "")
	args, err := promptForBuildArgs(dockerfile, nil)
	if err != nil {
		t.Fatalf("set but empty: %v, want a build without it", err)
	}
	if _, ok := args["NPM_TOKEN"]; ok {
		t.Errorf("set but empty: args = %v, want NPM_TOKEN left out", args)
	}
}
