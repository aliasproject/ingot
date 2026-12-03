package share

import (
	"strings"
	"testing"

	"github.com/aliasproject/ingot/internal/ssl"
)

func TestShareVhostImportsEmpty500InsideReverseProxy(t *testing.T) {
	vhost := shareVhost("shop", "shop.example.com", ModeNamed, "", ssl.Upstream{Port: "80"})
	proxy := strings.Index(vhost, "reverse_proxy ingot_php_shop:80 {")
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
	if strings.Contains(vhost, ssl.Empty500Import) || !strings.Contains(vhost, "reverse_proxy ingot_php_api:3000 {") {
		t.Fatalf("app share vhost:\n%s", vhost)
	}
}
