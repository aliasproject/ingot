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
	want := "stop ingot_php_shop,rename ingot_php_shop ingot_php_shop.previous,stop ingot_php_shop.previous,create ingot_php_shop,remove ingot_php_shop.previous"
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
	f.failRename = "ingot_php_shop.previous"
	err := replaceContainer(f, "ingot_php_shop", true, func() error { return errors.New("boom") })
	if err == nil || !strings.Contains(err.Error(), "docker rename ingot_php_shop.previous ingot_php_shop") {
		t.Fatalf("error = %v", err)
	}
	if f.containers["ingot_php_shop.previous"] == nil {
		t.Fatal("the old container should still be kept aside")
	}
}

func TestReplaceRemovesALeftoverOnlyIfItsTheProjects(t *testing.T) {
	f := newFakeOps(container("ingot_php_shop", "shop", "old", true), container("ingot_php_shop.previous", "shop", "older", false))
	if err := replaceContainer(f, "ingot_php_shop", true, creates(f, container("ingot_php_shop", "shop", "new", true))); err != nil {
		t.Fatal(err)
	}
	if len(f.containers) != 1 || f.containers["ingot_php_shop"].Image != "new" {
		t.Fatalf("got %+v", f.containers)
	}

	f = newFakeOps(container("ingot_php_shop", "shop", "old", true), container("ingot_php_shop.previous", "other", "x", false))
	if err := replaceContainer(f, "ingot_php_shop", true, creates(f, container("ingot_php_shop", "shop", "new", true))); err == nil {
		t.Fatal("replaced over another project's container")
	}
	if f.containers["ingot_php_shop"].Image != "old" || f.containers["ingot_php_shop.previous"] == nil {
		t.Fatalf("touched containers: %+v", f.containers)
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
	if !IsPreviousContainer("ingot_php_shop.previous", "shop") {
		t.Error("shop's set-aside container not recognised")
	}
	// A project whose folder is called shop.previous is its own project.
	if IsPreviousContainer("ingot_php_shop.previous", "shop.previous") || IsPreviousContainer("ingot_php_shop", "shop") {
		t.Error("a project's own container taken for a set-aside one")
	}
}

func TestSwapOverOnlyForAnAsideStoppedAMinuteAgo(t *testing.T) {
	now := time.Now()
	cases := []struct {
		info docker.ContainerInfo
		want bool
	}{
		{docker.ContainerInfo{State: "stopped", FinishedAt: now.Add(-2 * time.Minute)}, true},
		{docker.ContainerInfo{State: "stopped", FinishedAt: now.Add(-5 * time.Second)}, false}, // a swap may be creating the new one
		{docker.ContainerInfo{State: "running"}, false},
		{docker.ContainerInfo{State: "stopped"}, false}, // no stop time
	}
	for i, c := range cases {
		if got := swapOver(&c.info, now); got != c.want {
			t.Errorf("case %d: swapOver = %v, want %v", i, got, c.want)
		}
	}
}

// Whatever the waker does between the stop and the rename, the container
// set aside is a stopped one.
func TestReplaceSetsAsideAStoppedContainer(t *testing.T) {
	f := newFakeOps(container("ingot_php_shop", "shop", "old", true))
	var asideState string
	create := func() error {
		asideState = f.containers["ingot_php_shop.previous"].State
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
