package project

import (
	"fmt"
	"path"
	"strings"
)

// How a project's folder reaches its container, for one that ChoosesMount
// (an app, or a Laravel for Rust app on its own image), stored in the
// ingot.project.mount label:
//   - MountNone: no bind mount at all. The container runs exactly what its
//     image built (a compiled binary, installed node_modules), so code
//     changes need `ingot rebuild`.
//   - MountWorkdir: the folder is bind-mounted at the image's WORKDIR, where
//     a dev server (air, nodemon, cargo watch) runs and reloads on edits.
//   - an absolute path: the folder is bind-mounted there.
//
// A missing label means DefaultMountPath, which is what PHP, the Laravel for
// Rust dev image and every project created before this setting existed use.
const (
	MountNone        = "none"
	MountWorkdir     = "workdir"
	DefaultMountPath = "/app"
	mountLabel       = "ingot.project.mount"
)

// NormalizeMount returns a mount setting in the form it's stored and
// compared in: an absolute path cleaned, so /src/ and /src are the same.
func NormalizeMount(setting string) string {
	if strings.HasPrefix(setting, "/") {
		return path.Clean(setting)
	}
	return setting
}

// ValidateMount reports whether setting is a mount setting `ingot mount`
// accepts, and why not if it isn't.
func ValidateMount(setting string) error {
	switch {
	case setting == MountNone || setting == MountWorkdir:
		return nil
	case !strings.HasPrefix(setting, "/"):
		return fmt.Errorf("'%s' isn't a mount setting: use none, workdir or an absolute path such as /src", setting)
	case path.Clean(setting) == "/":
		return fmt.Errorf("the project can't be mounted over the container's whole filesystem")
	case strings.ContainsAny(setting, ":,"):
		return fmt.Errorf("a mount path can't contain ':' or ','")
	}
	return nil
}

// ChoosesMount reports whether the project chooses how its folder reaches
// the container: an app, or a Laravel for Rust app on its own image (its
// Dockerfile is usually a release build whose binary sits in the WORKDIR,
// which a mount at /app would hide). PHP and the Laravel for Rust dev image
// always expect the project at DefaultMountPath.
func (p *Project) ChoosesMount() bool {
	return ChoosesMount(p.Runtime, p.ImageType)
}

// ChoosesMount is Project.ChoosesMount for a runtime and image type, for
// deciding whether to ask before the project has them.
func ChoosesMount(runtime, imageType string) bool {
	return runtime == RuntimeApp || (runtime == RuntimeLaravelRust && imageType == "custom")
}

// MountSetting is the project's mount setting as stored: only a project
// that chooses one has it, so the others always get DefaultMountPath.
func (p *Project) MountSetting() string {
	if p.ChoosesMount() && p.Mount != "" {
		return p.Mount
	}
	return DefaultMountPath
}

// mountLabelValue is what createContainer stores in the mount label: empty
// for a project that doesn't choose one, so it keeps reading as
// DefaultMountPath (including a Laravel for Rust app moved back to the dev
// image).
func mountLabelValue(p *Project) string {
	if !p.ChoosesMount() {
		return ""
	}
	return p.Mount
}

// mountTarget is where the project folder is bind-mounted in a container
// running an image whose WORKDIR is workdir, or "" for no mount.
func mountTarget(setting, workdir string) string {
	switch setting {
	case MountNone:
		return ""
	case MountWorkdir:
		if workdir == "" || path.Clean(workdir) == "/" {
			return DefaultMountPath
		}
		return path.Clean(workdir)
	default:
		return path.Clean(setting)
	}
}

// runsAsHostUser reports whether the project's container, and `ingot exec`
// and `ingot shell` in it, run as the host user: whenever the project
// folder is mounted, so files written there stay the user's. An app run
// with nothing mounted uses its image's own user instead.
func (p *Project) runsAsHostUser() bool {
	return p.MountSetting() != MountNone
}

// execUser is the user `ingot exec` and `ingot shell` run as by default.
func (p *Project) execUser() string {
	if !p.runsAsHostUser() {
		return ""
	}
	return hostUser()
}

// DescribeMount says in words where the project folder ends up.
func (p *Project) DescribeMount() string {
	switch s := p.MountSetting(); s {
	case MountNone:
		return "not mounted: runs what the image built ('ingot rebuild' after changes)"
	case MountWorkdir:
		return "mounted at the image's working directory"
	default:
		return "mounted at " + s
	}
}

// imageWorkdir returns the WORKDIR an image declares, "" if it declares
// none, or an error if the image can't be read.
func (m *Manager) imageWorkdir(image string) (string, error) {
	out, err := m.docker.RunWithOutput("image", "inspect", "--format", "{{.Config.WorkingDir}}", image)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// ChangeMount sets how a project's folder reaches its container (only one
// that ChoosesMount) and recreates the container, keeping it running or
// stopped as it was.
func (m *Manager) ChangeMount(setting string) error {
	project, err := m.GetCurrentProject()
	if err != nil {
		return err
	}
	if project.Status == "not initialized" {
		return fmt.Errorf("project not initialized")
	}
	if !project.ChoosesMount() {
		return fmt.Errorf("'%s' is %s, whose image expects the project at %s", project.Name, project.Kind(), DefaultMountPath)
	}
	if err := ValidateMount(setting); err != nil {
		return err
	}
	setting = NormalizeMount(setting)
	if project.MountSetting() == setting {
		return nil
	}
	project.Mount = setting
	return m.recreate(project)
}
