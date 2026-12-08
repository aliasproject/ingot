package project

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"

	"github.com/aliasproject/ingot/internal/docker"
)

// pathLabel records the folder a project container was started from. A
// project's name is the folder's name unless `ingot start --name` chose
// another (a monorepo's server/ folder, say), so commands find their
// project by this label first and fall back to the folder name.
const pathLabel = "ingot.project.path"

// projectNameRe is what `ingot start --name` accepts: one DNS label, since
// the name becomes <name>.test and ingot_project_<name>.
var projectNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ValidateProjectName reports whether name can name a project.
func ValidateProjectName(name string) error {
	if !projectNameRe.MatchString(name) {
		return fmt.Errorf("invalid project name %q: use lowercase letters, digits and hyphens (up to 63, not starting or ending with a hyphen)", name)
	}
	return nil
}

// UseName makes this command's project, if the folder has none yet, the
// one called name rather than one named after the folder. Only `ingot
// start --name` sets it; later commands find the project by its path.
func (m *Manager) UseName(name string) error {
	if err := ValidateProjectName(name); err != nil {
		return err
	}
	m.requestedName = name
	return nil
}

// projectNameAt returns the name of the project started from dir: the name
// on a container whose path label is dir (or dir with symlinks resolved,
// for a project started through the other path), else the folder's name.
// labelled says it came from a container.
func (m *Manager) projectNameAt(dir string) (name string, labelled bool, err error) {
	paths := []string{dir}
	if real, err := filepath.EvalSymlinks(dir); err == nil && real != dir {
		paths = append(paths, real)
	}
	var names []string
	for _, p := range paths {
		containers, err := m.docker.ListContainers("label=" + pathLabel + "=" + p)
		if err != nil {
			return "", false, fmt.Errorf("failed to look for this folder's project: %w", err)
		}
		for _, c := range containers {
			if c == "" {
				continue
			}
			info, err := m.docker.InspectContainer(c)
			if errors.Is(err, docker.ErrContainerNotFound) {
				continue // removed since the listing
			}
			if err != nil {
				// Guessing the folder's name instead could start a second
				// project next to this one.
				return "", false, fmt.Errorf("failed to look for this folder's project: %w", err)
			}
			if n := info.Labels["ingot.project.name"]; n != "" {
				names = append(names, n)
			}
		}
	}
	name, labelled = pickProjectName(filepath.Base(dir), names)
	return name, labelled, nil
}

// pickProjectName chooses among the names of the containers started from a
// folder: the folder's own name if it's one of them (the usual case, and
// what older Ingot versions did), else the first. With none, it's the
// folder's name, not labelled.
func pickProjectName(folder string, labelled []string) (string, bool) {
	for _, n := range labelled {
		if n == folder {
			return n, true
		}
	}
	if len(labelled) > 0 {
		return labelled[0], true
	}
	return folder, false
}

// resolveProjectName applies `ingot start --name` (requested) to the name
// found for the folder. A folder that already has a project keeps it.
func resolveProjectName(found string, labelled bool, requested string) (string, error) {
	if requested == "" || requested == found {
		return found, nil
	}
	if labelled {
		return "", fmt.Errorf("this folder is already the project '%s'. Run 'ingot remove' first to start it as '%s'", found, requested)
	}
	return requested, nil
}

// otherFolder says whose project a container named for this folder's project
// is, when it isn't this folder's (cwd): the folder it was started from, or
// "" if it's fine to use. The same folder reached by another path (a
// symlink) is this folder. A container started from a folder that no longer
// exists is treated as this folder's, moved or renamed; one that can't be
// checked (an offline mount, say) is not. One with no path label predates
// the label; it's this folder's unless --name chose it (explicit), in which
// case it can't be told apart from another folder's.
func otherFolder(started, cwd string, explicit bool) string {
	switch {
	case started == cwd:
		return ""
	case started == "":
		if explicit {
			return "another folder (an older Ingot's)"
		}
		return ""
	}
	there, err := os.Stat(started)
	if errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	if err == nil {
		if here, err := os.Stat(cwd); err == nil && os.SameFile(there, here) {
			return ""
		}
	}
	return started
}
