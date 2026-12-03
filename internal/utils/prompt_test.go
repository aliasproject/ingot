package utils

import "testing"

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
