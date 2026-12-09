package commands

import (
	"strings"
	"testing"

	"github.com/aliasproject/ingot/internal/config"
)

func TestHostChangingCommands(t *testing.T) {
	for args, want := range map[string]string{
		"install":      "install",
		"uninstall":    "uninstall",
		"update":       "update",
		"dns-setup":    "dns-setup",
		"dns-cleanup":  "dns-cleanup",
		"cert install": "cert install",
		"cert verify":  "",
		"cert":         "",
		"check-update": "",
		"start":        "",
		"global start": "",
		"pause":        "",
		"database add": "",
		"status":       "",
	} {
		if got := hostChangingCommand(strings.Fields(args)); got != want {
			t.Errorf("hostChangingCommand(%q) = %q, want %q", args, got, want)
		}
	}
}

// With a namespace set, host-changing commands fail before they do
// anything: the zero Handler has no Docker client, installer or updater, so
// getting past the check would panic.
func TestNamespacedHandlerRefusesHostCommands(t *testing.T) {
	t.Setenv(config.NamespaceEnv, "e2e")
	h := &Handler{}
	for _, args := range []string{"install", "uninstall", "update", "dns-setup", "dns-cleanup", "cert install"} {
		err := h.Execute(append([]string{"ingot"}, strings.Fields(args)...))
		if err == nil || !strings.Contains(err.Error(), config.NamespaceEnv) {
			t.Errorf("ingot %s with a namespace: err = %v, want a refusal", args, err)
		}
	}
}
