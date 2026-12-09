package utils

import (
	"os"
	"path/filepath"
	"testing"
)

func TestColorWanted(t *testing.T) {
	file, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	if colorWanted("linux", "", file) {
		t.Error("colour into a file")
	}
	if colorWanted("linux", "", w) {
		t.Error("colour into a pipe")
	}
	if colorWanted("linux", "1", file) || colorWanted("windows", "", file) {
		t.Error("colour with NO_COLOR or on Windows")
	}
	// A terminal gets colour, unless NO_COLOR is set.
	if tty, err := os.OpenFile("/dev/tty", os.O_WRONLY, 0); err == nil {
		defer tty.Close()
		if !colorWanted("linux", "", tty) {
			t.Error("no colour on a terminal")
		}
		if colorWanted("linux", "1", tty) {
			t.Error("colour on a terminal with NO_COLOR set")
		}
	}
}

func TestDisableColor(t *testing.T) {
	saved := colorOverride
	defer func() { colorOverride = saved }()
	DisableColor()
	if got := Colorize("[OK]", ColorGreen); got != "[OK]" {
		t.Errorf("Colorize after DisableColor = %q", got)
	}
}
