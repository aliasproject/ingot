package commands

import (
	"slices"
	"testing"

	"github.com/aliasproject/ingot/internal/ssl"
)

func TestParseCertRenewArgs(t *testing.T) {
	tests := []struct {
		args    []string
		all     bool
		wantErr bool
	}{
		{args: nil, all: false},
		{args: []string{"--all"}, all: true},
		{args: []string{"--force"}, wantErr: true},
		{args: []string{"blog"}, wantErr: true},
	}
	for _, tt := range tests {
		all, err := parseCertRenewArgs(tt.args)
		if (err != nil) != tt.wantErr {
			t.Errorf("parseCertRenewArgs(%v) error = %v, wantErr %v", tt.args, err, tt.wantErr)
			continue
		}
		if all != tt.all {
			t.Errorf("parseCertRenewArgs(%v) = %v, want %v", tt.args, all, tt.all)
		}
	}
}

func TestCertRenewTargets(t *testing.T) {
	links := []*ssl.Link{
		{Project: "api", HTTPS: true},
		{Project: "plain", HTTPS: false},
		// A folder that's both a container project and a link is renewed once.
		{Project: "blog", HTTPS: true},
	}
	got := certRenewTargets([]string{"blog", "shop"}, links)
	want := []string{"blog", "shop", "api"}
	if !slices.Equal(got, want) {
		t.Errorf("certRenewTargets = %v, want %v", got, want)
	}
}
