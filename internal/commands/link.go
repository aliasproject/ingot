package commands

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aliasproject/ingot/internal/project"
	"github.com/aliasproject/ingot/internal/ssl"
	"github.com/aliasproject/ingot/internal/utils"
)

// handleLink serves an app running on the host at the current folder's
// .test address: `ingot link <port>`. Linking again with another port
// replaces the link.
func (h *Handler) handleLink(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: ingot link <port>, the port your app listens on")
	}
	port := strings.TrimSpace(args[0])
	if !project.ValidatePort(port) {
		return fmt.Errorf("'%s' isn't a port: use a number from 1 to 65535", port)
	}

	proj, err := h.projects.GetCurrentProject()
	if err != nil {
		return err
	}
	if proj.Status != "not initialized" {
		return fmt.Errorf("'%s' is already a project Ingot runs in a container. Run 'ingot rm' first to link it to an app on this computer instead", proj.Name)
	}
	previous, err := h.ssl.ReadLink(proj.Name)
	if err != nil {
		return err
	}

	if err := h.services.EnsureRunning(); err != nil {
		return fmt.Errorf("failed to start global services: %w", err)
	}
	// The vhost imports the link snippets from the base Caddyfile, which
	// EnsureRunning doesn't rewrite when services are already up.
	if err := h.services.WriteBaseConfig(); err != nil {
		return fmt.Errorf("failed to update the base Caddyfile: %w", err)
	}
	if h.config.EnableSSL {
		if err := h.ssl.EnsureCertificate(proj.Name + ".test"); err != nil {
			return fmt.Errorf("failed to create the certificate: %w", err)
		}
	}

	fmt.Printf(utils.Colorize("[STARTING]", utils.ColorCyan)+" Linking '%s' to port %s on this computer...\n", proj.Name, port)
	l, err := h.links.Create(proj.Name, proj.Path, port, h.config.EnableSSL)
	if err != nil {
		return fmt.Errorf("failed to link: %w", err)
	}
	if previous != nil && previous.Port != port {
		if err := h.share.RetargetLink(proj.Name, l.Upstream()); err != nil {
			fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Failed to point the share at the new port: %v. Run 'ingot share stop' and share it again.\n", err)
		}
	}

	url := "https://" + proj.Name + ".test"
	if !h.config.EnableSSL {
		url = "http://" + proj.Name + ".test"
	}
	fmt.Printf(utils.Colorize("[SUCCESS]", utils.ColorGreen)+" %s now serves the app on port %s\n", url, port)
	if !listening(port) {
		fmt.Printf(utils.Colorize("[INFO]", utils.ColorBlue)+" Nothing is listening on port %s yet. Until your app is, the address shows a page saying so.\n", port)
	}
	if h.config.EnableSSL && !h.ssl.IsCertificateInstalled() {
		fmt.Println(utils.Colorize("[WARNING]", utils.ColorYellow) + " The CA certificate isn't trusted on this machine yet - your browser will show this site as untrusted.")
		fmt.Println("   Run 'ingot cert install' to trust it, then restart your browser.")
	}
	fmt.Println("  Run 'ingot unlink' to stop serving it.")
	return nil
}

// listening reports whether anything accepts connections on port on this
// machine, over IPv4 or IPv6.
func listening(port string) bool {
	for _, host := range []string{"127.0.0.1", "::1"} {
		if conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, port), time.Second); err == nil {
			conn.Close()
			return true
		}
	}
	return false
}

// handleUnlink removes the current folder's link, its share and its
// certificate.
func (h *Handler) handleUnlink() error {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	name := filepath.Base(cwd)
	l, err := h.ssl.ReadLink(name)
	if err != nil {
		return err
	}
	if l == nil {
		return fmt.Errorf("'%s' isn't linked", name)
	}

	if _, err := h.share.Stop(name); err != nil {
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Failed to stop sharing: %v\n", err)
	}
	if err := h.links.Remove(name); err != nil {
		return fmt.Errorf("failed to unlink: %w", err)
	}
	if err := h.ssl.RemoveCertificate(name + ".test"); err != nil {
		fmt.Printf(utils.Colorize("[WARNING]", utils.ColorYellow)+" Warning: Failed to remove the certificate: %v\n", err)
	}
	fmt.Printf(utils.Colorize("[SUCCESS]", utils.ColorGreen)+" '%s' is no longer linked to port %s\n", name, l.Port)
	return nil
}

// printLink shows a linked project in `ingot ls` and `ingot status`, with
// each line after the first indented by indent.
func (h *Handler) printLink(l *ssl.Link, indent string) {
	scheme := "https"
	if !h.config.EnableSSL {
		scheme = "http"
	}
	state := "app not running"
	if listening(l.Port) {
		state = "app running"
	}
	fmt.Printf("%sLinked: port %s on this computer (%s)\n", indent, l.Port, state)
	fmt.Printf("%sPath: %s\n", indent, l.Path)
	fmt.Printf("%sURL: %s://%s.test\n", indent, scheme, l.Project)
}
