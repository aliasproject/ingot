package ssl

import (
	"maps"
	"testing"
)

// A project counts as HTTP-only from its own vhost: not from its share's,
// which is always http://, nor a link's, nor docker's pull messages.
func TestParseHTTPOnly(t *testing.T) {
	got := parseHTTPOnly("Unable to find image 'alpine:latest' locally\n" +
		"blog.caddyfile\tblog.test {\n" +
		"blog.share.caddyfile\thttp://blog.example.com {\n" +
		"shop.caddyfile\thttp://shop.test {\n" +
		"web.link.caddyfile\thttp://web.test {\n")
	if want := map[string]bool{"shop": true}; !maps.Equal(got, want) {
		t.Errorf("parseHTTPOnly = %v, want %v", got, want)
	}
}

// The vhosts Ingot writes are the ones IsHTTPOnlyVhost tells apart.
func TestIsHTTPOnlyVhost(t *testing.T) {
	up := Upstream{Port: "80"}
	for _, stopped := range []bool{false, true} {
		if plain := httpVhost("blog", up, stopped); !IsHTTPOnlyVhost(plain) {
			t.Errorf("the vhost `cert remove` writes isn't HTTP-only:\n%s", plain)
		}
		if https := caddyVhost("blog", "blog.test", up, stopped); IsHTTPOnlyVhost(https) {
			t.Errorf("an https vhost counts as HTTP-only:\n%s", https)
		}
	}
}
