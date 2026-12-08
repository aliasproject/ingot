package idle

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

// ProjectHeader names the project a woken request is for. The vhost's
// ingot_wake snippet sets it (see services.baseCaddyfile), so the waker never
// has to guess the project from a Host that might be a share's public name.
const ProjectHeader = "X-Ingot-Project"

var validProject = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// Waker answers the requests Caddy couldn't deliver because the project's
// container is stopped: it starts the container, waits until it accepts
// connections, then redirects the browser to the same URL to try again.
type Waker struct {
	Engine Engine
	// Ready reports whether the project's server accepts connections yet.
	// Defaults to dialing the container on its port (PortLabel, else 80) on
	// the shared network.
	Ready func(ctx context.Context, container string) bool
	// WakeTimeout is how long a project gets to accept connections after
	// it's started.
	WakeTimeout time.Duration
	// CompileTimeout replaces WakeTimeout for projects that compile before
	// they listen (Compiles), when it's longer.
	CompileTimeout time.Duration
	// HoldFor is how long a request waits for its project to wake before
	// it's answered with a "Starting" page that reloads it once the project
	// is up. Zero holds it for the whole wake.
	HoldFor time.Duration
	Log     *log.Logger

	mu    sync.Mutex
	waits map[string]*wake
	// woke records when each container's last wake finished: a project
	// that compiled for minutes started long ago but only just listened.
	woke map[string]time.Time
	// failed records each container's last failed wake, so the reload
	// after it shows the failure instead of starting another wake.
	failed map[string]failure
}

type failure struct {
	at  time.Time
	err error
}

// recentStart is how long after a container starts a failed request is still
// assumed to be one Caddy sent while it was down, rather than a running
// project failing. Requests for a page's assets arrive in a burst, and the
// later ones can reach the waker after the first one already woke it; a
// visit right after `ingot start` or `ingot exec` started it is the same.
const recentStart = 15 * time.Second

// wake is one start in progress. Concurrent requests for the same project
// (a page and its assets) share it instead of each starting the container.
type wake struct {
	done chan struct{}
	err  error
}

var errNotReady = errors.New("didn't accept connections in time")

// errExited is a wake whose container stopped again after it was started:
// the server failed (a compile error, say), and starting it again won't help.
var errExited = errors.New("stopped while starting")

// StartingHeader marks the "Starting" page, so the page's script can tell it
// from the app's own response when it checks again.
const StartingHeader = "X-Ingot-Starting"

// Compiles reports whether a project builds itself before its server
// listens, so a wake can take minutes rather than seconds. A Laravel for
// Rust dev container runs `laravel dev`, which compiles first (the runtime
// is project.RuntimeLaravelRust; this package can't import project).
func (c *Container) Compiles() bool {
	return c.Runtime == "laravel-rust"
}

// wakeTimeout is how long c gets to accept connections after it's started.
func (w *Waker) wakeTimeout(c *Container) time.Duration {
	if c.Compiles() && w.CompileTimeout > w.WakeTimeout {
		return w.CompileTimeout
	}
	return w.WakeTimeout
}

