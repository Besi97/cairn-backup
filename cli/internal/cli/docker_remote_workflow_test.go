package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Besi97/cairn-backup/cli/internal/dockerhelper"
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

// Missing daemon paths model a filesystem that the client cannot see. The
// fake Docker CLI records the bind specifications and helper stdin separately.
func TestRemoteDockerCredentialBoundary(t *testing.T) {
	for _, mode := range []string{"literal", "file"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
			t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
			t.Setenv("DOCKER_CONTEXT", "remote")
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("DOCKER_TEST_LOG", filepath.Join(dir, "docker.log"))
			t.Setenv("DOCKER_TEST_INPUT", filepath.Join(dir, "input.json"))
			script := `#!/bin/sh
printf '%s\n' "$*" >> "$DOCKER_TEST_LOG"
if [ "$1" = --context ]; then [ "$2" = remote ] || exit 99; shift 2; fi
case "$1" in
  volume|create|rm) exit 0 ;;
  start) cat > "$DOCKER_TEST_INPUT" ;;
  inspect) echo 'exited 0' ;;
  *) exit 98 ;;
esac
`
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			clientIdentity := filepath.Join(dir, "client-identity")
			clientPassfile := filepath.Join(dir, "client-passphrase")
			const clientKey = "distinct-client-private-key"
			const clientSecret = "distinct-client-passphrase"
			for path, value := range map[string]string{clientIdentity: clientKey, clientPassfile: clientSecret} {
				if err := os.WriteFile(path, []byte(value), 0600); err != nil {
					t.Fatal(err)
				}
			}
			daemon := filepath.Join(dir, "not-visible-on-client")
			credential := fmt.Sprintf("passphrase: %q", clientSecret)
			if mode == "file" {
				credential = fmt.Sprintf("passphrase_file: %q", clientPassfile)
			}
			config := fmt.Sprintf(`version: 1
repositories:
  remote:
    location: "backup@example.net:repo"
    identity_file: %q
    %s
    docker_remote: {identity_file: %q, known_hosts_file: %q, passphrase_file: %q, keys_dir: %q, security_dir: %q, cache_dir: %q, uid: 1234, gid: 1235}
workflows:
  backup:
    stages:
      - tasks: [{type: docker_volume_backup, repository: remote, volume: data, image: cairn:test, archive_name: test}]
`, clientIdentity, credential, filepath.Join(daemon, "identity"), filepath.Join(daemon, "known"), filepath.Join(daemon, "pass"),
				filepath.Join(daemon, "keys"), filepath.Join(daemon, "security"), filepath.Join(daemon, "cache"))
			path := filepath.Join(dir, "config.yaml")
			if err := os.WriteFile(path, []byte(config), 0600); err != nil {
				t.Fatal(err)
			}
			var out, diagnostics bytes.Buffer
			if code := Run(t.Context(), []string{"workflow", "run", "backup", "--config", path}, &out, &diagnostics, "test"); code != 0 {
				t.Fatalf("workflow code=%d stdout=%s stderr=%s", code, &out, &diagnostics)
			}
			if _, err := os.Stat(daemon); !os.IsNotExist(err) {
				t.Fatalf("daemon paths unexpectedly exist on the client: %v", err)
			}
			log, err := os.ReadFile(filepath.Join(dir, "docker.log"))
			if err != nil {
				t.Fatal(err)
			}
			input, err := os.ReadFile(filepath.Join(dir, "input.json"))
			if err != nil {
				t.Fatal(err)
			}
			for _, forbidden := range []string{clientIdentity, clientPassfile, clientKey, clientSecret} {
				if bytes.Contains(log, []byte(forbidden)) || bytes.Contains(input, []byte(forbidden)) {
					t.Fatalf("client credential or its path reached Docker arguments or helper input: %q", forbidden)
				}
			}
			for _, mount := range []string{
				"src=" + filepath.Join(daemon, "identity") + ",dst=/cairn-credentials/identity,readonly",
				"src=" + filepath.Join(daemon, "known") + ",dst=/cairn-credentials/known_hosts,readonly",
				"src=" + filepath.Join(daemon, "pass") + ",dst=/cairn-credentials/passphrase,readonly",
				"src=" + filepath.Join(daemon, "keys") + ",dst=/cairn-state/keys,readonly",
				"src=" + filepath.Join(daemon, "security") + ",dst=/cairn-state/security",
				"src=" + filepath.Join(daemon, "cache") + ",dst=/cairn-state/cache",
			} {
				if !bytes.Contains(log, []byte(mount)) {
					t.Errorf("missing daemon-host mount %q", mount)
				}
			}
			// The expected six daemon paths, /etc/passwd, and the volume are
			// the only mounts; in particular, no parent of a client secret is
			// exposed through an extra broad bind mount.
			if got := strings.Count(string(log), "--mount "); got != 8 {
				t.Fatalf("unexpected number of helper mounts: %d\n%s", got, log)
			}
			var request dockerhelper.Request
			if err := json.Unmarshal(input, &request); err != nil {
				t.Fatalf("decode helper request: %v", err)
			}
			if !request.Access.SSH || request.Access.Passphrase != nil ||
				request.Access.IdentityFile != "/cairn-credentials/identity" ||
				request.Access.KnownHostsFile != "/cairn-credentials/known_hosts" ||
				request.Access.PassphraseFile != "/cairn-credentials/passphrase" ||
				bytes.Contains(input, []byte(daemon)) {
				t.Fatalf("unexpected helper credential mapping: %s", input)
			}
		})
	}
}
