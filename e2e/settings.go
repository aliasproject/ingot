// Package e2e holds the end-to-end test (e2e_test.go, build tag e2e). The
// check that a run can't touch a real Ingot setup is here, outside the tag,
// so `go test ./...` tests it.
package e2e

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// usualPorts are the settings that must move the run off the ports a real
// Ingot uses.
var usualPorts = map[string][]int{
	"INGOT_HTTP_PORT":      {80},
	"INGOT_HTTPS_PORT":     {443},
	"INGOT_DNS_PORT":       {5354},
	"INGOT_MAIL_SMTP_PORT": {1025},
	"INGOT_MAIL_UI_PORT":   {8025},
	"INGOT_DATABASE_PORT":  {3306, 5432},
}

var namespacePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

// checkSettings returns an error unless the environment keeps the run apart
// from a real Ingot setup. It's strict about the values as written: ingot
// trims spaces, so INGOT_NAMESPACE=" " would run on the real setup.
func checkSettings(getenv func(string) string) error {
	if ns := getenv("INGOT_NAMESPACE"); !namespacePattern.MatchString(ns) {
		return fmt.Errorf("INGOT_NAMESPACE=%q: it must be set, to lowercase letters, digits and dashes; without one this would run on the real Ingot setup", ns)
	}
	setting := map[int]string{}
	for name, usual := range usualPorts {
		value := getenv(name)
		port, err := strconv.Atoi(value)
		if err != nil || strconv.Itoa(port) != value || port < 1 || port > 65535 {
			return fmt.Errorf("%s=%q: it must be set to a port number", name, value)
		}
		for _, u := range usual {
			if port == u {
				return fmt.Errorf("%s=%d is the port a real Ingot uses; choose another", name, port)
			}
		}
		if other := setting[port]; other != "" {
			return fmt.Errorf("%s and %s are both %d", name, other, port)
		}
		setting[port] = name
	}
	if strings.TrimSpace(getenv("INGOT_IDLE_IMAGE")) == "" {
		return fmt.Errorf("INGOT_IDLE_IMAGE must name an image built from Dockerfile.idle")
	}
	bin := getenv("INGOT_E2E_BIN")
	if !filepath.IsAbs(bin) {
		return fmt.Errorf("INGOT_E2E_BIN must be the absolute path of the ingot binary to test")
	}
	// An ingot from before namespaces, such as an installed release, would
	// ignore the settings above. Look inside rather than run it: on a machine
	// that isn't set up, an old one may install itself.
	code, err := os.ReadFile(bin)
	if err != nil {
		return fmt.Errorf("INGOT_E2E_BIN: %w", err)
	}
	if !bytes.Contains(code, []byte("INGOT_NAMESPACE")) {
		return fmt.Errorf("INGOT_E2E_BIN: %s predates INGOT_NAMESPACE, so it would run on the real Ingot setup", bin)
	}
	return nil
}
