package commands

import (
	"fmt"
	"strings"

	"github.com/aliasproject/ingot/internal/project"
	"github.com/aliasproject/ingot/internal/utils"
)

// handlePort shows or changes the port an app project's server listens on
// inside its container, which is where Caddy, shares and the idle waker
// send its requests:
//
//	ingot port         show it
//	ingot port 3000    use 3000 (recreates the container)
func (h *Handler) handlePort(args []string) error {
	proj, err := h.projects.GetCurrentProject()
	if err != nil {
		return err
	}
	if proj.Status == "not initialized" {
		if l, err := h.ssl.ReadLink(proj.Name); err == nil && l != nil {
			return fmt.Errorf("'%s' is linked to port %s on this computer. Run 'ingot link <port>' to change it", proj.Name, l.Port)
		}
		return fmt.Errorf("project not initialized. Run 'ingot start' first")
	}
	if len(args) == 0 {
		fmt.Printf("%s listens on port %s\n", proj.Name, proj.AppPort())
		return nil
	}
	if len(args) > 1 {
		return fmt.Errorf("usage: ingot port [<port>]")
	}

	port := strings.TrimSpace(args[0])
	if !proj.IsApp() {
		return fmt.Errorf("'%s' is %s, which always listens on port %s", proj.Name, proj.Kind(), project.DefaultPort)
	}
	if !project.ValidatePort(port) {
		return fmt.Errorf("'%s' isn't a port: use a number from 1 to 65535", port)
	}
	if port == proj.AppPort() {
		fmt.Printf("%s already listens on port %s\n", proj.Name, port)
		return nil
	}

	fmt.Printf(utils.Colorize("[RESTARTING]", utils.ColorCyan)+" Moving '%s' to port %s...\n", proj.Name, port)
	if err := h.projects.ChangePort(port); err != nil {
		return fmt.Errorf("failed to change port: %w", err)
	}
	h.retargetPort(proj.Name, port)
	fmt.Printf(utils.Colorize("[SUCCESS]", utils.ColorGreen)+" %s now listens on port %s\n", proj.Name, port)
	return nil
}

// retargetPort points the project's site and any share at the port its
// container now listens on, after a recreate that changed it.
func (h *Handler) retargetPort(name, port string) {
	if err := h.ssl.RetargetPort(name, port); err != nil {
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Failed to point the site at the new port: %v. Run 'ingot cert repair'.\n", err)
	}
	if err := h.share.RetargetPort(name, port); err != nil {
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Failed to point the share at the new port: %v. Run 'ingot share stop' and share it again.\n", err)
	}
}
