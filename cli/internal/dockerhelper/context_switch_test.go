package dockerhelper

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
	"github.com/Besi97/cairn-backup/cli/internal/helperintent"
)

func TestContextSwitchRetainsOriginalDaemonAndRecord(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("TEST_DIR", dir)
	t.Setenv("FAIL_CREATE", "1")
	t.Setenv("CONTAINER_ID", strings.Repeat("a", 64))
	if err := os.WriteFile(filepath.Join(dir, "current"), []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
if [ "$1" = context ] && [ "$2" = show ]; then cat "$TEST_DIR/current"; exit 0; fi
if [ "$1" = --context ]; then daemon="$2"; shift 2; else daemon="$(cat "$TEST_DIR/current")"; fi
echo "$*" >> "$TEST_DIR/$daemon.log"
case "$1" in
 volume) : ;;
 ps) echo switched > "$TEST_DIR/current"; echo "$CONTAINER_ID" ;;
 inspect)
  case "$2" in
   --type) printf '[{"Id":"%s","Name":"/app","State":{"Running":true},"Mounts":[{"Type":"volume","Name":"data","Destination":"/data","RW":true}]}]' "$CONTAINER_ID" ;;
   --format) case "$3" in *Paused*) echo 'true false' ;; *ExitCode*) echo 'exited 0' ;; *) echo "$CONTAINER_ID true" ;; esac ;;
  esac ;;
 create) if [ "$FAIL_CREATE" = 1 ]; then echo 'private /daemon/pass' >&2; exit 1; fi ;;
 start) [ "$2" = --attach ] && cat >/dev/null ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	store, err := helperintent.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	spec := Spec{Image: "image", Volume: "data", ConfigID: strings.Repeat("b", 64), Workflow: "job", IntentStore: store,
		AutoStop: true, Remote: &RemotePaths{IdentityFile: "/identity", KnownHostsFile: "/known", PassphraseFile: "/daemon/pass", KeysDir: "/keys", SecurityDir: "/security", CacheDir: "/cache"},
		Request: Request{Args: []string{"create"}, Dir: "/cairn-volume", Access: borg.AccessOptions{SSH: true}}}
	var diagnostics bytes.Buffer
	_, runErr, _ := RunWithCleanup(context.Background(), spec, &diagnostics)
	if runErr == nil || strings.Contains(diagnostics.String(), "/daemon/pass") {
		t.Fatalf("result: %v diagnostics %q", runErr, diagnostics.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "switched.log")); !os.IsNotExist(err) {
		t.Fatalf("Docker contacted switched context: %v", err)
	}
	files, err := filepath.Glob(filepath.Join(dir, "state", "cairn-helper-intents", "*.intent"))
	if err != nil || len(files) != 1 {
		t.Fatalf("markers %v: %v", files, err)
	}
	record, err := os.ReadFile(files[0])
	if err != nil || !bytes.Contains(record, []byte(`"docker_context":"original"`)) {
		t.Fatalf("marker %s: %v", record, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "current"), []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAIL_CREATE", "0")
	store2, err := helperintent.Open(filepath.Join(dir, "state2"))
	if err != nil {
		t.Fatal(err)
	}
	defer store2.Close()
	spec.IntentStore = store2
	result, runErr, cleanup := RunWithCleanup(context.Background(), spec, &diagnostics)
	if runErr != nil || cleanup != nil || result.Outcome != borg.Success {
		t.Fatalf("successful run: %+v %v %v", result, runErr, cleanup)
	}
	if _, err := os.Stat(filepath.Join(dir, "switched.log")); !os.IsNotExist(err) {
		t.Fatalf("cleanup contacted switched context: %v", err)
	}
	log, err := os.ReadFile(filepath.Join(dir, "original.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"stop ", "create ", "start --attach", "rm --force", "start " + strings.Repeat("a", 64)} {
		if !strings.Contains(string(log), op) {
			t.Errorf("missing %q in %s", op, log)
		}
	}
}
