package dockerhelper

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
	"github.com/Besi97/cairn-backup/cli/internal/helperintent"
	"github.com/Besi97/cairn-backup/cli/internal/volume"
)

func TestRemoteContextSelection(t *testing.T) {
	for _, auto := range []bool{false, true} {
		t.Run(map[bool]string{false: "explicit", true: "auto"}[auto], func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("DOCKER_CONTEXT", "selected")
			t.Setenv("DOCKER_HOST", "unix:///other-daemon.sock")
			t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
			t.Setenv("TARGET_LOG", filepath.Join(dir, "selected"))
			t.Setenv("WRONG_LOG", filepath.Join(dir, "other"))
			t.Setenv("CONTAINER_ID", strings.Repeat("a", 64))
			script := `#!/bin/sh
if [ "$DOCKER_CONTEXT" != selected ] || [ "$1" = --host ]; then
  echo "$*" >> "$WRONG_LOG"; exit 3
fi
if [ "$1" = --context ]; then
  [ "$2" = selected ] || { echo "$*" >> "$WRONG_LOG"; exit 3; }
  shift 2
fi
echo "$*" >> "$TARGET_LOG"
case "$1" in
volume) exit 0 ;;
ps) echo "$CONTAINER_ID" ;;
inspect)
 case "$2" in
 --type) printf '[{"Id":"%s","Name":"/app","State":{"Running":true},"Mounts":[{"Type":"volume","Name":"data","Destination":"/data","RW":true}]}]' "$CONTAINER_ID" ;;
 --format)
  case "$3" in
   *ExitCode*) echo 'exited 0' ;;
   *Paused*) echo 'true false' ;;
   *) echo "$CONTAINER_ID true" ;;
  esac ;;
 esac ;;
start) [ "$2" = --attach ] && cat >/dev/null ;;
esac
exit 0
`
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			if _, err := volume.Discover(context.Background(), "data"); err != nil {
				t.Fatal(err)
			}
			// docker_exec also uses Docker's unmodified context selection.
			if err := exec.Command("docker", "exec", "app", "true").Run(); err != nil {
				t.Fatal(err)
			}
			store, err := helperintent.Open(filepath.Join(dir, "state"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			spec := Spec{Image: "image", Volume: "data", ConfigID: strings.Repeat("b", 64), Workflow: "job", IntentStore: store,
				AutoStop: auto, Remote: &RemotePaths{IdentityFile: "/identity", KnownHostsFile: "/known", PassphraseFile: "/pass", KeysDir: "/keys", SecurityDir: "/security", CacheDir: "/cache"},
				Request: Request{Args: []string{"create"}, Dir: "/cairn-volume", Access: borg.AccessOptions{SSH: true}}}
			if !auto {
				spec.StopContainers = []string{"app"}
			}
			var diagnostics bytes.Buffer
			result, err, cleanup := RunWithCleanup(context.Background(), spec, &diagnostics)
			if err != nil || cleanup != nil || result.Outcome != borg.Success {
				t.Fatalf("result %+v: %v %v %s", result, err, cleanup, diagnostics.String())
			}
			if _, err := os.Stat(filepath.Join(dir, "other")); !os.IsNotExist(err) {
				t.Fatalf("unexpected access to other daemon: %v", err)
			}
			log, err := os.ReadFile(filepath.Join(dir, "selected"))
			if err != nil {
				t.Fatal(err)
			}
			for _, operation := range []string{"volume inspect", "ps -aq", "exec app", "stop ", "create ", "start --attach", "rm --force", "start " + strings.Repeat("a", 64)} {
				if !strings.Contains(string(log), operation) {
					t.Errorf("missing %q in %s", operation, log)
				}
			}
		})
	}
}
