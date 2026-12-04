package idle

import (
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
	Ready       func(ctx context.Context, container string) bool
	WakeTimeout time.Duration
	Log         *log.Logger

	mu    sync.Mutex
	waits map[string]*wake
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

func (w *Waker) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" && r.Header.Get(ProjectHeader) == "" {
		rw.WriteHeader(http.StatusNoContent)
		return
	}

	project := r.Header.Get(ProjectHeader)
	if !validProject.MatchString(project) {
		page(rw, pageData{Status: http.StatusBadRequest, Title: "Unknown project",
			Detail: "This request didn't name a project."})
		return
	}

	ctx := r.Context()
	c, err := w.Engine.Inspect(ctx, "ingot_php_"+project)
	if errors.Is(err, ErrNotFound) || (err == nil && c.Project != project) {
		// Only ever start containers ingot created for this project.
		page(rw, pageData{Status: http.StatusNotFound, Title: "No project here", Project: project, Command: "ingot start",
			Detail: fmt.Sprintf("There's no container for %s. Start it from the project's folder:", project)})
		return
	}
	if err != nil {
		w.Log.Printf("inspecting %s: %v", project, err)
		page(rw, pageData{Status: http.StatusBadGateway, Title: "Couldn't check the project", Detail: err.Error()})
		return
	}

	switch {
	case w.inProgress(c.ID) != nil || !c.Running || !w.ready(ctx, c):
		if err := w.wakeOnce(c); err != nil {
			w.Log.Printf("waking %s: %v", project, err)
			page(rw, pageData{Status: http.StatusGatewayTimeout, Title: "Project didn't start", Project: project, Command: "ingot logs",
				Detail: fmt.Sprintf("%s: %v. Check its logs from the project's folder:", project, err)})
			return
		}
	case !c.StartedWithin(recentStart, time.Now()):
		// Caddy failed to reach a container that has been up and listening
		// for a while, so starting it again won't help - and redirecting
		// would loop.
		page(rw, pageData{Status: http.StatusBadGateway, Title: "Project isn't responding", Project: project, Command: "ingot logs",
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

func (w *Waker) wakeOnce(c *Container) error {
	w.mu.Lock()
	if w.waits == nil {
		w.waits = make(map[string]*wake)
	}
	if wk, ok := w.waits[c.ID]; ok {
		w.mu.Unlock()
		<-wk.done
		return wk.err
	}
	wk := &wake{done: make(chan struct{})}
	w.waits[c.ID] = wk
	w.mu.Unlock()

	// Detached from the request: if the browser gives up, the container
	// should still finish starting for the next attempt.
	ctx, cancel := context.WithTimeout(context.Background(), w.WakeTimeout)
	defer cancel()
	start := time.Now()
	wk.err = w.start(ctx, c)
	if wk.err == nil {
		w.Log.Printf("woke %s in %s", c.Project, time.Since(start).Round(time.Millisecond))
	}

	w.mu.Lock()
	delete(w.waits, c.ID)
	w.mu.Unlock()
	close(wk.done)
	return wk.err
}

func (w *Waker) start(ctx context.Context, c *Container) error {
	if err := w.Engine.Start(ctx, c.ID); err != nil {
		return err
	}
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
		// Start was a no-op. Once the stop finishes, start it for real.
		if i%10 == 0 {
			if cur, err := w.Engine.Inspect(ctx, c.ID); err == nil && !cur.Running {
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

var pageTemplate = template.Must(template.New("page").Parse(pageHTML))

// pageData fills in page.html. Command, when set, is shown with a cd into
// the project's folder (Project) and a button that copies it.
type pageData struct {
	Status  int
	Title   string
	Detail  string
	Project string
	Command string
}

func page(rw http.ResponseWriter, d pageData) {
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	rw.Header().Set("Cache-Control", "no-store")
	rw.WriteHeader(d.Status)
	if err := pageTemplate.Execute(rw, d); err != nil {
		// The status is already sent; the page is cut short, nothing more.
		fmt.Fprintf(rw, "\n<!-- %s -->", template.HTMLEscapeString(err.Error()))
	}
}
