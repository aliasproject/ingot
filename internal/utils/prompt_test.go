package utils

import (
	"strings"
	"testing"
)

func TestPromptLine(t *testing.T) {
	cases := map[string]string{
		"Select PHP Version":         "Select PHP Version:",
		"Which image should it run?": "Which image should it run?",
		"Pick one:":                  "Pick one:",
	}
	for in, want := range cases {
		if got := promptLine(in); got != want {
			t.Errorf("promptLine(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSelectFrom(t *testing.T) {
	options := []string{"MySQL", "PostgreSQL"}
	cases := []struct {
		input, want string
		ok          bool
	}{
		{"2\n", "PostgreSQL", true},
		{"mysql\n", "MySQL", true},
		{"9\npostgresql\n", "PostgreSQL", true},
		{"", "", false},       // stdin closed: stop, don't loop
		{"nope\n", "", false}, // no valid choice before the end
		{"1", "MySQL", true},  // last line without a newline
	}
	for _, c := range cases {
		got, ok := selectFrom(strings.NewReader(c.input), "Select database type", options)
		if got != c.want || ok != c.ok {
			t.Errorf("selectFrom(%q) = %q, %v; want %q, %v", c.input, got, ok, c.want, c.ok)
		}
	}
}
