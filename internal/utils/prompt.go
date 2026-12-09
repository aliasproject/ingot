package utils

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"
)

// Prompts. Every question Ingot asks has a flag (or an argument) that
// answers it, so a script or agent never has to type. When stdin isn't a
// terminal, a question is never read from it: the command fails with an
// error naming the flag, rather than taking end of input as "no" or an
// empty answer. Yes/no confirmations are answered by --yes or
// INGOT_ASSUME_YES=1.

// AssumeYes answers yes/no confirmations with yes: set by --yes (see
// commands.Execute) or INGOT_ASSUME_YES=1.
var AssumeYes = assumeYesFromEnv(os.Getenv("INGOT_ASSUME_YES"))

func assumeYesFromEnv(v string) bool {
	v = strings.ToLower(strings.TrimSpace(v))
	return v == "1" || v == "true" || v == "yes"
}

// StdinIsTerminal reports whether questions can be asked. A variable so
// tests can stand in for a terminal.
var StdinIsTerminal = func() bool {
	info, err := os.Stdin.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	// /dev/null is a character device too, but nobody types there.
	if null, err := os.Stat(os.DevNull); err == nil && os.SameFile(info, null) {
		return false
	}
	return true
}

// stdin is read by every prompt through one buffer, so typed-ahead lines
// aren't lost between questions. A variable so tests can feed answers.
var stdin io.Reader = os.Stdin

var stdinReader *bufio.Reader

func input() *bufio.Reader {
	if stdinReader == nil {
		stdinReader = bufio.NewReader(stdin)
	}
	return stdinReader
}

// readLine reads one answer; ok is false at the end of input.
func readLine() (string, bool) {
	line, err := input().ReadString('\n')
	if err != nil && line == "" {
		return "", false
	}
	return strings.TrimSpace(line), true
}

// NeedsAnswerError is returned when a question can't be asked: stdin isn't
// a terminal, or input ended. Flag says how to answer it instead.
type NeedsAnswerError struct {
	Prompt string
	Flag   string
	Ended  bool // input ended at the prompt, rather than not being a terminal
}

func (e *NeedsAnswerError) Error() string {
	why := "stdin isn't a terminal"
	if e.Ended {
		why = "input ended"
	}
	return fmt.Sprintf("%q needs an answer, but %s. Pass %s", strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(e.Prompt), ":")), why, e.Flag)
}

// Confirm asks a yes/no question. --yes (AssumeYes) answers yes without
// asking. Off a terminal it fails, naming --yes.
func Confirm(prompt string) (bool, error) {
	if AssumeYes {
		fmt.Printf("%s (y/n): yes (--yes or INGOT_ASSUME_YES)\n", prompt)
		return true, nil
	}
	if !StdinIsTerminal() {
		return false, &NeedsAnswerError{Prompt: prompt, Flag: "--yes (or set INGOT_ASSUME_YES=1)"}
	}
	fmt.Printf("%s (y/n): ", prompt)
	answer, ok := readLine()
	if !ok {
		return false, &NeedsAnswerError{Prompt: prompt, Flag: "--yes (or set INGOT_ASSUME_YES=1)", Ended: true}
	}
	answer = strings.ToLower(answer)
	return answer == "y" || answer == "yes", nil
}

// Choose asks for one of options. flag names what answers it without
// asking, for the error off a terminal.
func Choose(prompt string, options []string, flag string) (string, error) {
	if len(options) == 1 {
		return options[0], nil
	}
	if !StdinIsTerminal() {
		return "", &NeedsAnswerError{Prompt: prompt, Flag: flag}
	}
	choice, ok := selectFrom(input(), prompt, options)
	if !ok {
		return "", &NeedsAnswerError{Prompt: prompt, Flag: flag, Ended: true}
	}
	return choice, nil
}

// Ask asks for a line of text and returns it trimmed (possibly empty, which
// callers treat as their default). flag names what answers it without
// asking, for the error off a terminal.
func Ask(prompt, flag string) (string, error) {
	if !StdinIsTerminal() {
		return "", &NeedsAnswerError{Prompt: prompt, Flag: flag}
	}
	fmt.Print(prompt)
	answer, ok := readLine()
	if !ok {
		return "", &NeedsAnswerError{Prompt: prompt, Flag: flag, Ended: true}
	}
	return answer, nil
}
