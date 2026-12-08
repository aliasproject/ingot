package idle

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// shop is a project container that, if running, has been up for an hour.
func shop(running bool) Container {
	return Container{ID: "id-shop", Name: "ingot_project_shop", Project: "shop", Running: running,
		StartedAt: time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)}
}

// readyWhenRunning makes the fake server accept connections once its
// container is running, like the real one shortly after start.
func readyWhenRunning(f *fakeEngine) func(context.Context, string) bool {
	return func(_ context.Context, name string) bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		c := f.byID(name)
		return c != nil && c.Running
	}
}

func newWaker(f *fakeEngine) *Waker {
	return &Waker{Engine: f, Ready: readyWhenRunning(f), WakeTimeout: time.Second, Log: discard}
}

func wakeRequest(method, target, project string) *http.Request {
	r := httptest.NewRequest(method, target, nil)
	if project != "" {
		r.Header.Set(ProjectHeader, project)
	}
	return r
}

func TestWakeStartsContainerAndRedirectsToSameURL(t *testing.T) {
	f := newFakeEngine(shop(false))
	rw := httptest.NewRecorder()
	newWaker(f).ServeHTTP(rw, wakeRequest(http.MethodPost, "/cart/add?id=7", "shop"))

	if rw.Code != http.StatusTemporaryRedirect {
		t.Fatalf("status = %d, want 307 (keeps the POST)", rw.Code)
	}
	if loc := rw.Header().Get("Location"); loc != "/cart/add?id=7" {
		t.Fatalf("Location = %q, want the original path and query", loc)
	}
	if f.starts != 1 || !f.containers["ingot_project_shop"].Running {
		t.Fatal("container wasn't started")
	}
}

func TestRunningButUnreachableDoesNotRedirectLoop(t *testing.T) {
	// Caddy failed to reach a container that is up and listening (say the
	// app's own server crashed mid-request). Redirecting would loop forever.
	f := newFakeEngine(shop(true))
	rw := httptest.NewRecorder()
	newWaker(f).ServeHTTP(rw, wakeRequest(http.MethodGet, "/", "shop"))

	if rw.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rw.Code)
	}
	if f.starts != 0 {
		t.Fatal("started a container that was already running")
	}
}

func TestOnlyStartsContainersOfTheNamedProject(t *testing.T) {
	// ingot_project_shop exists but belongs to some other project label - never
	// start a container ingot didn't create for this project.
	other := shop(false)
	other.Project = "not-shop"
	cases := map[string]*fakeEngine{
		"missing container": newFakeEngine(),
		"label mismatch":    newFakeEngine(other),
	}
	for name, f := range cases {
		rw := httptest.NewRecorder()
		newWaker(f).ServeHTTP(rw, wakeRequest(http.MethodGet, "/", "shop"))
		if rw.Code != http.StatusNotFound || f.starts != 0 {
			t.Errorf("%s: status=%d starts=%d, want 404 and no start", name, rw.Code, f.starts)
		}
		if name == "label mismatch" && strings.Contains(rw.Body.String(), `data-command="ingot start"`) {
			t.Error("label mismatch: offers ingot start, which would act on the other project's container")
		}
	}
}

func TestRejectsMissingOrInvalidProjectHeader(t *testing.T) {
	for _, project := range []string{"", "../etc", "shop/../x", "-rm"} {
		f := newFakeEngine(shop(false))
		rw := httptest.NewRecorder()
		newWaker(f).ServeHTTP(rw, wakeRequest(http.MethodGet, "/", project))
		if rw.Code != http.StatusBadRequest || f.starts != 0 {
			t.Errorf("project %q: status=%d starts=%d, want 400 and no start", project, rw.Code, f.starts)
		}
	}
}

func TestConcurrentRequestsShareOneStart(t *testing.T) {
	f := newFakeEngine(shop(false))
	w := newWaker(f)
	var readyCalls atomic.Int32
	release := make(chan struct{})
	w.Ready = func(ctx context.Context, name string) bool {
		// Hold the first wake open until every request has arrived.
		if readyCalls.Add(1) == 1 {
			<-release
		}
		return readyWhenRunning(f)(ctx, name)
	}

	var wg sync.WaitGroup
	codes := make([]int, 5)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rw := httptest.NewRecorder()
			w.ServeHTTP(rw, wakeRequest(http.MethodGet, "/asset.css", "shop"))
			codes[i] = rw.Code
		}(i)
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()

	for i, code := range codes {
		if code != http.StatusTemporaryRedirect {
			t.Errorf("request %d: status %d", i, code)
		}
	}
	if f.starts != 1 {
		t.Fatalf("starts = %d, want 1 shared start", f.starts)
	}
}

