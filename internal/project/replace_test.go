package project

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aliasproject/ingot/internal/docker"
)

// fakeOps is an in-memory Docker holding containers by name.
type fakeOps struct {
	containers map[string]*docker.ContainerInfo
	failRename string // a "from" name whose rename fails
	failStart  bool
	log        string
	calls      []string
}

func newFakeOps(containers ...*docker.ContainerInfo) *fakeOps {
	f := &fakeOps{containers: map[string]*docker.ContainerInfo{}}
	for _, c := range containers {
		f.containers[c.Name] = c
	}
	return f
}

func (f *fakeOps) Inspect(name string) (*docker.ContainerInfo, error) {
	if c, ok := f.containers[name]; ok {
		copy := *c
		return &copy, nil
	}
	return nil, docker.ErrContainerNotFound
}

func (f *fakeOps) Rename(from, to string) error {
	f.calls = append(f.calls, "rename "+from+" "+to)
	if from == f.failRename {
		return errors.New("rename failed")
	}
	c, ok := f.containers[from]
	if !ok {
		return docker.ErrContainerNotFound
	}
	if _, taken := f.containers[to]; taken {
		return errors.New("name in use")
	}
	delete(f.containers, from)
	c.Name = to
	f.containers[to] = c
	return nil
}

func (f *fakeOps) Stop(name string) error {
	f.calls = append(f.calls, "stop "+name)
	if c, ok := f.containers[name]; ok {
		c.State, c.Status = "stopped", "exited"
		return nil
	}
	return docker.ErrContainerNotFound
}

func (f *fakeOps) Start(name string) error {
	f.calls = append(f.calls, "start "+name)
	if f.failStart {
		return errors.New("start failed")
	}
	if c, ok := f.containers[name]; ok {
		c.State, c.Status = "running", "running"
		return nil
	}
	return docker.ErrContainerNotFound
}

func (f *fakeOps) Remove(name string) error {
	f.calls = append(f.calls, "remove "+name)
	delete(f.containers, name)
	return nil
}

func (f *fakeOps) LogTail(string) string { return f.log }
func (f *fakeOps) Sleep(time.Duration)   {}
func (f *fakeOps) Now() time.Time        { return time.Unix(1000, 0) }
func (f *fakeOps) Asides(name string) []string {
	var out []string
	for n := range f.containers {
		if _, ok := parsePrevious(n, name); ok {
			out = append(out, n)
		}
	}
	return out
}

func container(name, project, image string, running bool) *docker.ContainerInfo {
	c := &docker.ContainerInfo{Name: name, Image: image, State: "stopped", Status: "exited",
		Labels: map[string]string{"ingot.project.name": project}}
	if running {
		c.State, c.Status = "running", "running"
	}
	return c
}

// creates returns a create func that puts c in place under its name.
func creates(f *fakeOps, c *docker.ContainerInfo) func() error {
	return func() error {
		f.calls = append(f.calls, "create "+c.Name)
		f.containers[c.Name] = c
		return nil
	}
}

func TestReplaceSwapsARunningContainer(t *testing.T) {
	f := newFakeOps(container("ingot_php_shop", "shop", "old", true))
	if err := replaceContainer(f, "ingot_php_shop", true, creates(f, container("ingot_php_shop", "shop", "new", true))); err != nil {
		t.Fatal(err)
	}
	c := f.containers["ingot_php_shop"]
	if c == nil || c.Image != "new" || c.State != "running" || len(f.containers) != 1 {
		t.Fatalf("want only the new container, running; got %+v", f.containers)
	}
	want := "stop ingot_php_shop,rename ingot_php_shop ingot_php_shop.previous-1000,stop ingot_php_shop.previous-1000,create ingot_php_shop,remove ingot_php_shop.previous-1000"
	if got := strings.Join(f.calls, ","); got != want {
		t.Errorf("calls:\n got %s\nwant %s", got, want)
	}
}

func TestReplaceLeavesAStoppedProjectStopped(t *testing.T) {
	f := newFakeOps(container("ingot_php_shop", "shop", "old", false))
	if err := replaceContainer(f, "ingot_php_shop", false, creates(f, container("ingot_php_shop", "shop", "new", true))); err != nil {
		t.Fatal(err)
	}
	if c := f.containers["ingot_php_shop"]; c.Image != "new" || c.State != "stopped" {
		t.Fatalf("want the new container, stopped; got %+v", c)
	}
	if f.calls[0] == "stop ingot_php_shop" {
		t.Error("stopped a container that wasn't running")
	}
}

func TestReplacePutsTheOldContainerBackWhenCreateFails(t *testing.T) {
	f := newFakeOps(container("ingot_php_shop", "shop", "old", true))
	err := replaceContainer(f, "ingot_php_shop", true, func() error { return errors.New("docker run failed") })
	if err == nil || !strings.Contains(err.Error(), "docker run failed") || !strings.Contains(err.Error(), "old container is back") {
		t.Fatalf("error = %v", err)
	}
	c := f.containers["ingot_php_shop"]
	if c == nil || c.Image != "old" || c.State != "running" || c.Labels["ingot.project.name"] != "shop" || len(f.containers) != 1 {
		t.Fatalf("want the old container back, running, with its labels; got %+v", f.containers)
	}
}

func TestReplacePutsTheOldContainerBackWhenTheNewOneExits(t *testing.T) {
	f := newFakeOps(container("ingot_php_shop", "shop", "old", false))
	f.log = "exec /app/gps-server: no such file or directory"
	broken := container("ingot_php_shop", "shop", "new", false)
	broken.ExitCode = 127
	err := replaceContainer(f, "ingot_php_shop", true, creates(f, broken))
	if err == nil || !strings.Contains(err.Error(), "exit code 127") || !strings.Contains(err.Error(), "no such file") {
		t.Fatalf("error = %v", err)
	}
	c := f.containers["ingot_php_shop"]
	if c == nil || c.Image != "old" || c.State != "stopped" {
		t.Fatalf("want the old container back, still stopped; got %+v", c)
	}
}

