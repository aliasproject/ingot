package project

import (
	"os"
	"path/filepath"
	"testing"
)

func TestValidatePort(t *testing.T) {
	for port, want := range map[string]bool{
		"80": true, "3000": true, "1": true, "65535": true,
		"0": false, "65536": false, "": false, "-1": false, "08": false, "3000/tcp": false, " 80": false, "http": false,
	} {
		if got := ValidatePort(port); got != want {
			t.Errorf("ValidatePort(%q) = %v, want %v", port, got, want)
		}
	}
}

func TestDockerfileExposedPort(t *testing.T) {
	cases := []struct{ name, dockerfile, want string }{
		{"none", "FROM golang:1.25\nCMD [\"air\"]\n", ""},
		{"plain", "FROM node:24\nEXPOSE 3000\n", "3000"},
		{"lowercase with protocol", "FROM node:24\nexpose 8080/tcp\n", "8080"},
		{"first TCP of several", "FROM x\nEXPOSE 53/udp 4000 5000\n", "4000"},
		{"only UDP", "FROM x\nEXPOSE 53/udp\n", ""},
		{"build arg", "FROM x\nARG PORT=3000\nEXPOSE $PORT\n", ""},
		{"final stage wins", "FROM x AS build\nEXPOSE 9000\nFROM y\nEXPOSE 3000\n", "3000"},
		{"builder only", "FROM x AS build\nEXPOSE 9000\nFROM y\nCMD [\"/app\"]\n", ""},
		{"lowest web port in the final stage", "FROM y\nEXPOSE 4000\nEXPOSE 3000\n", "3000"},
		{"SSH next to the web port", "FROM y\nEXPOSE 22 3000\n", "3000"},
		{"80 preferred", "FROM y\nEXPOSE 443 80\n", "80"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "Dockerfile")
			if err := os.WriteFile(path, []byte(c.dockerfile), 0o644); err != nil {
				t.Fatal(err)
			}
			if got := DockerfileExposedPort(path); got != c.want {
				t.Errorf("DockerfileExposedPort = %q, want %q", got, c.want)
			}
		})
	}
	if got := DockerfileExposedPort(filepath.Join(t.TempDir(), "missing")); got != "" {
		t.Errorf("missing Dockerfile = %q, want empty", got)
	}
}

func TestLowestExposedPort(t *testing.T) {
	for raw, want := range map[string]string{
		`{"8080/tcp":{},"3000/tcp":{},"53/udp":{}}`: "8080",
		`{"4000/tcp":{},"3000/tcp":{}}`:             "3000",
		`{"22/tcp":{},"9000/tcp":{}}`:               "9000",
		`{"443/tcp":{},"80/tcp":{}}`:                "80",
		`{"25/tcp":{},"22/tcp":{}}`:                 "22",
		`{"443/tcp":{},"3000/tcp":{}}`:              "3000",
		`{"8443/tcp":{},"22/tcp":{}}`:               "22",
		`{"443/tcp":{}}`:                            "443",
		`{"53/udp":{}}`:                             "",
		`null`:                                      "",
		`{}`:                                        "",
		`not json`:                                  "",
	} {
		if got := preferredExposedPort(raw); got != want {
			t.Errorf("preferredExposedPort(%s) = %q, want %q", raw, got, want)
		}
	}
}