func (w *Waker) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" && r.Header.Get(ProjectHeader) == "" {
		rw.WriteHeader(http.StatusNoContent)
		return
	}

	project := r.Header.Get(ProjectHeader)
	if !validProject.MatchString(project) {
		w.page(rw, pageData{Status: http.StatusBadRequest, Title: "Unknown project",
			Detail: "This request didn't name a project."})
		return
	}

	ctx := r.Context()
	var c *Container
	var err error
	for _, name := range ContainerNames(project) {
		if c, err = w.Engine.Inspect(ctx, name); !errors.Is(err, ErrNotFound) {
			break
		}
	}
	if errors.Is(err, ErrNotFound) {
		w.page(rw, pageData{Status: http.StatusNotFound, Title: "No project here", Project: project, Command: "ingot start",
			Detail: fmt.Sprintf("There's no container for %s. Start it from the project's folder:", project)})
		return
	}
	if err == nil && c.Project != project {
		// Only ever start containers ingot created for this project. Running
		// ingot start would act on the other project's container, so there's
		// no command to offer.
		d := pageData{Status: http.StatusNotFound, Title: "No project here", Command: "ingot ls",
			Detail: fmt.Sprintf("The container named for %s belongs to another project, so Ingot won't start it. See which projects Ingot knows:", project)}
		if c.Project == "" {
			// ingot ls lists only labelled containers, so it wouldn't show this one.
			d.Command = ""
			d.Detail = fmt.Sprintf("The container named %s wasn't created by Ingot, so Ingot won't start it. Rename or remove that container to use the name.", c.Name)
		}
		w.page(rw, d)
		return
	}
	if err != nil {
		// Engine errors carry API paths and container IDs, and a share's
		// visitors see this page: the details go to the log only.
		w.Log.Printf("inspecting %s: %v", project, err)
		w.page(rw, pageData{Status: http.StatusBadGateway, Title: "Couldn't check the project", Command: "ingot logs idle",
			Detail: "Ingot couldn't ask Docker about this project. The idle service's log says why:"})
		return
	}

	switch {
	case w.inProgress(c.ID) != nil || !c.Running || !w.ready(ctx, c):
		if err := w.failedWithin(c.ID, recentStart); err != nil {
			// The Starting page reloads once its check gets anything else,
			// such as this failure: show it rather than start again. A
			// project restarted by hand in this window shows the failure
			// until the record expires; the next reload then wakes it.
			w.wakeFailed(rw, project, err)
			return
		}
		wk := w.wakeFor(c)
		var hold <-chan time.Time
		if w.HoldFor > 0 {
			t := time.NewTimer(w.HoldFor)
			defer t.Stop()
			hold = t.C
		}
		select {
		case <-wk.done:
		case <-hold:
			// Still starting (compiling, say): answer now rather than
			// hold the browser for minutes. The wake carries on.
			w.starting(rw, c)
			return
		case <-ctx.Done():
			return
		}
		if err := wk.err; err != nil {
			w.Log.Printf("waking %s: %v", project, err)
			w.wakeFailed(rw, project, err)
			return
		}
	case !c.StartedWithin(recentStart, time.Now()) && !w.wokeWithin(c.ID, recentStart):
		// Caddy failed to reach a container that has been up and listening
		// for a while, so starting it again won't help - and redirecting
		// would loop.
		w.page(rw, pageData{Status: http.StatusBadGateway, Title: "Project isn't responding", Project: project, Command: "ingot logs",
			Detail: fmt.Sprintf("%s is running but the request to it failed. Check its logs from the project's folder:", project)})
		return
	}
	// Otherwise it's up because a wake just finished: retry as well.

	// 307 keeps the method and body, so a form POST that woke the project
	// is resubmitted rather than turned into a GET. The relative Location
	// keeps whatever scheme and host the browser used.
	rw.Header().Set("Cache-Control", "no-store")
	rw.Header().Set("Location", sameOriginPath(r.URL.RequestURI()))
	rw.WriteHeader(http.StatusTemporaryRedirect)
}

// sameOriginPath makes a request URI safe to redirect to. A path starting
// "//" (or "/\", which browsers treat the same) would be read as a
// protocol-relative URL, turning https://<share>//evil.com into a redirect
// to evil.com.
func sameOriginPath(uri string) string {
	return "/" + strings.TrimLeft(uri, "/\\")
}

func (w *Waker) inProgress(id string) *wake {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.waits[id]
}

// wakeFor returns c's wake in progress, starting one if there's none. The
// wake runs detached from any request: if the browser gives up, the
// container still finishes starting for the next attempt.
func (w *Waker) wakeFor(c *Container) *wake {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.waits == nil {
		w.waits = make(map[string]*wake)
	}
	if wk, ok := w.waits[c.ID]; ok {
		return wk
	}
	wk := &wake{done: make(chan struct{})}
	w.waits[c.ID] = wk

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), w.wakeTimeout(c))
		defer cancel()
		start := time.Now()
		wk.err = w.start(ctx, c)
		if wk.err == nil {
			w.Log.Printf("woke %s in %s", c.Project, time.Since(start).Round(time.Millisecond))
		}

		w.mu.Lock()
		delete(w.waits, c.ID)
		w.forgetOld(time.Now())
		if wk.err == nil {
			w.woke[c.ID] = time.Now()
			delete(w.failed, c.ID)
		} else {
			w.failed[c.ID] = failure{at: time.Now(), err: wk.err}
		}
		w.mu.Unlock()
		close(wk.done)
	}()
	return wk
}

// forgetOld drops woke and failed entries older than recentStart, which
// nothing reads again. Called with w.mu held.
func (w *Waker) forgetOld(now time.Time) {
	if w.woke == nil {
		w.woke = make(map[string]time.Time)
		w.failed = make(map[string]failure)
	}
	for id, at := range w.woke {
		if now.Sub(at) >= recentStart {
			delete(w.woke, id)
		}
	}
	for id, f := range w.failed {
		if now.Sub(f.at) >= recentStart {
			delete(w.failed, id)
		}
	}
}

// wokeWithin reports whether a wake of container id finished less than d ago.
func (w *Waker) wokeWithin(id string, d time.Duration) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	at, ok := w.woke[id]
	return ok && time.Since(at) < d
}

// failedWithin returns the error of a wake of container id that failed less
// than d ago, or nil.
func (w *Waker) failedWithin(id string, d time.Duration) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if f, ok := w.failed[id]; ok && time.Since(f.at) < d {
		return f.err
	}
	return nil
}