func TestReplaceTreatsARestartingContainerAsFailed(t *testing.T) {
	f := newFakeOps(container("ingot_php_shop", "shop", "old", true))
	looping := container("ingot_php_shop", "shop", "new", true)
	looping.RestartCount = 1
	if err := replaceContainer(f, "ingot_php_shop", true, creates(f, looping)); err == nil || !strings.Contains(err.Error(), "keeps restarting") {
		t.Fatalf("error = %v", err)
	}
	if c := f.containers["ingot_php_shop"]; c.Image != "old" {
		t.Fatalf("want the old container back; got %+v", c)
	}
}

func TestReplaceSaysHowToRestoreWhenPuttingBackFails(t *testing.T) {
	f := newFakeOps(container("ingot_php_shop", "shop", "old", true))
	f.failRename = "ingot_php_shop.previous-1000"
	err := replaceContainer(f, "ingot_php_shop", true, func() error { return errors.New("boom") })
	if err == nil || !strings.Contains(err.Error(), "docker rename ingot_php_shop.previous-1000 ingot_php_shop") {
		t.Fatalf("error = %v", err)
	}
	if f.containers["ingot_php_shop.previous-1000"] == nil {
		t.Fatal("the old container should still be kept aside")
	}
}

func TestReplaceRemovesALeftoverOnlyIfItsTheProjects(t *testing.T) {
	f := newFakeOps(container("ingot_php_shop", "shop", "old", true),
		container("ingot_php_shop.previous-500", "shop", "older", false),
		container("ingot_php_shop.previous-600", "other", "x", false),
		container("ingot_php_shop.previous-990", "shop", "another swap's", false))
	if err := replaceContainer(f, "ingot_php_shop", true, creates(f, container("ingot_php_shop", "shop", "new", true))); err != nil {
		t.Fatal(err)
	}
	if f.containers["ingot_php_shop"].Image != "new" || f.containers["ingot_php_shop.previous-500"] != nil {
		t.Fatalf("want the new container and shop's leftover gone; got %+v", f.containers)
	}
	if f.containers["ingot_php_shop.previous-600"] == nil {
		t.Fatal("removed a container labelled as another project's")
	}
	if f.containers["ingot_php_shop.previous-990"] == nil {
		t.Fatal("removed an aside young enough to be another swap's")
	}
}

func TestReplaceWithNoOldContainerRemovesAFailedNewOne(t *testing.T) {
	f := newFakeOps()
	if err := replaceContainer(f, "ingot_php_shop", true, creates(f, container("ingot_php_shop", "shop", "new", false))); err == nil {
		t.Fatal("want an error")
	}
	if len(f.containers) != 0 {
		t.Fatalf("left %+v", f.containers)
	}
}

func TestIsPreviousContainer(t *testing.T) {
	if !IsPreviousContainer("ingot_php_shop.previous-1765230000", "shop") {
		t.Error("shop's set-aside container not recognised")
	}
	for _, c := range []struct{ name, project string }{
		{"ingot_php_shop.previous-1765230000", "shop.previous-1765230000"}, // its own project
		{"ingot_php_shop.previous", "shop"},
		{"ingot_php_shop.previous-x", "shop"},
		{"ingot_php_shop", "shop"},
		{"ingot_php_shop.previous-1", ""},
	} {
		if IsPreviousContainer(c.name, c.project) {
			t.Errorf("%s labelled %q taken for a set-aside container", c.name, c.project)
		}
	}
}

func TestPreviousNameRecordsTheSwapStart(t *testing.T) {
	at := time.Unix(1765230000, 0)
	name := previousName("ingot_php_shop", at)
	if got, ok := parsePrevious(name, "ingot_php_shop"); !ok || !got.Equal(at) {
		t.Fatalf("parsePrevious(%q) = %v, %v", name, got, ok)
	}
	// "sho" is a prefix of "shop": shop's aside isn't sho's.
	if _, ok := parsePrevious(name, "ingot_php_sho"); ok {
		t.Fatal("another project's aside matched")
	}
}

// Whatever the waker does between the stop and the rename, the container
// set aside is a stopped one.
func TestReplaceSetsAsideAStoppedContainer(t *testing.T) {
	f := newFakeOps(container("ingot_php_shop", "shop", "old", true))
	var asideState string
	create := func() error {
		asideState = f.containers["ingot_php_shop.previous-1000"].State
		f.containers["ingot_php_shop"] = container("ingot_php_shop", "shop", "new", true)
		return nil
	}
	if err := replaceContainer(f, "ingot_php_shop", true, create); err != nil {
		t.Fatal(err)
	}
	if asideState != "stopped" {
		t.Fatalf("aside container was %q during the create", asideState)
	}
}

func TestRestoreThatOnlyFailsToStartDoesNotSayToRemoveTheContainer(t *testing.T) {
	f := newFakeOps(container("ingot_php_shop", "shop", "old", true))
	f.failStart = true
	err := replaceContainer(f, "ingot_php_shop", true, func() error { return errors.New("boom") })
	if err == nil || strings.Contains(err.Error(), "docker rm") || !strings.Contains(err.Error(), "docker start ingot_php_shop") {
		t.Fatalf("error = %v", err)
	}
	if c := f.containers["ingot_php_shop"]; c == nil || c.Image != "old" {
		t.Fatalf("old container not back under its name: %+v", f.containers)
	}
}
