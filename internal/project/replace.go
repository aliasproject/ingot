package project

import (
	"errors"
	"fmt"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aliasproject/ingot/internal/docker"
	"github.com/aliasproject/ingot/internal/idle"
	"github.com/aliasproject/ingot/internal/utils"
)

// previousSuffix names a project's old container while a new one replaces
// it, with the time the swap started: ingot_project_shop.previous-1765230000.
// The name is the swap's only record, so a swap needs no lock or file. A
// container found under such a name is only touched if its project label
// matches.
const previousSuffix = ".previous-"

// previousName is the name a container is moved to while it's replaced,
// in a swap started at at.
func previousName(container string, at time.Time) string {
	return container + previousSuffix + strconv.FormatInt(at.Unix(), 10)
}

// parsePrevious reports whether name is container set aside, and when
// that swap started.
func parsePrevious(name, container string) (time.Time, bool) {
	stamp, ok := strings.CutPrefix(name, container+previousSuffix)
	if !ok {
		return time.Time{}, false
	}
	secs, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(secs, 0), true
}

// IsPreviousContainer reports whether a container called name, labelled
// as project's, is that project's old container set aside while it's
// replaced. The label tells it from a project whose own name looks like
// one.
func IsPreviousContainer(name, project string) bool {
	if project == "" {
		return false
	}
	for _, c := range idle.ContainerNames(project) {
		if _, ok := parsePrevious(name, c); ok {
			return true
		}
	}
	return false
}

// previousAge is how long after its swap started a set-aside container is
// still taken to belong to a swap in progress, which takes seconds once
// the image is ready. Only an older one is put back by recoverPrevious.
const previousAge = time.Minute

// startCheck is how long a new container has to keep running before it
// replaces the old one. A container whose command fails at once (a missing
// binary, a bad mount) exits or restarts well within it.
var startCheck = 2 * time.Second

// containerOps is what replaceContainer needs from Docker, so the swap can
// be tested without it.
type containerOps interface {
	Inspect(name string) (*docker.ContainerInfo, error)
	Rename(from, to string) error
	Stop(name string) error
	Start(name string) error
	Remove(name string) error
	LogTail(name string) string
	Sleep(d time.Duration)
	Now() time.Time
	// Asides lists the containers set aside from name by earlier swaps,
	// whoever they belong to.
	Asides(name string) []string
}

type dockerOps struct{ c *docker.Client }

func (d dockerOps) Inspect(name string) (*docker.ContainerInfo, error) {
	return d.c.InspectContainer(name)
}
func (d dockerOps) Rename(from, to string) error { return d.c.RenameContainer(from, to) }
func (d dockerOps) Stop(name string) error       { return d.c.StopContainer(name, 10) }
func (d dockerOps) Start(name string) error      { return d.c.StartContainer(name) }
func (d dockerOps) Remove(name string) error     { return d.c.RemoveContainer(name, true) }
func (d dockerOps) LogTail(name string) string   { return d.c.LogTail(name, 15) }
func (d dockerOps) Sleep(t time.Duration)        { time.Sleep(t) }
func (d dockerOps) Now() time.Time               { return time.Now() }
func (d dockerOps) Asides(name string) []string  { return listAsides(d.c, name) }

// listAsides lists the containers named like ones set aside from container.
func listAsides(c *docker.Client, container string) []string {
	// Docker's name filter is a regular expression; the prefix check below
	// is the exact one.
	names, err := c.ListContainers("name=" + regexp.QuoteMeta(container+previousSuffix))
	if err != nil {
		return nil
	}
	var out []string
	for _, n := range names {
		if _, ok := parsePrevious(n, container); ok {
			out = append(out, n)
		}
	}
	return out
}

