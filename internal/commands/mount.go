package commands

import (
	"fmt"
	"strings"

	"github.com/aliasproject/ingot/internal/project"
	"github.com/aliasproject/ingot/internal/utils"
)

// handleMount shows or changes how a project's code reaches its container,
// for an app or a Laravel for Rust app on its own image (project.ChoosesMount). Its
// container:
//
//	ingot mount           show it
//	ingot mount none      run what the image built
//	ingot mount workdir   mount the folder at the image's WORKDIR
//	ingot mount /src      mount it at /src
func (h *Handler) handleMount(args []string) error {
	proj, err := h.projects.GetCurrentProject()
	if err != nil {
		return err
	}
	if proj.Status == "not initialized" {
		return fmt.Errorf("project not initialized. Run 'ingot start' first")
	}
	if len(args) == 0 {
		fmt.Printf("%s: %s\n", proj.Name, proj.DescribeMount())
		return nil
	}
	if len(args) > 1 {
		return fmt.Errorf("usage: ingot mount [none|workdir|<absolute path>]")
	}

	setting := strings.TrimSpace(args[0])
	if !proj.ChoosesMount() {
		return fmt.Errorf("'%s' is %s on its prebuilt image, which expects the project at %s", proj.Name, proj.Kind(), project.DefaultMountPath)
	}
	if err := project.ValidateMount(setting); err != nil {
		return err
	}
	setting = project.NormalizeMount(setting)
	if setting == proj.MountSetting() {
		fmt.Printf("%s: already %s\n", proj.Name, proj.DescribeMount())
		return nil
	}

	fmt.Printf(utils.Colorize("[RESTARTING]", utils.ColorCyan)+" Recreating '%s'...\n", proj.Name)
	if err := h.projects.ChangeMount(setting); err != nil {
		return fmt.Errorf("failed to change the mount: %w", err)
	}
	proj.Mount = setting
	fmt.Printf(utils.Colorize("[SUCCESS]", utils.ColorGreen)+" %s: %s\n", proj.Name, proj.DescribeMount())
	return nil
}