func TestStartFailureAndTimeoutReturnAnErrorPage(t *testing.T) {
	f := newFakeEngine(shop(false))
	f.startErr = errors.New("port is already allocated")
	rw := httptest.NewRecorder()
	newWaker(f).ServeHTTP(rw, wakeRequest(http.MethodGet, "/", "shop"))
	if rw.Code != http.StatusGatewayTimeout {
		t.Fatalf("start failure: status = %d, want 504", rw.Code)
	}
	// A share's visitors see this page: the engine's error stays in the log,
	// and the page points at that log rather than the empty project log.
	if body := rw.Body.String(); strings.Contains(body, "port is already allocated") {
		t.Error("the page shows the engine's error")
	} else if !strings.Contains(body, `data-command="ingot logs idle"`) || strings.Contains(body, "cd path/to") {
		t.Error("a failed start doesn't point at ingot logs idle, from any folder")
	}

	f = newFakeEngine(shop(false))
	w := newWaker(f)
	w.WakeTimeout = 200 * time.Millisecond
	w.Ready = func(context.Context, string) bool { return false }
	rw = httptest.NewRecorder()
	w.ServeHTTP(rw, wakeRequest(http.MethodGet, "/", "shop"))
	if rw.Code != http.StatusGatewayTimeout {
		t.Fatalf("never ready: status = %d, want 504", rw.Code)
	}
	if body := rw.Body.String(); !strings.Contains(body, `data-command="ingot logs"`) || !strings.Contains(body, "cd path/to/shop") {
		t.Error("a project that never listened doesn't point at its own logs")
	}
}

