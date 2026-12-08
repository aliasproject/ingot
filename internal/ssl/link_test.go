package ssl

import (
	"strings"
	"testing"
)

func TestLinkHeaderRoundTrip(t *testing.T) {
	for _, l := range []*Link{
		{Project: "api", Port: "3000", Path: "/home/me/api", Relay: true, HTTPS: true},
		{Project: "web", Port: "5173", Path: "/Users/me/My Projects/web", Relay: false},
	} {
		got := parseLink(l.Project, linkVhost(l))
		if got == nil || *got != *l {
			t.Errorf("round trip of %+v gave %+v", l, got)
		}
	}
	if parseLink("api", "api.test {\n}\n") != nil {
		t.Error("a vhost without a link header parsed as a link")
	}
}

func TestLinkVhost(t *testing.T) {
	relayed := linkVhost(&Link{Project: "api", Port: "3000", Path: "/p", Relay: true, HTTPS: true})
	for _, want := range []string{
		"\napi.test {\n    tls /etc/caddy/ssl/api.test.crt /etc/caddy/ssl/api.test.key\n",
		"reverse_proxy unix//etc/caddy/links/api.sock {",
		"        import ingot_link_down api 3000\n    }\n",
		"\n    import ingot_linked api 3000\n}\n",
	} {
		if !strings.Contains(relayed, want) {
			t.Errorf("relayed link vhost lacks %q:\n%s", want, relayed)
		}
	}
	for _, unwanted := range []string{"ingot_wake", "ingot_empty_500", "ingot_project_"} {
		if strings.Contains(relayed, unwanted) {
			t.Errorf("link vhost has %q, which only container projects use:\n%s", unwanted, relayed)
		}
	}

	direct := linkVhost(&Link{Project: "api", Port: "3000", Path: "/p"})
	if !strings.Contains(direct, "\nhttp://api.test {\n    reverse_proxy host.docker.internal:3000 {") || strings.Contains(direct, "tls ") {
		t.Errorf("direct HTTP-only link vhost:\n%s", direct)
	}
	if strings.Contains(direct, "ingot_link_down") {
		t.Errorf("a direct link has no relay to mark failures:\n%s", direct)
	}
}

func TestRetargetLinkVhost(t *testing.T) {
	old := (&Link{Project: "api", Port: "3000", Relay: false}).Upstream()
	moved := (&Link{Project: "api", Port: "4000", Relay: false}).Upstream()
	share := "http://x.example.com {\n    reverse_proxy " + old.Dial + " {\n        header_up X-Ingot-Share 1\n    }\n\n    import ingot_linked api 3000\n}\n"
	got := RetargetLinkVhost(share, "api", moved)
	if !strings.Contains(got, "reverse_proxy host.docker.internal:4000 {") || !strings.Contains(got, "import ingot_linked api 4000\n") || strings.Contains(got, "3000") {
		t.Fatalf("share vhost not moved to 4000:\n%s", got)
	}
	// A project whose name starts with this one's isn't touched.
	if other := strings.ReplaceAll(share, "ingot_linked api ", "ingot_linked api2 "); RetargetLinkVhost(other, "api", moved) != strings.ReplaceAll(other, "host.docker.internal:3000", "host.docker.internal:4000") {
		t.Fatalf("retargeting api changed api2's import")
	}
}

func TestUpstreamTarget(t *testing.T) {
	if got := (Upstream{Port: "80"}).Target("shop"); got != "ingot_project_shop:80" {
		t.Errorf("container target = %q", got)
	}
	up := (&Link{Project: "api", Port: "3000", Relay: true}).Upstream()
	if got := up.Target("api"); got != "unix//etc/caddy/links/api.sock" || !up.Linked || up.ShowsEmpty500Page() {
		t.Errorf("relayed link upstream = %+v, target %q", up, got)
	}
}

// ListLinks reads every link's header in one container; docker's own pull
// messages and unreadable headers are skipped.
func TestParseLinkListing(t *testing.T) {
	out := "Unable to find image 'alpine:latest' locally\n" +
		"api.link.caddyfile\t# ingot link: port=3000 relay=yes https=yes path=/home/me/api\n" +
		"broken.link.caddyfile\tbroken.test {\n" +
		"web.link.caddyfile\t# ingot link: port=5173 relay=no https=no path=/p q\n"
	links := parseLinkListing(out)
	if len(links) != 2 || links[0].Project != "api" || !links[0].HTTPS || links[1].Path != "/p q" || links[1].URL() != "http://web.test" {
		t.Fatalf("parseLinkListing = %+v", links)
	}
}

// Moving a share between a relayed and a direct link adds or removes the
// ingot_link_down import with the target.
func TestRetargetLinkVhostRelayChange(t *testing.T) {
	relayed := (&Link{Project: "api", Port: "3000", Relay: true}).Upstream()
	direct := (&Link{Project: "api", Port: "3000"}).Upstream()
	share := "http://x.example.com {\n    reverse_proxy " + relayed.Dial + " {\n        header_up X-Ingot-Share 1" + LinkDownBlock("api", relayed) + "\n    }\n\n    import ingot_linked api 3000\n}\n"
	toDirect := RetargetLinkVhost(share, "api", direct)
	if strings.Contains(toDirect, "ingot_link_down") || !strings.Contains(toDirect, "reverse_proxy host.docker.internal:3000 {\n        header_up X-Ingot-Share 1\n    }") {
		t.Fatalf("relayed to direct:\n%s", toDirect)
	}
	if back := RetargetLinkVhost(toDirect, "api", relayed); back != share {
		t.Fatalf("direct back to relayed:\n%s\nwant:\n%s", back, share)
	}
}
