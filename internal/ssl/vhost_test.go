package ssl

import (
	"strings"
	"testing"
)

const shopVhost = "shop.test {\n    reverse_proxy ingot_project_shop:80\n\n    import ingot_wake shop\n}\n"

func TestSwapVhostEnding(t *testing.T) {
	stopped, changed := swapVhostEnding(shopVhost, "shop", true)
	if !changed || !strings.Contains(stopped, "    import ingot_stopped shop\n") || strings.Contains(stopped, "ingot_wake") {
		t.Fatalf("stop: changed=%v\n%s", changed, stopped)
	}
	back, changed := swapVhostEnding(stopped, "shop", false)
	if !changed || back != shopVhost {
		t.Fatalf("start didn't restore the original vhost:\n%s", back)
	}
	if _, changed := swapVhostEnding(shopVhost, "shop", false); changed {
		t.Fatal("waking an already-waking vhost changed it")
	}
}

func TestSwapVhostEndingMatchesWholeLine(t *testing.T) {
	// "sho" is a prefix of "shop": its stop must not touch shop's vhost.
	if out, changed := swapVhostEnding(shopVhost, "sho", true); changed {
		t.Fatalf("prefix project changed another vhost:\n%s", out)
	}
	// A vhost from before scale to zero has neither import; leave it alone.
	old := "shop.test {\n    reverse_proxy ingot_project_shop:80\n}\n"
	if _, changed := swapVhostEnding(old, "shop", true); changed {
		t.Fatal("pre-scale-to-zero vhost was changed")
	}
}

// The empty-500 import has to sit inside reverse_proxy (handle_response is
// one of its subdirectives), and must survive an ingot stop/start round trip.
func TestCaddyVhostImportsEmpty500InsideReverseProxy(t *testing.T) {
	vhost := caddyVhost("shop", "shop.test", Upstream{Port: "80"}, false)
	proxy := strings.Index(vhost, "reverse_proxy ingot_project_shop:80 {")
	imp := strings.Index(vhost, "        "+Empty500Import+"shop\n    }\n")
	wake := strings.Index(vhost, "    "+wakeImport+"shop\n")
	if proxy < 0 || imp < proxy || wake < imp {
		t.Fatalf("empty-500 import missing or outside reverse_proxy:\n%s", vhost)
	}

	stopped, changed := swapVhostEnding(vhost, "shop", true)
	if !changed || !strings.Contains(stopped, Empty500Import+"shop\n") {
		t.Fatalf("stop dropped the empty-500 import:\n%s", stopped)
	}
	if back, _ := swapVhostEnding(stopped, "shop", false); back != vhost {
		t.Fatalf("start didn't restore the vhost:\n%s", back)
	}
	if got := caddyVhost("shop", "shop.test", Upstream{Port: "80"}, true); got != stopped {
		t.Fatalf("stopped vhost differs from a swapped one:\n%s", got)
	}
}

func TestCaddyVhostUsesPort(t *testing.T) {
	if vhost := caddyVhost("api", "api.test", Upstream{Port: "3000"}, false); !strings.Contains(vhost, "reverse_proxy ingot_project_api:3000 {") {
		t.Fatalf("vhost doesn't proxy to port 3000:\n%s", vhost)
	}
}

func TestRetargetUpstream(t *testing.T) {
	vhost := caddyVhost("shop", "shop.test", Upstream{Port: "80"}, true)
	moved := RetargetUpstream(vhost, "shop", "3000")
	if want := caddyVhost("shop", "shop.test", Upstream{Port: "3000"}, true); moved != want {
		t.Fatalf("retargeted vhost differs from one written for 3000 (stop kept):\n%s", moved)
	}
	if got := RetargetUpstream(shopVhost, "shop", "8080"); !strings.Contains(got, "ingot_project_shop:8080\n") {
		t.Fatalf("upstream at the end of a line wasn't retargeted:\n%s", got)
	}
	// "sho" is a prefix of "shop": retargeting it must leave shop alone.
	if got := RetargetUpstream(vhost, "sho", "3000"); got != vhost {
		t.Fatalf("prefix project changed another vhost:\n%s", got)
	}
}

// An app's vhost leaves out Ingot's empty-500 page, which talks about PHP.
func TestAppVhostSkipsEmpty500Page(t *testing.T) {
	vhost := caddyVhost("api", "api.test", Upstream{Port: "3000", App: true}, false)
	if strings.Contains(vhost, Empty500Import) {
		t.Fatalf("app vhost imports the empty-500 page:\n%s", vhost)
	}
	if !strings.Contains(vhost, "header_up X-Forwarded-Proto {scheme}\n    }\n") || !strings.Contains(vhost, wakeImport+"api\n") {
		t.Fatalf("app vhost lost its reverse_proxy close or wake import:\n%s", vhost)
	}
}

// A container not yet renamed from ingot_php_<name> keeps its vhosts
// pointing at that name, and they can still be retargeted.
func TestVhostForAContainerNotYetRenamed(t *testing.T) {
	up := Upstream{Port: "80", Container: "ingot_php_shop"}
	vhost := caddyVhost("shop", "shop.test", up, false)
	if !strings.Contains(vhost, "reverse_proxy ingot_php_shop:80 {") {
		t.Fatalf("vhost doesn't proxy to the old name:\n%s", vhost)
	}
	up.Port = "3000"
	if got := RetargetUpstream(vhost, "shop", "3000"); got != caddyVhost("shop", "shop.test", up, false) {
		t.Fatalf("old-named upstream wasn't retargeted:\n%s", got)
	}
}

func TestRepointUpstream(t *testing.T) {
	old := caddyVhost("shop", "shop.test", Upstream{Port: "3000", Container: "ingot_php_shop"}, true)
	if got, want := RepointUpstream(old, "shop"), caddyVhost("shop", "shop.test", Upstream{Port: "3000"}, true); got != want {
		t.Fatalf("repointed vhost:\n%s\nwant:\n%s", got, want)
	}
	// "sho" is a prefix of "shop": repointing it must leave shop alone.
	if got := RepointUpstream(old, "sho"); got != old {
		t.Fatalf("prefix project changed another vhost:\n%s", got)
	}
}
