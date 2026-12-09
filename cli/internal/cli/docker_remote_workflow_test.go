package cli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise the public commands and workflow dispatch together, rather than
// invoking docker exec or the helper directly.
func TestRemoteDockerWorkflowEndpoint(t *testing.T) {
	for _, auto := range []bool{false, true} {
		t.Run(map[bool]string{false: "explicit", true: "auto"}[auto], func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
			t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
			t.Setenv("DOCKER_CONTEXT", "selected")
			t.Setenv("DOCKER_HOST", "unix:///wrong-daemon.sock")
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("DOCKER_TEST_LOG", filepath.Join(dir, "docker.log"))
			id := strings.Repeat("a", 64)
			script := fmt.Sprintf(`#!/bin/sh
[ "$DOCKER_CONTEXT" = selected ] && [ "$DOCKER_HOST" = unix:///wrong-daemon.sock ] && [ "$1" != --host ] || exit 99
if [ "$1" = --context ]; then [ "$2" = selected ] || exit 99; shift 2; fi
printf '%%s\n' "$*" >> "$DOCKER_TEST_LOG"
case "$1" in
  volume|create|rm|stop|exec) exit 0 ;;
  ps) echo '%s' ;;
  inspect)
    case "$2" in
      --type) printf '[{"Id":"%s","Name":"/app","State":{"Status":"running","Running":true},"Mounts":[{"Type":"volume","Name":"data","Destination":"/data","RW":true}]}]' ;;
      --format) case "$3" in *ExitCode*) echo 'exited 0';; *Paused*) echo 'true false';; *) echo '%s true';; esac ;;
    esac ;;
  start) if [ "$2" = --attach ]; then cat >/dev/null; fi ;;
  *) exit 98 ;;
esac
`, id, id, id)
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			stop := "stop_containers: [app]"
			if auto {
				stop = "auto_stop: true"
			}
			config := fmt.Sprintf(`version: 1
repositories:
  remote:
    location: "backup@example.net:repo"
    docker_remote: {identity_file: /identity, known_hosts_file: /known, passphrase_file: /pass, keys_dir: /keys, security_dir: /security, cache_dir: /cache, uid: 1000, gid: 1000}
workflows:
  backup:
    stages:
      - tasks: [{type: docker_exec, container: app, program: /bin/true}]
      - tasks: [{type: docker_volume_backup, repository: remote, volume: data, image: cairn:test, archive_name: test, %s}]
`, stop)
			path := filepath.Join(dir, "config.yaml")
			if err := os.WriteFile(path, []byte(config), 0600); err != nil {
				t.Fatal(err)
			}
			var out, diagnostics bytes.Buffer
			if code := Run(t.Context(), []string{"volume", "consumers", "data"}, &out, &diagnostics, "test"); code != 0 || !strings.Contains(out.String(), "app\trunning\tread-write\t/data") {
				t.Fatalf("discovery code=%d stdout=%s stderr=%s", code, &out, &diagnostics)
			}
			out.Reset()
			diagnostics.Reset()
			if code := Run(t.Context(), []string{"workflow", "run", "backup", "--config", path}, &out, &diagnostics, "test"); code != 0 {
				t.Fatalf("workflow code=%d stdout=%s stderr=%s", code, &out, &diagnostics)
			}
			log, err := os.ReadFile(filepath.Join(dir, "docker.log"))
			if err != nil {
				t.Fatal(err)
			}
			for _, operation := range []string{"volume inspect data", "ps -aq", "exec app /bin/true", "stop ", "create ", "start --attach", "rm --force", "start " + id} {
				if !strings.Contains(string(log), operation) {
					t.Errorf("missing %q in %s", operation, log)
				}
			}
		})
	}
}