// replace swaps the project's container for a new one with the project's
// current settings. The image is pulled or built first, while the old
// container still runs. The old container is then set aside, not removed,
// until the new one has started; if the new one can't be created or
// doesn't keep running, it's removed and the old one is put back as it
// was, with its labels (the only record of the project's settings). With
// running false, the new container is left stopped.
func (m *Manager) replace(project *Project, running bool) error {
	if err := m.prepareBuild(project); err != nil {
		return err
	}
	image, err := m.resolveImage(project)
	if err != nil {
		return err
	}
	return replaceContainer(dockerOps{m.docker}, project.Container, running, func() error {
		return m.runContainer(project, image)
	})
}

// replaceContainer replaces the container called name with the one create
// makes under the same name. See replace.
func replaceContainer(ops containerOps, name string, running bool, create func() error) error {
	// A Ctrl-C between setting the old container aside and putting it back
	// would leave the project without its container, so the swap finishes
	// first. Ignored signals are inherited, so the docker commands it runs
	// finish too.
	signal.Ignore(os.Interrupt, syscall.SIGTERM)
	defer signal.Reset(os.Interrupt, syscall.SIGTERM)

	old, err := ops.Inspect(name)
	if err != nil && err != docker.ErrContainerNotFound {
		return err
	}
	if old == nil {
		// Nothing to keep: create it, and keep a failed one out of the way.
		if err := create(); err != nil {
			return err
		}
		if err := waitStarted(ops, name); err != nil {
			ops.Remove(name)
			return err
		}
		return stopIfWanted(ops, name, running)
	}

	aside := previousName(name, ops.Now())

	// Stopped before it's renamed, so a set-aside container is always a
	// stopped one. The idle waker may start it again before the rename, so
	// it's stopped again after.
	wasRunning := old.State == "running"
	if wasRunning {
		if err := ops.Stop(name); err != nil {
			return fmt.Errorf("failed to stop the old container: %w", err)
		}
	}
	if err := ops.Rename(name, aside); err != nil {
		err = fmt.Errorf("failed to set the old container aside: %w", err)
		if wasRunning {
			if startErr := ops.Start(name); startErr != nil {
				err = fmt.Errorf("%w. It's unchanged but stopped, and didn't start again (%v). Start it with: docker start %s", err, startErr, name)
			}
		}
		return err
	}
	if err := ops.Stop(aside); err != nil {
		restoreErr := restore(ops, name, aside, wasRunning)
		return withRestore(fmt.Errorf("failed to stop the old container: %w", err), restoreErr, name, aside)
	}

	failed := create()
	if failed == nil {
		failed = waitStarted(ops, name)
	}
	if failed != nil {
		ops.Remove(name)
		restoreErr := restore(ops, name, aside, wasRunning)
		return withRestore(failed, restoreErr, name, aside)
	}

	if err := ops.Remove(aside); err != nil {
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" The new container is running, but the old one couldn't be removed (%v). Remove it with: docker rm -f %s\n", err, aside)
	}
	// Containers earlier swaps left aside when they were killed outright:
	// the one in place is newer. Another project's aren't Ingot's to remove,
	// and nor is one younger than previousAge, which may be a swap running
	// in another terminal.
	project := old.Labels["ingot.project.name"]
	for _, leftover := range ops.Asides(name) {
		at, _ := parsePrevious(leftover, name)
		if ops.Now().Sub(at) < previousAge {
			continue
		}
		if info, err := ops.Inspect(leftover); err == nil && project != "" && info.Labels["ingot.project.name"] == project {
			ops.Remove(leftover)
		}
	}
	return stopIfWanted(ops, name, running)
}

// waitStarted returns an error, naming why and quoting the log, if the
// container stops or restarts within startCheck of being started.
func waitStarted(ops containerOps, name string) error {
	const step = 500 * time.Millisecond
	for waited := time.Duration(0); ; waited += step {
		info, err := ops.Inspect(name)
		if err != nil {
			return fmt.Errorf("the new container couldn't be checked: %w", err)
		}
		if problem := startProblem(info); problem != "" {
			msg := "the new container " + problem
			if log := strings.TrimSpace(ops.LogTail(name)); log != "" {
				msg += ". Its last log lines:\n" + indent(log)
			}
			return fmt.Errorf("%s", msg)
		}
		if waited >= startCheck {
			return nil
		}
		ops.Sleep(step)
	}
}

