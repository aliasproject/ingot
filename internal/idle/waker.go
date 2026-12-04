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
		w.page(rw, pageData{Status: http.StatusBadRequest, Title: "Unknown project",
			Detail: "This request didn't name a project."})
		return
	}

	ctx := r.Context()
	c, err := w.Engine.Inspect(ctx, "ingot_php_"+project)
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
			d.Detail = fmt.Sprintf("The container named ingot_php_%s wasn't created by Ingot, so Ingot won't start it. Rename or remove that container to use the name.", project)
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
		if err := w.wakeOnce(c); err != nil {
			w.Log.Printf("waking %s: %v", project, err)
			// As above, the engine's error stays in the log.
			// Only start's own wait for the server returns errNotReady. A
			// Docker call that runs out of time (context.DeadlineExceeded)
			// means the container may never have run, so it goes with the
			// refused starts below.
			if errors.Is(err, errNotReady) {
				// It started but never listened: the project's own log says why.
				w.page(rw, pageData{Status: http.StatusGatewayTimeout, Title: "Project didn't start", Project: project, Command: "ingot logs",
					Detail: fmt.Sprintf("%s %s. Check its logs from the project's folder:", project, errNotReady)})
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
			return
		}
	case !c.StartedWithin(recentStart, time.Now()):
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
