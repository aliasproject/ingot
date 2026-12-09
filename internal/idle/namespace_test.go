package idle

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aliasproject/ingot/internal/config"
)

// fakeDockerAPI serves /containers/json on a temporary socket (never the
// real /var/run/docker.sock) with a real setup's and a test run's projects
// side by side. Like an engine that predates the namespace label, it
// ignores the label filter, so only the name check keeps them apart.
func fakeDockerAPI(t *testing.T) (socket string, filters func() []string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "ingot-idle-api")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket = filepath.Join(dir, "docker.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var seen []string
	containers := []map[string]any{
		{"Id": "real1", "Names": []string{"/ingot_project_blog"}, "State": "running", "Labels": map[string]string{ProjectLabel: "blog"}},
		{"Id": "real2", "Names": []string{"/ingot_php_shop"}, "State": "running", "Labels": map[string]string{ProjectLabel: "shop"}},
		{"Id": "e2e1", "Names": []string{"/ingot-e2e_project_blog"}, "State": "running", "Labels": map[string]string{ProjectLabel: "blog", config.NamespaceLabel: "e2e"}},
		{"Id": "other", "Names": []string{"/ingot-e2e-b_project_blog"}, "State": "running", "Labels": map[string]string{ProjectLabel: "blog", config.NamespaceLabel: "e2e-b"}},
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/containers/json" {
			http.Error(w, "unexpected call "+r.Method+" "+r.URL.Path, http.StatusTeapot)
			return
		}
		mu.Lock()
		seen = append(seen, r.URL.Query().Get("filters"))
		mu.Unlock()
		json.NewEncoder(w).Encode(containers)
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return socket, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

func listedIDs(t *testing.T, e *SocketEngine) []string {
	t.Helper()
	list, err := e.ListProjects(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, c := range list {
		ids = append(ids, c.ID)
	}
	sort.Strings(ids)
	return ids
}

// The waker stops what ListProjects returns, so a namespaced waker must
// never list the real setup's projects, nor the real waker a test run's.
func TestListProjectsKeepsToTheNamespace(t *testing.T) {
	socket, filters := fakeDockerAPI(t)
	engine := NewSocketEngine(socket)

	t.Setenv(config.NamespaceEnv, "e2e")
	if got := listedIDs(t, engine); !reflect.DeepEqual(got, []string{"e2e1"}) {
		t.Errorf("namespace e2e listed %v, want [e2e1]", got)
	}
	if f := filters(); len(f) != 1 || !strings.Contains(f[0], config.NamespaceLabel+"=e2e") {
		t.Errorf("namespaced list didn't ask Docker for the namespace label: %v", f)
	}

	t.Setenv(config.NamespaceEnv, "")
	if got := listedIDs(t, engine); !reflect.DeepEqual(got, []string{"real1", "real2"}) {
		t.Errorf("no namespace listed %v, want [real1 real2]", got)
	}
}

func TestContainerNamesCarryTheNamespace(t *testing.T) {
	t.Setenv(config.NamespaceEnv, "e2e")
	if got := ContainerNames("blog"); !reflect.DeepEqual(got, []string{"ingot-e2e_project_blog", "ingot-e2e_php_blog"}) {
		t.Errorf("ContainerNames = %v", got)
	}
	t.Setenv(config.NamespaceEnv, "")
	if got := ContainerNames("blog"); !reflect.DeepEqual(got, []string{"ingot_project_blog", "ingot_php_blog"}) {
		t.Errorf("ContainerNames = %v", got)
	}
}

// listedBy lists projects through a SocketEngine (on the fake API) and
// does everything else on a fakeEngine, so the watcher's stops can be seen.
type listedBy struct {
	*fakeEngine
	list *SocketEngine
}

func (l listedBy) ListProjects(ctx context.Context) ([]Container, error) {
	return l.list.ListProjects(ctx)
}

// A namespaced watcher stops only its own idle projects: the real setup's,
// idle just as long on the same engine, are never stopped.
func TestNamespacedWatcherStopsOnlyItsOwnProjects(t *testing.T) {
	socket, _ := fakeDockerAPI(t)
	for ns, want := range map[string]string{"e2e": "e2e1", "": "real1,real2"} {
		t.Setenv(config.NamespaceEnv, ns)
		f := newFakeEngine(
			Container{ID: "real1", Name: "ingot_project_blog", Project: "real1", Running: true, StartedAt: "run1"},
			Container{ID: "real2", Name: "ingot_php_shop", Project: "real2", Running: true, StartedAt: "run1"},
			Container{ID: "e2e1", Name: "ingot-e2e_project_blog", Project: "e2e1", Running: true, StartedAt: "run1"},
			Container{ID: "other", Name: "ingot-e2e-b_project_blog", Project: "other", Running: true, StartedAt: "run1"},
		)
		for _, id := range []string{"real1", "real2", "e2e1", "other"} {
			f.samples[id] = quietSamples(10)
		}
		w := &Watcher{Engine: listedBy{f, NewSocketEngine(socket)}, Tracker: NewTracker(DefaultThresholds), Timeout: time.Minute, Log: discard}
		ticks(w, 6)
		sort.Strings(f.stops)
		if got := strings.Join(f.stops, ","); got != want {
			t.Errorf("namespace %q: stopped %q, want %q", ns, got, want)
		}
	}
}