func TestHealthz(t *testing.T) {
	rw := httptest.NewRecorder()
	newWaker(newFakeEngine()).ServeHTTP(rw, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rw.Code != http.StatusNoContent {
		t.Fatalf("status = %d", rw.Code)
	}
}

func TestRequestJustAfterAWakeIsRetriedNotFailed(t *testing.T) {
	// A page's asset request that Caddy failed while the container was down
	// reaches the waker after the page's own request already woke it.
	f := newFakeEngine(shop(false))
	w := newWaker(f)
	w.ServeHTTP(httptest.NewRecorder(), wakeRequest(http.MethodGet, "/", "shop"))

	rw := httptest.NewRecorder()
	w.ServeHTTP(rw, wakeRequest(http.MethodGet, "/app.css", "shop"))
	if rw.Code != http.StatusTemporaryRedirect {
		t.Fatalf("status = %d, want 307 so the browser retries", rw.Code)
	}
	if f.starts != 1 {
		t.Fatalf("starts = %d, want 1", f.starts)
	}
}

func TestRequestJustAfterAnotherStartIsRetried(t *testing.T) {
	// Started a moment ago by `ingot start` or `ingot exec`, not by the
	// waker: a request Caddy failed while it was down is still retried.
	c := shop(true)
	c.StartedAt = time.Now().Add(-2 * time.Second).UTC().Format(time.RFC3339Nano)
	f := newFakeEngine(c)
	rw := httptest.NewRecorder()
	newWaker(f).ServeHTTP(rw, wakeRequest(http.MethodGet, "/", "shop"))
	if rw.Code != http.StatusTemporaryRedirect {
		t.Fatalf("status = %d, want 307", rw.Code)
	}
}

func TestRedirectNeverLeavesTheSite(t *testing.T) {
	for target, want := range map[string]string{
		"//evil.com/login":   "/evil.com/login",
		"/\\evil.com":        "/%5Cevil.com", // Go escapes the backslash; browsers keep it on-site
		"///x?y=1":           "/x?y=1",
		"/":                  "/",
		"/cart?next=//b.com": "/cart?next=//b.com",
	} {
		f := newFakeEngine(shop(false))
		r := wakeRequest(http.MethodGet, "/", "shop")
		r.RequestURI = target
		r.URL.Path, r.URL.RawQuery = target, ""
		if i := strings.IndexByte(target, '?'); i >= 0 {
			r.URL.Path, r.URL.RawQuery = target[:i], target[i+1:]
		}
		rw := httptest.NewRecorder()
		newWaker(f).ServeHTTP(rw, r)
		if loc := rw.Header().Get("Location"); loc != want {
			t.Errorf("%q redirected to %q, want %q", target, loc, want)
		}
	}
}

func TestWakeDuringAStopStartsItOnceTheStopFinishes(t *testing.T) {
	// The watcher (or `ingot stop`) is stopping the container when the
	// request arrives: it still counts as running, so the first Start is a
	// no-op. Once it has exited, the waker must start it again rather than
	// wait for a port that will never open.
	c := shop(true)
	f := newFakeEngine(c)
	w := newWaker(f)
	w.WakeTimeout = 5 * time.Second
	var ready atomic.Bool
	w.Ready = func(context.Context, string) bool { return ready.Load() }
	go func() {
		time.Sleep(300 * time.Millisecond)
		f.mu.Lock()
		f.containers["ingot_project_shop"].Running = false // the stop completes
		f.mu.Unlock()
		for {
			f.mu.Lock()
			up := f.containers["ingot_project_shop"].Running
			f.mu.Unlock()
			if up {
				ready.Store(true)
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()

	rw := httptest.NewRecorder()
	w.ServeHTTP(rw, wakeRequest(http.MethodGet, "/", "shop"))
	if rw.Code != http.StatusTemporaryRedirect {
		t.Fatalf("status = %d, want 307 once restarted", rw.Code)
	}
	if f.starts < 2 {
		t.Fatalf("starts = %d, want a second start after the stop finished", f.starts)
	}
}

func TestPageShowsTheCommandAndEscapesValues(t *testing.T) {
	rw := httptest.NewRecorder()
	newWaker(newFakeEngine()).page(rw, pageData{Status: http.StatusNotFound, Title: "No project here", Project: "a<b", Command: "ingot start",
		Detail: "There's no container for a<b."})
	body := rw.Body.String()
	if rw.Code != http.StatusNotFound || rw.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("got %d %q", rw.Code, rw.Header().Get("Content-Type"))
	}
	for _, want := range []string{"<title>No project here</title>", "404</span>", "cd path/to/a&lt;b", `data-command="ingot start"`, "Copy ingot start"} {
		if !strings.Contains(body, want) {
			t.Errorf("page is missing %q", want)
		}
	}
	if strings.Contains(body, "a<b") {
		t.Error("project name isn't escaped")
	}

	// Without a command there's no code block or copy button.
	rw = httptest.NewRecorder()
	newWaker(newFakeEngine()).page(rw, pageData{Status: http.StatusBadRequest, Title: "Unknown project", Detail: "This request didn't name a project."})
	if strings.Contains(rw.Body.String(), `id="copy"`) {
		t.Error("page without a command shows a copy button")
	}
}

// The waker's page copies the proxy's "No project here" page's styles, and
// the two ship separately (the ingot-idle image and the vhosts volume), so
// this keeps them from drifting apart.
func TestPageStylesMatchTheProxys404Page(t *testing.T) {
	style := func(path string) string {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		start, end := strings.Index(s, "<style>"), strings.Index(s, "</style>")
		if start < 0 || end < start {
			t.Fatalf("%s has no <style> block", path)
		}
		// The waker's status badge shows any code, so it's named for that.
		return strings.ReplaceAll(s[start:end], ".code-404 {", ".status {")
	}
	if style("page.html") != style("../services/default_page.html") {
		t.Error("page.html's styles differ from internal/services/default_page.html's; keep the two in step")
	}
}

func TestStartThatRunsOutOfTimePointsAtTheIdleLog(t *testing.T) {
	// Docker's own start call hanging past the wake timeout: the container
	// may never have run, so its log is no help.
	f := newFakeEngine(shop(false))
	f.startErr = fmt.Errorf("POST /containers/x/start: %w", context.DeadlineExceeded)
	rw := httptest.NewRecorder()
	newWaker(f).ServeHTTP(rw, wakeRequest(http.MethodGet, "/", "shop"))
	if body := rw.Body.String(); !strings.Contains(body, `data-command="ingot logs idle"`) {
		t.Errorf("status %d: a start that ran out of time doesn't point at ingot logs idle", rw.Code)
	}
	if !strings.Contains(rw.Body.String(), "in time") {
		t.Error("a start that ran out of time is described as refused")
	}
	if !strings.Contains(rw.Body.String(), "if it still fails, the idle service") {
		t.Error("the sentence about the idle log isn't one sentence")
	}
}

func TestUnlabelledContainerIsNotSentToIngotLs(t *testing.T) {
	// ingot ls lists only labelled containers, so it can't show this one.
	other := shop(false)
	other.Project = ""
	f := newFakeEngine(other)
	rw := httptest.NewRecorder()
	newWaker(f).ServeHTTP(rw, wakeRequest(http.MethodGet, "/", "shop"))
	if body := rw.Body.String(); rw.Code != http.StatusNotFound || f.starts != 0 || strings.Contains(body, `id="copy"`) || !strings.Contains(body, "ingot_project_shop") {
		t.Errorf("status %d, starts %d: want a 404 naming ingot_project_shop with no command", rw.Code, f.starts)
	}
}

// readyAfter makes the fake server accept connections once ready is set,
// like a project that compiles before it listens.
func readyAfter(f *fakeEngine, ready *atomic.Bool) func(context.Context, string) bool {
	running := readyWhenRunning(f)
	return func(ctx context.Context, name string) bool {
		return ready.Load() && running(ctx, name)
	}
}

func TestSlowWakeAnswersWithAStartingPageThenRedirects(t *testing.T) {
	c := shop(false)
	c.Runtime = "laravel-rust"
	f := newFakeEngine(c)
	var ready atomic.Bool
	w := &Waker{Engine: f, Ready: readyAfter(f, &ready), WakeTimeout: time.Second,
		CompileTimeout: 10 * time.Second, HoldFor: 50 * time.Millisecond, Log: discard}

	rw := httptest.NewRecorder()
	w.ServeHTTP(rw, wakeRequest(http.MethodGet, "/dashboard", "shop"))
	if rw.Code != http.StatusServiceUnavailable || rw.Header().Get(StartingHeader) != "1" {
		t.Fatalf("status = %d, %s = %q; want 503 and the starting header", rw.Code, StartingHeader, rw.Header().Get(StartingHeader))
	}
	body := rw.Body.String()
	for _, want := range []string{"Starting shop", "compiles before it starts", "X-Ingot-Starting", "<noscript>"} {
		if !strings.Contains(body, want) {
			t.Errorf("starting page lacks %q", want)
		}
	}
	if f.startCount() != 1 {
		t.Fatalf("starts = %d, want 1 (the wake carries on after the page)", f.startCount())
	}

	// The page checks again while the build runs: the same wake, no new start.
	rw = httptest.NewRecorder()
	w.ServeHTTP(rw, wakeRequest(http.MethodGet, "/dashboard", "shop"))
	if rw.Code != http.StatusServiceUnavailable || f.startCount() != 1 {
		t.Fatalf("second check: status = %d, starts = %d; want 503 and still 1 start", rw.Code, f.startCount())
	}

	// Past WakeTimeout, a compiling project is still waking, not failed.
	time.Sleep(1100 * time.Millisecond)
	ready.Store(true)
	// The wake checks every 100ms; hold long enough for it to notice.
	w.HoldFor = 5 * time.Second
	rw = httptest.NewRecorder()
	w.ServeHTTP(rw, wakeRequest(http.MethodGet, "/dashboard", "shop"))
	if rw.Code != http.StatusTemporaryRedirect {
		t.Fatalf("once it listens: status = %d, want 307", rw.Code)
	}

	// A request Caddy failed just before the app listened arrives after
	// the wake finished. The container started an hour ago (shop), but it
	// only just woke, so it's retried rather than called unresponsive.
	rw = httptest.NewRecorder()
	w.ServeHTTP(rw, wakeRequest(http.MethodGet, "/dashboard", "shop"))
	if rw.Code != http.StatusTemporaryRedirect {
		t.Fatalf("just after the wake: status = %d, want 307", rw.Code)
	}
}

func TestOnlyCompilingProjectsGetTheCompileTimeout(t *testing.T) {
	for _, runtime := range []string{"", "app", "laravel-rust"} {
		c := &Container{Runtime: runtime}
		w := &Waker{WakeTimeout: time.Minute, CompileTimeout: 20 * time.Minute}
		want := time.Minute
		if runtime == "laravel-rust" {
			want = 20 * time.Minute
		}
		if got := w.wakeTimeout(c); got != want {
			t.Errorf("runtime %q: wakeTimeout = %s, want %s", runtime, got, want)
		}
	}
	// A compile timeout shorter than the wake timeout never shortens a wake.
	w := &Waker{WakeTimeout: time.Minute, CompileTimeout: time.Second}
	if got := w.wakeTimeout(&Container{Runtime: "laravel-rust"}); got != time.Minute {
		t.Errorf("short compile timeout: wakeTimeout = %s, want 1m", got)
	}
}

func TestQuickWakeStillRedirectsWithoutTheStartingPage(t *testing.T) {
	f := newFakeEngine(shop(false))
	w := newWaker(f)
	w.HoldFor = 5 * time.Second
	rw := httptest.NewRecorder()
	w.ServeHTTP(rw, wakeRequest(http.MethodGet, "/", "shop"))
	if rw.Code != http.StatusTemporaryRedirect {
		t.Fatalf("status = %d, want 307", rw.Code)
	}
}

// exitsAtOnce makes the fake server crash as soon as it starts, like
// `laravel dev` on a compile error: never ready, and the container stops.
func exitsAtOnce(f *fakeEngine) func(context.Context, string) bool {
	return func(_ context.Context, name string) bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.byID(name).Running = false
		return false
	}
}

func TestContainerThatExitsWhileStartingFailsFast(t *testing.T) {
	f := newFakeEngine(shop(false))
	w := newWaker(f)
	w.WakeTimeout = 10 * time.Second
	w.Ready = exitsAtOnce(f)
	begun := time.Now()
	rw := httptest.NewRecorder()
	w.ServeHTTP(rw, wakeRequest(http.MethodGet, "/", "shop"))
	if rw.Code != http.StatusGatewayTimeout || !strings.Contains(rw.Body.String(), "stopped while starting") {
		t.Fatalf("status = %d, want 504 saying it stopped while starting", rw.Code)
	}
	if took := time.Since(begun); took > 5*time.Second {
		t.Errorf("took %s: a crashed container was restarted until the timeout", took)
	}
	if n := f.startCount(); n != 2 {
		t.Errorf("starts = %d, want 2 (the start, then one retry in case a stop was finishing)", n)
	}
}

func TestReloadAfterAFailedWakeShowsTheFailure(t *testing.T) {
	f := newFakeEngine(shop(false))
	w := newWaker(f)
	w.WakeTimeout = 200 * time.Millisecond
	w.Ready = func(context.Context, string) bool { return false }
	w.ServeHTTP(httptest.NewRecorder(), wakeRequest(http.MethodGet, "/", "shop"))
	starts := f.startCount()

	// The Starting page reloads on the failure: the container is now
	// running but not listening, and Caddy sends the reload here again.
	rw := httptest.NewRecorder()
	w.ServeHTTP(rw, wakeRequest(http.MethodGet, "/", "shop"))
	if rw.Code != http.StatusGatewayTimeout || rw.Header().Get(StartingHeader) != "" {
		t.Fatalf("reload: status = %d, starting = %q; want the 504 failure page", rw.Code, rw.Header().Get(StartingHeader))
	}
	if n := f.startCount(); n != starts {
		t.Errorf("starts went from %d to %d: the reload started another wake", starts, n)
	}
}

func TestWakesAContainerNotYetRenamed(t *testing.T) {
	// Made before v2.6 and not yet renamed by `ingot global refresh`.
	c := shop(false)
	c.Name = LegacyContainerName("shop")
	f := newFakeEngine(c)
	rw := httptest.NewRecorder()
	newWaker(f).ServeHTTP(rw, wakeRequest(http.MethodGet, "/", "shop"))
	if rw.Code != http.StatusTemporaryRedirect || f.starts != 1 {
		t.Fatalf("status %d, starts %d: want the old-named container woken", rw.Code, f.starts)
	}
}
