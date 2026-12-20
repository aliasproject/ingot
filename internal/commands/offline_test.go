package commands

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aliasproject/ingot/internal/config"
)

// Commands whose real run needs the internet or changes this machine, run
// against a fake GitHub or the fake docker. The end-to-end test (e2e) runs
// the rest.

// captureStdout returns what f prints.
func captureStdout(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	done := make(chan string)
	go func() {
		out, _ := io.ReadAll(r)
		done <- string(out)
	}()
	func() {
		defer func() { os.Stdout = stdout; w.Close() }()
		f()
	}()
	return <-done
}

type fakeGitHub struct {
	t       *testing.T
	version string
}

func (f fakeGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != "api.github.com" || !strings.HasSuffix(r.URL.Path, "/releases/latest") {
		f.t.Errorf("unexpected request: %s", r.URL)
	}
	body := fmt.Sprintf(`{"tag_name": "v%s", "body": "Fixes"}`, f.version)
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewBufferString(body)), Request: r}, nil
}

// latestRelease makes version the newest release the updater finds.
func latestRelease(t *testing.T, version string) {
	t.Helper()
	// Set, so the updater doesn't ask the gh CLI for its token.
	t.Setenv("GITHUB_TOKEN", "not-a-token")
	saved := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = saved })
	http.DefaultTransport = fakeGitHub{t, version}
}

func TestCheckUpdate(t *testing.T) {
	h, _, _ := closedStdin(t)
	for version, want := range map[string]string{
		config.Version: "You are running the latest version",
		"999.0.0":      "New version available: v999.0.0",
	} {
		latestRelease(t, version)
		var err error
		out := captureStdout(t, func() { err = run(h, "check-update") })
		if err != nil || !strings.Contains(out, want) {
			t.Errorf("check-update with v%s released: err = %v, output %q; want %q", version, err, out, want)
		}
	}
}

// With nothing newer, update installs nothing and leaves the services alone.
func TestUpdateWhenLatest(t *testing.T) {
	h, fake, _ := closedStdin(t)
	latestRelease(t, config.Version)
	var err error
	out := captureStdout(t, func() { err = run(h, "update") })
	if err != nil || !strings.Contains(out, "Already running the latest version") {
		t.Errorf("update: err = %v, output %q", err, out)
	}
	if calls := fake.Calls(); len(calls) != 0 {
		t.Errorf("update with nothing to install ran docker: %v", calls)
	}
}

// A real share puts the project on the internet, so this one's cloudflared
// is the fake docker's.
func TestShareQuickTunnel(t *testing.T) {
	h, fake, dir := closedStdin(t, "index.php")
	name := filepath.Base(dir)
	project, tunnel := config.Name("project_"+name), config.Name("share_"+name)
	fake.SetContainers(project, config.ProxyContainer())
	fake.SetRunning(project, config.ProxyContainer())
	fake.SetLogs(tunnel, "INF |  https://quick-brown-fox.trycloudflare.com  |")

	var err error
	out := captureStdout(t, func() { err = run(h, "share") })
	if err != nil || !strings.Contains(out, "https://quick-brown-fox.trycloudflare.com") {
		t.Fatalf("share: err = %v, output %q", err, out)
	}
	started := slices.ContainsFunc(fake.Calls(), func(call []string) bool {
		return call[0] == "run" && slices.Contains(call, tunnel) && slices.Contains(call, "http://"+config.ProxyContainer()+":80")
	})
	if !started {
		t.Errorf("no tunnel to the proxy was started: %v", fake.Calls())
	}
}