// wakeFailed answers a request whose project's wake failed with err.
func (w *Waker) wakeFailed(rw http.ResponseWriter, project string, err error) {
	// The engine's error stays in the log: it carries API paths and
	// container IDs, and a share's visitors see this page. Only start's own
	// checks return errNotReady and errExited. A Docker call that runs out
	// of time (context.DeadlineExceeded) means the container may never have
	// run, so it goes with the refused starts below.
	if errors.Is(err, errNotReady) || errors.Is(err, errExited) {
		// It started but never listened: the project's own log says why.
		reason := errNotReady
		if errors.Is(err, errExited) {
			reason = errExited
		}
		w.page(rw, pageData{Status: http.StatusGatewayTimeout, Title: "Project didn't start", Project: project, Command: "ingot logs",
			Detail: fmt.Sprintf("%s %s. Check its logs from the project's folder:", project, reason)})
	} else {
		// Docker refused to start it, or didn't answer in time, so the
		// container may have no log of it: the reason is in this
		// service's log, from any folder.
		detail := fmt.Sprintf("Docker couldn't start %s. The idle service's log says why:", project)
		if errors.Is(err, context.DeadlineExceeded) {
			detail = fmt.Sprintf("Docker didn't start %s in time. Reload in a moment, or if it still fails, the idle service's log says why:", project)
		}
		w.page(rw, pageData{Status: http.StatusGatewayTimeout, Title: "Project didn't start", Command: "ingot logs idle",
			Detail: detail})
	}
}

// starting answers a request whose project is still waking with a page
// that says so and reloads itself once the project answers.
func (w *Waker) starting(rw http.ResponseWriter, c *Container) {
	detail := fmt.Sprintf("%s is starting. This page reloads when it's ready.", c.Project)
	if c.Compiles() {
		detail = fmt.Sprintf("%s compiles before it starts, which can take a few minutes after a pull or a dependency change. This page reloads when it's ready. To follow the build, run this in the project's folder:", c.Project)
	}
	rw.Header().Set(StartingHeader, "1")
	rw.Header().Set("Retry-After", "2")
	w.page(rw, pageData{Status: http.StatusServiceUnavailable, Title: "Starting " + c.Project, Project: c.Project,
		Command: "ingot logs", Detail: detail, Starting: true})
}

func (w *Waker) start(ctx context.Context, c *Container) error {
	if err := w.Engine.Start(ctx, c.ID); err != nil {
		return err
	}
	restarted := false
	for i := 1; ; i++ {
		if w.ready(ctx, c) {
			return nil
		}
		select {
		case <-ctx.Done():
			return errNotReady
		case <-time.After(100 * time.Millisecond):
		}
		// A container that was being stopped when the request came in
		// (by the watcher, or `ingot stop`) still counted as running, so
		// Start was a no-op. Once the stop finishes, start it for real -
		// once: a container that stops again has exited on its own. A
		// server that crashes after a long compile is also started once
		// more (a warm rebuild); telling the two apart needs the
		// container's FinishedAt, which Container doesn't carry.
		if i%10 == 0 {
			if cur, err := w.Engine.Inspect(ctx, c.ID); err == nil && !cur.Running {
				if restarted {
					return errExited
				}
				restarted = true
				if err := w.Engine.Start(ctx, c.ID); err != nil {
					return err
				}
			}
		}
	}
}

func (w *Waker) ready(ctx context.Context, c *Container) bool {
	if w.Ready != nil {
		return w.Ready(ctx, c.Name)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", ReadyAddress(c))
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// ReadyAddress is where the waker checks that a project's server accepts
// connections: its container on its port, on the shared network.
func ReadyAddress(c *Container) string {
	port := c.Port
	if port == "" {
		port = "80"
	}
	return net.JoinHostPort(c.Name, port)
}

// pageHTML is the waker's error page, in the look of the proxy's "No project
// here" page. Embedded because the image is scratch: there's no file to read.
//
//go:embed page.html
var pageHTML string

// Parsed on first use: the CLI imports this package (ReadyAddress) but never
// serves a page, so it shouldn't parse the template at every start.
var pageTemplate = sync.OnceValue(func() *template.Template {
	return template.Must(template.New("page").Parse(pageHTML))
})

// pageData fills in page.html. Command, when set, is shown with a button
// that copies it, after a cd into the project's folder when Project is set.
type pageData struct {
	Status  int
	Title   string
	Detail  string
	Project string
	Command string
	// Starting makes the page check the same URL every few seconds and
	// reload once the project answers (see starting).
	Starting bool
}

func (w *Waker) page(rw http.ResponseWriter, d pageData) {
	// Rendered in full first, so a template error never sends half a page.
	var buf bytes.Buffer
	if err := pageTemplate().Execute(&buf, d); err != nil {
		w.Log.Printf("rendering the %d page: %v", d.Status, err)
		rw.Header().Set("Content-Type", "text/plain; charset=utf-8")
		rw.Header().Set("Cache-Control", "no-store")
		rw.WriteHeader(d.Status)
		fmt.Fprintf(rw, "%s\n\n%s\n", d.Title, d.Detail)
		return
	}
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	rw.Header().Set("Cache-Control", "no-store")
	rw.WriteHeader(d.Status)
	rw.Write(buf.Bytes())
}
