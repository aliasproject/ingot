package share

import (
	"strings"
	"testing"

	"github.com/aliasproject/ingot/internal/ssl"
)

func TestShareVhostImportsEmpty500InsideReverseProxy(t *testing.T) {
	vhost := shareVhost("shop", "shop.example.com", ModeNamed, "", ssl.Upstream{Port: "80"})
	proxy := strings.Index(vhost, "reverse_proxy ingot_project_shop:80 {")
	imp := strings.Index(vhost, "        "+ssl.Empty500Import+"shop\n    }\n")
	wake := strings.Index(vhost, "    import ingot_wake shop\n")
	if proxy < 0 || imp < proxy || wake < imp {
		t.Fatalf("empty-500 import missing or outside reverse_proxy:\n%s", vhost)
	}
}

func TestShareVhostRetargetsToNewPort(t *testing.T) {
	vhost := shareVhost("api", "api.example.com", ModeNamed, "    basic_auth {\n        demo hash\n    }\n", ssl.Upstream{Port: "80"})
	moved := ssl.RetargetUpstream(vhost, "api", "3000")
	if want := shareVhost("api", "api.example.com", ModeNamed, "    basic_auth {\n        demo hash\n    }\n", ssl.Upstream{Port: "3000"}); moved != want {
		t.Fatalf("retargeted share vhost differs from one written for 3000:\n%s", moved)
	}
}

func TestAppShareVhostSkipsEmpty500Page(t *testing.T) {
	vhost := shareVhost("api", "api.example.com", ModeNamed, "", ssl.Upstream{Port: "3000", App: true})
	if strings.Contains(vhost, ssl.Empty500Import) || !strings.Contains(vhost, "reverse_proxy ingot_project_api:3000 {") {
		t.Fatalf("app share vhost:\n%s", vhost)
	}
}

func TestLinkedShareVhost(t *testing.T) {
	up := (&ssl.Link{Project: "api", Port: "3000", Relay: true}).Upstream()
	vhost := shareVhost("api", "api.example.com", ModeNamed, "", up)
	for _, want := range []string{"reverse_proxy unix//etc/caddy/links/api.sock {", "import ingot_link_down api 3000\n    }", "    import ingot_linked api 3000\n}"} {
		if !strings.Contains(vhost, want) {
			t.Errorf("linked share vhost lacks %q:\n%s", want, vhost)
		}
	}
	if strings.Contains(vhost, "ingot_wake") || strings.Contains(vhost, ssl.Empty500Import) {
		t.Errorf("linked share vhost wakes a container or shows the PHP page:\n%s", vhost)
	}
}

// A container project's share vhost is unchanged by links.
func TestContainerShareVhostUnchanged(t *testing.T) {
	vhost := shareVhost("shop", "shop.example.com", ModeNamed, "", ssl.Upstream{Port: "80"})
	want := "    # Wakes the project if it's asleep. The snippet only handles upstream\n    # failures, so basic_auth's 401 and its challenge pass through.\n    import ingot_wake shop\n}\n"
	if !strings.HasSuffix(vhost, want) || !strings.Contains(vhost, "reverse_proxy ingot_project_shop:80 {") {
		t.Fatalf("container share vhost changed:\n%s", vhost)
	}
}
