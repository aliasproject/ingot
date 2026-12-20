// Package dockertest gives tests a fake docker binary, so code that goes
// through docker.Client can be tested without a Docker engine. Tests must
// never reach a real one: Ingot's names would touch a real setup.
package dockertest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aliasproject/ingot/internal/docker"
)

// script is the fake docker. Every call is appended to $DIR/calls, one line
// per call with the arguments separated by tabs. It answers:
//   - version: an empty JSON object, so the client counts the daemon up;
//   - ps: the lines of $DIR/ps (container names);
//   - volume ls: the lines of $DIR/volumes; volume inspect finds those;
//   - network inspect: not found;
//   - image inspect with a Labels format: $DIR/image-label;
//   - logs: $DIR/logs-<name> when there is one;
//   - any command listed in $DIR/fail: an error;
//   - run ... cat /state/<file> (docker.Client.ReadFileFromVolume): no such
//     file, as from an empty volume;
//   - inspect: $DIR/inspect-<name>.json when there is one, else a container in $DIR/ps, running when also in $DIR/running,
//     else "No such object", as for a missing container;
//   - run with $DIR/run-match among its arguments: $DIR/run-output;
//   - anything else: success with no output.
const script = `#!/bin/sh
dir=$(dirname "$0")
first=1
for a in "$@"; do
  if [ $first = 1 ]; then printf '%s' "$a" >> "$dir/calls"; first=0; else printf '\t%s' "$a" >> "$dir/calls"; fi
done
printf '\n' >> "$dir/calls"
if grep -qx "$1" "$dir/fail" 2>/dev/null; then echo "fake docker: $1 set to fail" >&2; exit 1; fi
case "$1" in
  version) echo '{}' ;;
  ps) cat "$dir/ps" 2>/dev/null ;;
  logs) for last; do :; done; cat "$dir/logs-$last" 2>/dev/null ;;
  volume)
    case "$2" in
      ls) cat "$dir/volumes" 2>/dev/null ;;
      inspect) grep -qx "$3" "$dir/volumes" 2>/dev/null || { echo "Error: no such volume: $3" >&2; exit 1; } ;;
    esac ;;
  network) if [ "$2" = inspect ]; then echo "Error: network $3 not found" >&2; exit 1; fi ;;
  image)
    case "$*" in
      *Labels*) cat "$dir/image-label" 2>/dev/null ;;
      *) echo sha256:fake ;;
    esac ;;
  run)
    if [ -f "$dir/run-match" ]; then
      match=$(cat "$dir/run-match")
      case "$*" in *"$match"*) cat "$dir/run-output"; exit 0 ;; esac
    fi
    # Volumes start empty: reading a file from one finds nothing.
    case "$*" in *" cat /state/"*) echo "cat: can't open: No such file or directory" >&2; exit 1 ;; esac ;;
  inspect)
    if [ -f "$dir/inspect-$2.json" ]; then cat "$dir/inspect-$2.json"; exit 0; fi
    if grep -qx "$2" "$dir/running" 2>/dev/null; then state=running
    elif grep -qx "$2" "$dir/ps" 2>/dev/null; then state=exited
    else echo "Error: No such object: $2" >&2; exit 1; fi
    printf '[{"Id":"%s","Name":"/%s","Config":{"Labels":{}},"State":{"Status":"%s","Running":%s}}]\n' "$2" "$2" "$state" "$([ $state = running ] && echo true || echo false)" ;;
esac
exit 0
`

// Fake is a fake docker binary and what it was asked to do.
type Fake struct {
	dir string
	t   *testing.T
}

// New writes a fake docker into a temporary folder and returns a client
// that runs it.
func New(t *testing.T) (*docker.Client, *Fake) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "docker")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return docker.NewClientAt(path), &Fake{dir: dir, t: t}
}

func (f *Fake) write(name string, lines []string) {
	f.t.Helper()
	content := strings.Join(lines, "\n")
	if len(lines) > 0 {
		content += "\n"
	}
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// SetContainers sets the names `docker ps` lists.
func (f *Fake) SetContainers(names ...string) { f.write("ps", names) }

// SetRunning sets which of the listed containers are running.
func (f *Fake) SetRunning(names ...string) { f.write("running", names) }

// SetInspect sets what `docker inspect <name>` prints, for a container
// that needs labels, an image or ports.
func (f *Fake) SetInspect(name, json string) { f.write("inspect-"+name+".json", []string{json}) }

// SetRunOutput sets what `docker run` prints when its arguments contain
// match, such as part of a script run in a throwaway container.
func (f *Fake) SetRunOutput(match, output string) {
	f.write("run-match", []string{match})
	f.write("run-output", []string{output})
}

// SetLogs sets what `docker logs <name>` prints.
func (f *Fake) SetLogs(name, text string) { f.write("logs-"+name, []string{text}) }

// FailCommands makes these docker commands (the first argument, such as
// "compose") fail.
func (f *Fake) FailCommands(commands ...string) { f.write("fail", commands) }

// SetVolumes sets the names `docker volume ls` lists.
func (f *Fake) SetVolumes(names ...string) { f.write("volumes", names) }

// SetImageLabel sets what `docker image inspect` prints for a label.
func (f *Fake) SetImageLabel(value string) { f.write("image-label", []string{value}) }

// Calls returns every call so far, each as its arguments; `docker version`
// checks are left out.
func (f *Fake) Calls() [][]string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.dir, "calls"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		f.t.Fatal(err)
	}
	var calls [][]string
	for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
		args := strings.Split(line, "\t")
		if len(args) > 0 && args[0] == "version" {
			continue
		}
		calls = append(calls, args)
	}
	return calls
}