// startProblem says what's wrong with a container that should be running,
// or "" if nothing is.
func startProblem(info *docker.ContainerInfo) string {
	switch {
	case info.Status == "restarting" || info.RestartCount > 0:
		return fmt.Sprintf("keeps restarting (exit code %d)", info.ExitCode)
	case info.Status != "running":
		return fmt.Sprintf("stopped right after it started (exit code %d)", info.ExitCode)
	}
	return ""
}

// restore puts the old container back under its own name and, if it was
// running, starts it again.
func restore(ops containerOps, name, aside string, wasRunning bool) error {
	if err := ops.Rename(aside, name); err != nil {
		return err
	}
	if wasRunning {
		if err := ops.Start(name); err != nil {
			return errNotStarted{err}
		}
	}
	return nil
}

// errNotStarted is restore's error when the old container is back under
// its name but couldn't be started again.
type errNotStarted struct{ err error }

func (e errNotStarted) Error() string { return e.err.Error() }

// withRestore words the error from a failed swap: what failed, and whether
// the old container is back.
func withRestore(failed, restoreErr error, name, aside string) error {
	var notStarted errNotStarted
	if errors.As(restoreErr, &notStarted) {
		return fmt.Errorf("%w\nThe old container is back, with its settings, but didn't start again (%v). Start it with: docker start %s",
			failed, notStarted.err, name)
	}
	if restoreErr != nil {
		return fmt.Errorf("%w\nThe old container couldn't be put back (%v). It's kept as %s; to put it back, run:\n  docker rm -f %s && docker rename %s %s && docker start %s",
			failed, restoreErr, aside, name, aside, name, name)
	}
	return fmt.Errorf("%w\nThe old container is back as it was, with its settings", failed)
}

func stopIfWanted(ops containerOps, name string, running bool) error {
	if running {
		return nil
	}
	if err := ops.Stop(name); err != nil {
		return fmt.Errorf("failed to stop the new container: %w", err)
	}
	return nil
}

func indent(s string) string {
	return "    " + strings.ReplaceAll(s, "\n", "\n    ")
}

// recoverPrevious puts back a project's old container that a swap killed
// outright left aside, when the project has no other: otherwise the
// project would look new, and starting it would lose its settings. It
// reports whether it did. A set-aside container whose swap started less
// than previousAge ago may belong to a swap still running in another
// terminal, so it's left alone and reported as an error: putting it back
// mid-swap would make that swap's clean-up remove it.
func (m *Manager) recoverPrevious(name, container string) (bool, error) {
	var newest string
	var started time.Time
	for _, aside := range listAsides(m.docker, container) {
		info, err := m.docker.InspectContainer(aside)
		if err != nil || info.Labels["ingot.project.name"] != name {
			continue
		}
		if at, _ := parsePrevious(aside, container); newest == "" || at.After(started) {
			newest, started = aside, at
		}
	}
	if newest == "" {
		return false, nil
	}
	if time.Since(started) < previousAge {
		return false, fmt.Errorf("'%s' is being recreated by another ingot command. Try again in a minute. If none is running, its old container is kept as %s", name, newest)
	}
	if err := m.docker.RenameContainer(newest, container); err != nil {
		return false, fmt.Errorf("'%s' has no container, but its previous one is kept as %s and couldn't be put back: %w", name, newest, err)
	}
	fmt.Printf(utils.Colorize("[RECOVERED]", utils.ColorCyan)+" Put back the container for '%s', which an interrupted replace left aside\n", name)
	return true, nil
}

// removePrevious removes a project's set-aside containers, so a removed
// project can't be put back by recoverPrevious.
func (m *Manager) removePrevious(name, container string) {
	for _, aside := range listAsides(m.docker, container) {
		if info, err := m.docker.InspectContainer(aside); err == nil && info.Labels["ingot.project.name"] == name {
			if err := m.docker.RemoveContainer(aside, true); err != nil {
				fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Couldn't remove %s, the project's previous container: %v\n", aside, err)
			}
		}
	}
}
