package project

import (
	"fmt"
	"strings"

	"github.com/aliasproject/ingot/internal/idle"
	"github.com/aliasproject/ingot/internal/utils"
)

// RenameOldContainers renames every project container still called
// ingot_php_<name>, from an older version, to ingot_project_<name>. docker
// rename keeps a running container running and changes nothing else, so
// the project keeps its settings. The caller points the project's vhosts
// at the new names (ssl.Manager.RepointVhosts). It returns the projects it
// renamed; one it can't rename keeps its old name, which every lookup
// still accepts, and is reported in a warning.
func (m *Manager) RenameOldContainers() ([]string, error) {
	containers, err := m.docker.ListContainers("label=" + idle.ProjectLabel)
	if err != nil {
		return nil, fmt.Errorf("failed to list project containers: %w", err)
	}
	var renamed []string
	for _, old := range containers {
		if !strings.HasPrefix(old, idle.LegacyContainerPrefix) {
			continue
		}
		info, err := m.docker.InspectContainer(old)
		if err != nil || IsPreviousContainer(old, info.Labels[idle.ProjectLabel]) {
			continue
		}
		project := strings.TrimPrefix(old, idle.LegacyContainerPrefix)
		name := idle.ContainerName(project)
		if m.docker.ContainerExists(name) {
			fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Didn't rename %s: %s already exists\n", old, name)
			continue
		}
		if err := m.docker.RenameContainer(old, name); err != nil {
			fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Couldn't rename %s to %s: %v\n", old, name, err)
			continue
		}
		renamed = append(renamed, project)
	}
	return renamed, nil
}
