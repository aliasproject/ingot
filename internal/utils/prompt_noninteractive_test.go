package utils

import (
	"errors"
	"os"
	"strings"
	"testing"
)

// answering makes prompts read input as if typed at a terminal, or (with
// terminal false) see no terminal at all.
func answering(t *testing.T, terminal bool, input string) {
	t.Helper()
	savedTerm, savedIn, savedReader, savedYes := StdinIsTerminal, stdin, stdinReader, AssumeYes
	t.Cleanup(func() { StdinIsTerminal, stdin, stdinReader, AssumeYes = savedTerm, savedIn, savedReader, savedYes })
	StdinIsTerminal = func() bool { return terminal }
	stdin, stdinReader, AssumeYes = strings.NewReader(input), nil, false
}

func needsAnswer(t *testing.T, err error, flag string) {
	t.Helper()
	var na *NeedsAnswerError
	if !errors.As(err, &na) || !strings.Contains(err.Error(), flag) {
		t.Fatalf("err = %v, want a NeedsAnswerError naming %s", err, flag)
	}
}

func TestPromptsWithoutATerminalNameTheirFlag(t *testing.T) {
	answering(t, false, "y\n1\nanswer\n")
	_, err := Confirm("Remove project 'blog'?")
	needsAnswer(t, err, "--yes")
	_, err = Choose("Select PHP Version", []string{"8.4", "8.3"}, "a PHP version")
	needsAnswer(t, err, "a PHP version")
	_, err = Ask("Port: ", "--port <port>")
	needsAnswer(t, err, "--port <port>")
	// Nothing was read: the input is still all there.
	if line, _ := readLine(); line != "y" {
		t.Errorf("a prompt read stdin without a terminal (next line %q)", line)
	}
}

func TestAssumeYes(t *testing.T) {
	answering(t, false, "")
	AssumeYes = true
	if ok, err := Confirm("Remove project 'blog'?"); !ok || err != nil {
		t.Fatalf("Confirm with --yes = %v, %v", ok, err)
	}
	// --yes answers confirmations only, not choices.
	_, err := Choose("Select PHP Version", []string{"8.4", "8.3"}, "a PHP version")
	needsAnswer(t, err, "a PHP version")

	for v, want := range map[string]bool{"1": true, "true": true, "YES": true, "": false, "0": false, "no": false} {
		if got := assumeYesFromEnv(v); got != want {
			t.Errorf("INGOT_ASSUME_YES=%q: %v, want %v", v, got, want)
		}
	}
}

func TestPromptsAtATerminal(t *testing.T) {
	answering(t, true, "y\n2\n  /app/web \nn\n")
	if ok, err := Confirm("Remove?"); !ok || err != nil {
		t.Fatalf("Confirm(y) = %v, %v", ok, err)
	}
	if got, err := Choose("Pick", []string{"a", "b"}, "--x"); got != "b" || err != nil {
		t.Fatalf("Choose(2) = %q, %v", got, err)
	}
	if got, err := Ask("Root: ", "--server-root"); got != "/app/web" || err != nil {
		t.Fatalf("Ask = %q, %v", got, err)
	}
	if ok, err := Confirm("Remove?"); ok || err != nil {
		t.Fatalf("Confirm(n) = %v, %v", ok, err)
	}
	// Input ended: an error naming the flag, not a silent "no".
	_, err := Confirm("Remove?")
	needsAnswer(t, err, "--yes")
	_, err = Ask("Root: ", "--server-root")
	needsAnswer(t, err, "--server-root")
}

// /dev/null is a character device, but not a terminal.
func TestDevNullIsNotATerminal(t *testing.T) {
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Skip(err)
	}
	defer null.Close()
	saved := os.Stdin
	t.Cleanup(func() { os.Stdin = saved })
	os.Stdin = null
	if StdinIsTerminal() {
		t.Error("StdinIsTerminal() with stdin from /dev/null = true")
	}
}
