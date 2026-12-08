package idle

import (
	"context"
	"net"
	"testing"
)

func TestReadyAddress(t *testing.T) {
	if got := ReadyAddress(&Container{Name: "ingot_project_shop"}); got != "ingot_project_shop:80" {
		t.Errorf("no port label: %q, want ingot_project_shop:80", got)
	}
	if got := ReadyAddress(&Container{Name: "ingot_project_api", Port: "3000"}); got != "ingot_project_api:3000" {
		t.Errorf("port label 3000: %q, want ingot_project_api:3000", got)
	}
}

// The default readiness check dials the container's own port, not 80.
func TestDefaultReadyDialsProjectPort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())

	w := &Waker{}
	if !w.ready(context.Background(), &Container{Name: "127.0.0.1", Port: port}) {
		t.Fatalf("not ready on the port the container listens on (%s)", port)
	}

	// And a port nothing listens on isn't ready, even if something else
	// (such as Caddy) listens on 80.
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, closedPort, _ := net.SplitHostPort(closed.Addr().String())
	closed.Close()
	if w.ready(context.Background(), &Container{Name: "127.0.0.1", Port: closedPort}) {
		t.Fatalf("ready on port %s, where nothing listens", closedPort)
	}
}
