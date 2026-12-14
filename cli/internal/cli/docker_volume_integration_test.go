package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Besi97/cairn-backup/cli/internal/cancellation"
	"github.com/Besi97/cairn-backup/cli/internal/dockerhelper"
	"github.com/Besi97/cairn-backup/cli/internal/history"
	"github.com/Besi97/cairn-backup/cli/internal/lifecycle"
)

func TestDockerTaskCleanupFailureHistory(t *testing.T) {
	for _, mode := range []string{"restart", "clear", "remove", "remove-no-stops"} {
		t.Run(mode, func(t *testing.T) {
			base := t.TempDir()
			t.Setenv("HOME", base)
			t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
			t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
			t.Setenv("XDG_RUNTIME_DIR", "")
			t.Setenv("DOCKER_HOST", "unix:///test.sock")
			t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "1")
			t.Setenv("PATH", base+":"+os.Getenv("PATH"))
			t.Setenv("TEST_MODE", mode)
			t.Setenv("TEST_STATE", filepath.Join(base, "state", "cairn-helper-intents"))
			id := strings.Repeat("a", 64)
			script := fmt.Sprintf(`#!/bin/sh
case "$3" in
  inspect) if [ "$4" = --type ]; then echo '%s true false'; else echo 'exited 0'; fi ;;
  start)
    if [ "$4" = '%s' ]; then
      [ "$TEST_MODE" = restart ] && exit 1
      echo "unexpected restart" >&2
    fi
    cat >/dev/null ;;
  rm)
    case "$TEST_MODE" in
      remove|remove-no-stops) exit 1 ;;
      clear)
        for marker in "$TEST_STATE"/*.intent; do
          rm "$marker" && mkdir "$marker" && touch "$marker/keep" || exit 3
        done ;;
    esac ;;
esac
exit 0
`, id, id)
			if err := os.WriteFile(filepath.Join(base, "docker"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(base, "repo"), 0700); err != nil {
				t.Fatal(err)
			}
			config := `version: 1
repositories:
  local: {location: ./repo}
workflows:
  backup:
    finally: [{type: docker_restart_stopped}]
    stages:
      - tasks: [{type: docker_stop, containers: [app]}]
      - tasks:
          - {type: docker_volume_backup, repository: local, volume: data, image: cairn:test, archive_name: test}
      - tasks:
          - {type: command, program: /bin/true}
`
			if mode == "remove-no-stops" {
				config = strings.Replace(config, "    finally: [{type: docker_restart_stopped}]\n", "", 1)
				config = strings.Replace(config, "      - tasks: [{type: docker_stop, containers: [app]}]\n", "", 1)
			}
			path := filepath.Join(base, "config.yaml")
			if err := os.WriteFile(path, []byte(config), 0600); err != nil {
				t.Fatal(err)
			}
			var events []lifecycle.Event
			ctx := lifecycle.WithObserver(t.Context(), func(e lifecycle.Event) error { events = append(events, e); return nil })
			var stdout, stderr bytes.Buffer
			if code := Run(ctx, []string{"workflow", "run", "backup", "--config", path}, &stdout, &stderr, "test"); code == 0 {
				t.Fatalf("cleanup failure reported as success: %s", &stderr)
			}
			if strings.Contains(stderr.String(), "unexpected restart") {
				t.Fatalf("restart issued with outstanding helper marker: %s", &stderr)
			}
			store, err := history.OpenReadOnly()
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			runs, err := store.List()
			wantOutcome := lifecycle.Failure
			var successes, skipped, taskFailures, cleanupFailures, cleanupSkips uint64 = 2, 1, 1, 0, 1
			switch mode {
			case "restart":
				wantOutcome, successes, skipped, taskFailures, cleanupFailures, cleanupSkips = lifecycle.Success, 3, 0, 0, 1, 0
			case "remove-no-stops":
				successes, cleanupSkips = 1, 0
			case "clear":
				cleanupFailures, cleanupSkips = 1, 0
			}
			if err != nil || len(runs) != 1 || runs[0].Outcome != wantOutcome || runs[0].TaskCleanupFailures != taskFailures ||
				runs[0].Tasks.Success != successes || runs[0].Tasks.Skipped != skipped || runs[0].Cleanup.Failure != cleanupFailures ||
				runs[0].Cleanup.Skipped != cleanupSkips || runs[0].Partial {
				t.Fatalf("history %+v: %v, events %+v", runs, err, events)
			}
		})
	}
}

func TestDockerVolumeInspectCancellationReportsIntentError(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	t.Setenv("TEST_STATE", filepath.Join(base, "state", "cairn-helper-intents"))
	t.Setenv("DOCKER_HOST", "unix:///test.sock")
	t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "1")
	t.Setenv("PATH", base+":"+os.Getenv("PATH"))
	script := `#!/bin/sh
if [ "$3" != volume ]; then exit 2; fi
for marker in "$TEST_STATE"/*.intent; do
  rm "$marker" && mkdir "$marker" && touch "$marker/keep" || exit 3
done
printf 'INSPECT-READY\n' >&2
exec sleep 30
`
	if err := os.WriteFile(filepath.Join(base, "docker"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(base, "repo"), 0700); err != nil {
		t.Fatal(err)
	}
	config := `version: 1
repositories:
  local: {location: ./repo}
workflows:
  backup:
    stages:
      - tasks:
          - {type: docker_volume_backup, repository: local, volume: app-data, image: cairn:test, archive_name: test}
`
	path := filepath.Join(base, "config.yaml")
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	var stdout, stderr bytes.Buffer
	code := Run(ctx, []string{"workflow", "run", "backup", "--config", path}, &stdout,
		cancelOnText{&stderr, "INSPECT-READY", func() { cancel(cancellation.Signal(syscall.SIGINT)) }}, "test")
	if code != 130 || !strings.Contains(stderr.String(), "Interrupted:") || !strings.Contains(stderr.String(), "remove Docker intent") {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, &stdout, &stderr)
	}
	stdout.Reset()
	stderr.Reset()
	code = Run(t.Context(), []string{"workflow", "run", "backup", "--config", path}, &stdout, &stderr, "test")
	if code == 0 || !strings.Contains(stderr.String(), "manual recovery required") {
		t.Fatalf("intent did not block restart: code=%d stderr=%q", code, &stderr)
	}
}

func TestDockerVolumeWorkflowDispatch(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	t.Setenv("DOCKER_HOST", "unix:///test.sock")
	t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "1")
	t.Setenv("PATH", base+":"+os.Getenv("PATH"))
	script := `#!/bin/sh
case "$3" in
  volume|create|rm) exit 0 ;;
  start) cat >/dev/null; exit 0 ;;
  inspect) echo "exited 0"; exit 0 ;;
esac
exit 2
`
	if err := os.WriteFile(filepath.Join(base, "docker"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(base, "repo"), 0700); err != nil {
		t.Fatal(err)
	}
	config := `version: 1
repositories:
  local: {location: ./repo}
workflows:
  backup:
    stages:
      - tasks:
          - {type: docker_volume_backup, repository: local, volume: app-data, image: cairn:test, archive_name: test}
`
	path := filepath.Join(base, "config.yaml")
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := Run(t.Context(), []string{"workflow", "run", "backup", "--config", path}, &stdout, &stderr, "test"); code != 0 {
		t.Fatalf("workflow exit %d: %s %s", code, &stdout, &stderr)
	}
}

func TestAmbiguousDockerCreateBlocksCleanup(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	t.Setenv("DOCKER_HOST", "unix:///test.sock")
	t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "1")
	t.Setenv("PATH", base+":"+os.Getenv("PATH"))
	script := "#!/bin/sh\ncase \"$3\" in volume) exit 0;; create) exit 1;; esac\nexit 1\n"
	if err := os.WriteFile(filepath.Join(base, "docker"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(base, "repo"), 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(base, "cleanup-ran")
	config := fmt.Sprintf(`version: 1
repositories:
  local: {location: ./repo}
workflows:
  backup:
    finally:
      - {type: command, program: touch, args: [%q]}
    stages:
      - tasks:
          - {type: docker_volume_backup, repository: local, volume: a, image: cairn:test, archive_name: test}
`, marker)
	path := filepath.Join(base, "config.yaml")
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	var out, diagnostics bytes.Buffer
	if code := Run(t.Context(), []string{"workflow", "run", "backup", "--config", path}, &out, &diagnostics, "test"); code == 0 {
		t.Fatal("ambiguous creation succeeded")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("cleanup ran: %v", err)
	}
	out.Reset()
	diagnostics.Reset()
	if code := Run(t.Context(), []string{"workflow", "run", "backup", "--config", path}, &out, &diagnostics, "test"); code == 0 || !strings.Contains(diagnostics.String(), "manual recovery required") {
		t.Fatalf("marker did not block restart: %d %s", code, &diagnostics)
	}
}

// Set CAIRN_DOCKER_TEST_IMAGE to a locally built image of this checkout.
// The daemon and test process must share the host filesystem and Unix socket.
func TestDockerVolumeBackupRestore(t *testing.T) {
	testDockerBackupRestore(t, false)
}

func TestDockerBindBackupRestore(t *testing.T) {
	testDockerBackupRestore(t, true)
}

func TestParallelDockerBackups(t *testing.T) {
	image := os.Getenv("CAIRN_DOCKER_TEST_IMAGE")
	if image == "" {
		if os.Getenv("CAIRN_DOCKER_TEST_REQUIRED") == "1" {
			t.Fatal("CAIRN_DOCKER_TEST_IMAGE must be set in the Docker integration job")
		}
		t.Skip("set CAIRN_DOCKER_TEST_IMAGE for the local Docker/Borg integration test")
	}
	if host := os.Getenv("DOCKER_HOST"); host != "" && !strings.HasPrefix(host, "unix:///") {
		t.Fatal("integration test requires a local Unix-socket daemon")
	}
	realDocker, err := exec.LookPath("docker")
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"restore", "cancel-with-removal-failure"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
			defer cancel()
			docker := func(args ...string) string {
				t.Helper()
				out, err := exec.CommandContext(ctx, realDocker, args...).CombinedOutput()
				if err != nil {
					t.Fatalf("docker %v: %v\n%s", args, err, out)
				}
				return string(out)
			}
			write := func(path, data string, mode os.FileMode) {
				t.Helper()
				if err := os.WriteFile(path, []byte(data), mode); err != nil {
					t.Fatal(err)
				}
			}
			base := t.TempDir()
			t.Setenv("HOME", base)
			t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
			t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
			t.Setenv("XDG_RUNTIME_DIR", "")
			t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "1")
			passphrase := filepath.Join(base, "passphrase")
			write(passphrase, "test secret\n", 0600)

			suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
			uid := fmt.Sprintf("%d:%d", os.Geteuid(), os.Getegid())
			runBorg := func(options []string, mount string, args ...string) string {
				t.Helper()
				cmd := append([]string{"run"}, options...)
				cmd = append(cmd, "--user", uid, "--env", "HOME=/tmp", "--env", "USER=cairn-test",
					"--env", "BORG_PASSPHRASE=test secret", "--mount", mount, "--entrypoint", "borg", image)
				return docker(append(cmd, args...)...)
			}
			type backup struct {
				key, repo, volume, lock, mount string
			}
			backups := make([]backup, 0, 2)
			yaml := "version: 1\nrepositories:\n"
			for _, key := range []string{"first", "second"} {
				b := backup{key: key, repo: filepath.Join(base, key), volume: "cairn-219-volume-" + suffix + "-" + key, lock: "cairn-219-lock-" + suffix + "-" + key}
				if err := os.Mkdir(b.repo, 0700); err != nil {
					t.Fatal(err)
				}
				mount, err := (dockerhelper.Mount{Source: b.repo, Destination: b.repo}).Argument()
				if err != nil {
					t.Fatal(err)
				}
				b.mount = mount
				docker("volume", "create", b.volume)
				t.Cleanup(func() { exec.Command(realDocker, "volume", "rm", b.volume).Run() })
				docker("run", "--rm", "--mount", "type=volume,src="+b.volume+",dst=/data", "alpine:3.22",
					"sh", "-c", `printf '%s' "$1" > /data/payload`, "sh", key)
				runBorg([]string{"--rm"}, b.mount, "init", "--encryption=repokey", b.repo)
				runBorg([]string{"-d", "--name", b.lock}, b.mount, "with-lock", b.repo, "sh", "-c",
					`touch "$1/ready"; while [ ! -e "$1/release" ]; do sleep 0.1; done`, "sh", b.repo)
				t.Cleanup(func() { exec.Command(realDocker, "rm", "-f", b.lock).Run() })
				backups = append(backups, b)
				yaml += fmt.Sprintf("  %s: {location: %q, passphrase_file: %q}\n", key, b.repo, passphrase)
			}
			yaml += "workflows:\n  backup:\n    cron: '@daily'\n    stages:\n      - tasks:\n"
			app := "cairn-220-app-" + suffix
			appArgs := []string{"run", "-d", "--name", app, "--stop-timeout", "1"}
			for i, b := range backups {
				appArgs = append(appArgs, "--mount", fmt.Sprintf("type=volume,src=%s,dst=/data%d", b.volume, i))
			}
			appID := strings.TrimSpace(docker(append(appArgs, "alpine:3.22", "sleep", "3600")...))
			t.Cleanup(func() { exec.Command(realDocker, "rm", "-f", app).Run() })
			yaml += fmt.Sprintf("          - {type: docker_stop, containers: [%q]}\n      - tasks:\n", app)
			for _, b := range backups {
				yaml += fmt.Sprintf("          - {type: docker_volume_backup, repository: %s, volume: %q, image: %q, archive_name: test, lock_wait: 120}\n", b.key, b.volume, image)
				for {
					if _, err := os.Stat(filepath.Join(b.repo, "ready")); err == nil {
						break
					}
					select {
					case <-ctx.Done():
						t.Fatalf("Borg did not obtain the lock for %s", b.key)
					case <-time.After(100 * time.Millisecond):
					}
				}
			}
			yaml += "    finally: [{type: docker_restart_stopped}]\n"
			path := filepath.Join(base, "config.yaml")
			write(path, yaml, 0600)
			markerPaths := func() []string {
				files, err := filepath.Glob(filepath.Join(base, "state", "cairn-helper-intents", "*.intent"))
				if err != nil {
					t.Fatal(err)
				}
				return files
			}
			intentFiles := func() map[string]string {
				files := markerPaths()
				helpers := make(map[string]string, len(files))
				for _, file := range files {
					if raw, err := os.ReadFile(file); err == nil && strings.HasPrefix(string(raw), "cairn-helper-") {
						helpers[strings.TrimSpace(string(raw))] = file
					}
				}
				return helpers
			}
			t.Cleanup(func() {
				for name := range intentFiles() {
					exec.Command(realDocker, "rm", "-f", name).Run()
				}
			})
			// Only one named helper's removal is intercepted; all other calls
			// go to the real daemon. The name is selected once both are live.
			failRemoval := filepath.Join(base, "fail-removal")
			appCalls := filepath.Join(base, "app-calls")
			helperNames := filepath.Join(base, "helper-names")
			stopLedgers := func() []string {
				files, err := filepath.Glob(filepath.Join(base, "state", "cairn-helper-intents", "*.stops"))
				if err != nil {
					t.Fatal(err)
				}
				return files
			}
			write(filepath.Join(base, "docker"), fmt.Sprintf(`#!/bin/sh
if [ "$3" = rm ] && [ "$5" = "$(cat %q 2>/dev/null)" ]; then
    exit 1
fi
if [ "$4" = %q ]; then
    case "$3" in
        stop) echo stop >> %q ;;
        start)
            [ -s %q ] || exit 90
            while read -r name; do
                live=$(%q ps -aq --filter "name=^/$name$") || exit 90
                [ -z "$live" ] || exit 90
            done < %q
            echo start >> %q ;;
    esac
fi
exec %q "$@"
`, failRemoval, appID, appCalls, helperNames, realDocker, helperNames, appCalls, realDocker), 0700)
			t.Setenv("PATH", base+":"+os.Getenv("PATH"))

			runCtx, stop := context.WithCancelCause(ctx)
			args := []string{"workflow", "run", "backup", "--config", path}
			var out, diagnostics bytes.Buffer
			var code int
			done := make(chan struct{})
			go func() {
				defer close(done)
				code = Run(runCtx, args, &out, &diagnostics, "test")
			}()
			defer func() { stop(nil); <-done }()
			var helpers []string
			for {
				helpers = helpers[:0]
				for name := range intentFiles() {
					helpers = append(helpers, name)
				}
				if len(helpers) == 2 {
					inspect := append([]string{"inspect", "--format", "{{.State.Running}}"}, helpers...)
					status, err := exec.CommandContext(ctx, realDocker, inspect...).Output()
					if err == nil && string(status) == "true\ntrue\n" {
						break
					}
				}
				select {
				case <-done:
					t.Fatalf("workflow exited before two helpers were live: code=%d, %s", code, &diagnostics)
				case <-ctx.Done():
					t.Fatal("did not observe both Docker helpers running concurrently")
				case <-time.After(100 * time.Millisecond):
				}
			}

			if got := strings.TrimSpace(docker("inspect", "--format", "{{.State.Running}}", app)); got != "false" || len(stopLedgers()) != 1 {
				t.Fatalf("both helpers must run while the app is stopped and recorded: running=%s", got)
			}
			write(helperNames, strings.Join(helpers, "\n")+"\n", 0600)
			wantCalls, wantRunning, wantLedgers := "stop\nstart\n", "true", 0
			if scenario == "restore" {
				for _, b := range backups {
					write(filepath.Join(b.repo, "release"), "", 0600)
					if got := strings.TrimSpace(docker("wait", b.lock)); got != "0" {
						t.Fatalf("%s lock holder exited %s", b.key, got)
					}
				}
				<-done
				if code != 0 {
					t.Fatalf("parallel workflow exit %d: %s", code, &diagnostics)
				}
				for _, b := range backups {
					got := runBorg([]string{"--rm"}, b.mount, "extract", "--stdout", b.repo+"::test", "payload")
					if got != b.key {
						t.Fatalf("%s repository restored %q", b.key, got)
					}
				}
			} else {
				wantCalls, wantRunning, wantLedgers = "stop\n", "false", 1
				write(failRemoval, helpers[0], 0600)
				stop(cancellation.Signal(syscall.SIGINT))
				<-done
				if code != 130 || !strings.Contains(diagnostics.String(), "remove Docker helper") ||
					strings.Count(diagnostics.String(), "Check Docker and the records in cairn-helper-intents") != 1 {
					t.Fatalf("cancelled workflow exit %d: %s", code, &diagnostics)
				}
				if files := intentFiles(); len(markerPaths()) != 1 || files[helpers[0]] == "" {
					t.Fatalf("expected only the uncertain helper's marker: %v", files)
				}
				docker("inspect", helpers[0])
				for _, entry := range []struct {
					args  []string
					guard string
				}{{args, "workflow helper safety check"}, {[]string{"agent", "run", "--config", path}, "agent helper safety check"}} {
					guardCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
					out.Reset()
					diagnostics.Reset()
					got := Run(guardCtx, entry.args, &out, &diagnostics, "test")
					cancel()
					if got == 0 || !strings.Contains(diagnostics.String(), entry.guard) {
						t.Fatalf("missing %q: code=%d, %s", entry.guard, got, &diagnostics)
					}
				}
				helpers = helpers[1:]
			}
			if calls, err := os.ReadFile(appCalls); err != nil || string(calls) != wantCalls {
				t.Fatalf("app calls = %q (%v), want %q", calls, err, wantCalls)
			}
			if got := strings.TrimSpace(docker("inspect", "--format", "{{.State.Running}}", app)); got != wantRunning || len(stopLedgers()) != wantLedgers {
				t.Fatalf("app running=%s, want %s; stop ledgers=%v", got, wantRunning, stopLedgers())
			}
			for _, name := range helpers {
				if got := strings.TrimSpace(docker("ps", "-a", "--filter", "name=^/"+name+"$", "--format", "{{.Names}}")); got != "" {
					t.Fatalf("helper still exists: %s", got)
				}
			}
			if files := markerPaths(); scenario == "restore" && len(files) != 0 {
				t.Fatalf("successful workflow retained helper markers: %v", files)
			}
		})
	}
}

func testDockerBackupRestore(t *testing.T, bind bool) {
	image := os.Getenv("CAIRN_DOCKER_TEST_IMAGE")
	if image == "" {
		if os.Getenv("CAIRN_DOCKER_TEST_REQUIRED") == "1" {
			t.Fatal("CAIRN_DOCKER_TEST_IMAGE must be set in the Docker integration job")
		}
		t.Skip("set CAIRN_DOCKER_TEST_IMAGE for the local Docker/Borg integration test")
	}
	host := os.Getenv("DOCKER_HOST")
	if host != "" && !strings.HasPrefix(host, "unix:///") {
		t.Fatal("integration test requires a local Unix-socket daemon")
	}
	t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "1")
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	docker := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	base := t.TempDir()
	source, restored := "cairn-193-source-"+suffix, "cairn-193-restore-"+suffix
	sourceMount := func(path string) string { return "type=volume,src=" + path + ",dst=/data" }
	selector := "volume"
	if bind {
		source = filepath.Join(base, `source"quoted`)
		if nestedSource := os.Getenv("CAIRN_DOCKER_TEST_NESTED_SOURCE"); nestedSource != "" {
			source = nestedSource
		}
		if err := os.MkdirAll(filepath.Join(source, "nested"), 0755); err != nil {
			t.Fatal(err)
		}
		sourceMount = func(path string) string {
			value, err := (dockerhelper.Mount{Source: path, Destination: "/data"}).Argument()
			if err != nil {
				t.Fatal(err)
			}
			return value
		}
		selector = "bind_source"
	} else {
		docker("volume", "create", source)
		t.Cleanup(func() { exec.Command("docker", "volume", "rm", source).Run() })
	}
	docker("volume", "create", restored)
	t.Cleanup(func() { exec.Command("docker", "volume", "rm", restored).Run() })
	docker("run", "--rm", "--mount", sourceMount(source), "alpine:3.22", "sh", "-c", "printf 'volume contents\\n' > /data/payload; ln -s payload /data/link")
	docker("run", "--rm", "--mount", "type=volume,src="+restored+",dst=/data", "alpine:3.22", "chmod", "777", "/data")
	app, worker, stopped := "cairn-196-app-"+suffix, "cairn-196-worker-"+suffix, "cairn-196-stopped-"+suffix
	for _, name := range []string{app, worker, stopped} {
		mountPath := source
		if bind && name == app {
			mountPath = filepath.Dir(source) // Parent source overlaps the selected directory.
		}
		if bind && name == worker {
			mountPath = filepath.Join(source, "nested") // Child source overlaps too.
		}
		mountSpec := sourceMount(mountPath)
		if name == worker {
			mountSpec += ",readonly"
		}
		docker("create", "--name", name, "--mount", mountSpec, "alpine:3.22", "sleep", "3600")
		t.Cleanup(func() { exec.Command("docker", "rm", "-f", name).Run() })
	}
	docker("start", app, worker)
	paused := "cairn-197-paused-" + suffix
	docker("run", "-d", "--name", paused, "--mount", sourceMount(source)+",readonly", "alpine:3.22", "sleep", "3600")
	t.Cleanup(func() {
		exec.Command("docker", "unpause", paused).Run()
		exec.Command("docker", "rm", "-f", paused).Run()
	})
	docker("pause", paused)
	assertPaused := func() {
		t.Helper()
		if got := strings.TrimSpace(docker("inspect", "--format", "{{.State.Running}} {{.State.Paused}}", paused)); got != "true true" {
			t.Fatalf("paused consumer changed state: %s", got)
		}
	}
	unrelated := "cairn-197-unrelated-" + suffix
	unrelatedArgs := []string{"run", "-d", "--name", unrelated}
	if bind {
		if err := os.Mkdir(source+"-sibling", 0755); err != nil {
			t.Fatal(err)
		}
		unrelatedArgs = append(unrelatedArgs, "--mount", sourceMount(source+"-sibling"))
	}
	docker(append(unrelatedArgs, "alpine:3.22", "sleep", "3600")...)
	t.Cleanup(func() { exec.Command("docker", "rm", "-f", unrelated).Run() })
	t.Setenv("HOME", base)
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	repoName, passphraseName := "repo", "passphrase"
	if bind {
		repoName, passphraseName = `repo"quoted`, `passphrase"quoted`
		t.Setenv("BORG_KEYS_DIR", filepath.Join(base, `keys"quoted`))
		t.Setenv("BORG_SECURITY_DIR", filepath.Join(base, `security"quoted`))
		t.Setenv("BORG_CACHE_DIR", filepath.Join(base, `cache"quoted`))
	}
	repo := filepath.Join(base, repoName)
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, passphraseName), []byte("test secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	uid := fmt.Sprintf("%d:%d", os.Geteuid(), os.Getegid())
	mount, err := (dockerhelper.Mount{Source: repo, Destination: "/repo"}).Argument()
	if err != nil {
		t.Fatal(err)
	}
	docker("run", "--rm", "--user", uid, "--env", "HOME=/tmp", "--env", "BORG_PASSPHRASE=test secret", "--mount", mount, "--entrypoint", "borg", image, "init", "--encryption=repokey", "/repo")
	explicitStop := fmt.Sprintf("containers: [%q, %q, %q]", app, worker, stopped)
	config := fmt.Sprintf(`version: 1
repositories:
  local: {location: ./repo, passphrase_file: ./passphrase}
workflows:
  backup:
    finally: [{type: docker_restart_stopped}]
    stages:
      - tasks: [{type: docker_stop, %s}]
      - tasks: [{type: docker_volume_backup, repository: local, %s: %q, image: %q, archive_name: test}]
`, explicitStop, selector, source, image)
	if bind {
		config = strings.Replace(config, "location: ./repo, passphrase_file: ./passphrase", fmt.Sprintf("location: %q, passphrase_file: %q", repo, filepath.Join(base, passphraseName)), 1)
	}
	path := filepath.Join(base, "config.yaml")
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if bind {
		if code := Run(ctx, []string{"volume", "consumers", "--bind-source", source}, &stdout, &stderr, "test"); code != 0 {
			t.Fatalf("bind discovery exit %d: %s", code, &stderr)
		}
		for _, want := range []string{app + "\trunning\tread-write", worker + "\trunning\tread-only", stopped + "\tcreated\tread-write", paused + "\tpaused\tread-only"} {
			if !strings.Contains(stdout.String(), want) {
				t.Fatalf("missing consumer %q: %s", want, &stdout)
			}
		}
		if strings.Contains(stdout.String(), unrelated) {
			t.Fatalf("similarly named sibling discovered: %s", &stdout)
		}
		stdout.Reset()
		stderr.Reset()
	}
	missing := strings.Replace(config, fmt.Sprintf("%q", source), fmt.Sprintf("%q", source+"-missing"), 1)
	if err := os.WriteFile(path, []byte(missing), 0600); err != nil {
		t.Fatal(err)
	}
	if code := Run(ctx, []string{"workflow", "run", "backup", "--config", path}, &stdout, &stderr, "test"); code == 0 {
		t.Fatal("missing volume unexpectedly succeeded")
	}
	for _, tc := range []struct{ name, state string }{{app, "true"}, {worker, "true"}, {stopped, "false"}} {
		if got := strings.TrimSpace(docker("inspect", "--format", "{{.State.Running}}", tc.name)); got != tc.state {
			t.Fatalf("after missing volume: %s running = %s, want %s", tc.name, got, tc.state)
		}
	}
	if bind {
		if _, err := os.Stat(source + "-missing"); !os.IsNotExist(err) {
			t.Fatalf("missing bind source was created: %v", err)
		}
	}
	explicitConfig := config
	// The second stop stage discovers overlapping consumers while the first
	// stage's confirmed stops are still owned by the same run.
	explicitConfig = strings.Replace(explicitConfig, "      - tasks: [{type: docker_volume_backup", fmt.Sprintf(
		"      - tasks: [{type: docker_stop, %s: %q}]\n      - tasks: [{type: docker_volume_backup", selector, source), 1)
	// Exercise auto-stop with both read-write and read-only consumers.
	config = strings.Replace(config, explicitStop, fmt.Sprintf("%s: %q", selector, source), 1)
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run(ctx, []string{"workflow", "run", "backup", "--config", path}, &stdout, &stderr, "test"); code != 0 {
		t.Fatalf("workflow exit %d: %s %s", code, &stdout, &stderr)
	}
	assertPaused()
	if !strings.Contains(stderr.String(), "skipped paused container "+paused) {
		t.Fatalf("paused consumer not reported: %s", &stderr)
	}
	for _, tc := range []struct{ name, state string }{{app, "true"}, {worker, "true"}, {stopped, "false"}} {
		if got := strings.TrimSpace(docker("inspect", "--format", "{{.State.Running}}", tc.name)); got != tc.state {
			t.Fatalf("%s running = %s, want %s", tc.name, got, tc.state)
		}
	}
	// The archived volume root is root-owned. Restore as root so Borg can
	// recreate its ownership and mode before extracting the payload.
	docker("run", "--rm", "--user", "0:0", "--env", "HOME=/tmp", "--env", "BORG_PASSPHRASE=test secret", "--mount", mount, "--mount", "type=volume,src="+restored+",dst=/restore", "--workdir", "/restore", "--entrypoint", "borg", image, "extract", "/repo::test")
	got := docker("run", "--rm", "--mount", "type=volume,src="+restored+",dst=/data,readonly", "alpine:3.22", "cat", "/data/payload")
	if got != "volume contents\n" {
		t.Fatalf("restored: %q", got)
	}
	listing := docker("run", "--rm", "--mount", "type=volume,src="+restored+",dst=/data,readonly", "alpine:3.22", "find", "/data", "-mindepth", "1")
	expected := "/data/link\n/data/payload\n"
	if bind {
		expected += "/data/nested\n"
		if os.Getenv("CAIRN_DOCKER_TEST_NESTED_SOURCE") != "" {
			expected += "/data/nested/payload\n"
			if got := docker("run", "--rm", "--mount", "type=volume,src="+restored+",dst=/data,readonly", "alpine:3.22", "cat", "/data/nested/payload"); got != "nested mount contents\n" {
				t.Fatalf("nested mounted contents not restored: %q", got)
			}
		}
	}
	paths := strings.Fields(listing)
	sort.Strings(paths)
	wantPaths := strings.Fields(expected)
	sort.Strings(wantPaths)
	if strings.Join(paths, "\n") != strings.Join(wantPaths, "\n") {
		t.Fatalf("restored paths: %q", listing)
	}
	if target := strings.TrimSpace(docker("run", "--rm", "--mount", "type=volume,src="+restored+",dst=/data,readonly", "alpine:3.22", "readlink", "/data/link")); target != "payload" {
		t.Fatalf("internal symlink changed: %q", target)
	}
	// Reusing the archive name makes real Borg fail after the helper starts.
	stdout.Reset()
	stderr.Reset()
	if code := Run(ctx, []string{"workflow", "run", "backup", "--config", path}, &stdout, &stderr, "test"); code == 0 {
		t.Fatal("duplicate archive unexpectedly succeeded")
	}
	assertPaused()
	for _, tc := range []struct{ name, state string }{{app, "true"}, {worker, "true"}, {stopped, "false"}} {
		if got := strings.TrimSpace(docker("inspect", "--format", "{{.State.Running}}", tc.name)); got != tc.state {
			t.Fatalf("after failed backup: %s running = %s, want %s", tc.name, got, tc.state)
		}
	}
	// Hold Borg while observing stops: finish the explicit run normally, then
	// cancel auto-stop to exercise both cleanup paths.
	type lockedBackup struct {
		config, archive string
		cancel          bool
	}
	lockedRuns := []lockedBackup{{config, "cancel-test", true}}
	if bind {
		lockedRuns = append([]lockedBackup{{explicitConfig, "explicit", false}}, lockedRuns...)
	}
	for _, locked := range lockedRuns {
		lockName := "cairn-196-lock-" + suffix + "-" + locked.archive
		releasePath := filepath.Join(repo, "release-"+locked.archive)
		docker("run", "-d", "--name", lockName, "--user", uid, "--env", "HOME=/tmp",
			"--env", "BORG_PASSPHRASE=test secret", "--mount", mount, "--entrypoint", "borg",
			image, "with-lock", "/repo", "sh", "-c", "echo LOCKED; while [ ! -e \"$1\" ]; do sleep 0.1; done", "sh", "/repo/"+filepath.Base(releasePath))
		t.Cleanup(func() { exec.Command("docker", "rm", "-f", lockName).Run() })
		lockReady := false
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			if strings.Contains(docker("logs", lockName), "LOCKED") {
				lockReady = true
				break
			}
		}
		if !lockReady {
			t.Fatal("Borg lock holder did not become ready")
		}
		lockedConfig := strings.Replace(locked.config, "archive_name: test", "archive_name: "+locked.archive+", lock_wait: 180", 1)
		if err := os.WriteFile(path, []byte(lockedConfig), 0600); err != nil {
			t.Fatal(err)
		}
		cancelCtx, cancelRun := context.WithCancelCause(ctx)
		defer cancelRun(nil)
		stdout.Reset()
		stderr.Reset()
		done := make(chan int, 1)
		go func() {
			done <- Run(cancelCtx, []string{"workflow", "run", "backup", "--config", path}, &stdout, &stderr, "test")
		}()
		finished := false
		defer func() {
			if !finished {
				cancelRun(nil)
				<-done
			}
		}()
		var helper string
		var lastObservation string
		observed := false
		// Docker's default stop grace period can consume ten seconds per target.
		for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			select {
			case code := <-done:
				finished = true
				t.Fatalf("workflow exited before running helper was observed: code=%d stderr=%s", code, &stderr)
			default:
			}
			markers, _ := filepath.Glob(filepath.Join(base, "state", "cairn-helper-intents", "*.intent"))
			if len(markers) != 1 {
				lastObservation = fmt.Sprintf("intent markers: %d", len(markers))
				continue
			}
			raw, err := os.ReadFile(markers[0])
			if err != nil {
				continue
			}
			name := strings.TrimSpace(string(raw))
			if !strings.HasPrefix(name, "cairn-helper-") {
				continue
			}
			// Read the helper's own procfs: docker top depends on host cgroup
			// accounting that is not available in every nested test daemon.
			top, err := exec.CommandContext(ctx, "docker", "exec", name, "python3", "-c",
				"import glob; print('\\n'.join(open(p, 'rb').read().replace(b'\\0', b' ').decode(errors='replace') for p in glob.glob('/proc/[0-9]*/cmdline')))").CombinedOutput()
			lastObservation = fmt.Sprintf("intent: %s; helper processes: %s (%v)", raw, top, err)
			if err != nil || !strings.Contains(string(top), "borg") || !strings.Contains(string(top), "create") {
				continue
			}
			helper = name
			if bind {
				mounts := docker("inspect", "--format", "{{json .Mounts}}", helper)
				var entries []struct {
					Type, Source, Destination string
					RW                        bool
				}
				if err := json.Unmarshal([]byte(mounts), &entries); err != nil {
					t.Fatal(err)
				}
				found := false
				for _, entry := range entries {
					if entry.Destination == "/cairn-volume" {
						found = entry.Type == "bind" && entry.Source == source && !entry.RW
					}
				}
				if !found {
					t.Fatalf("helper source is not the selected read-only bind: %s", mounts)
				}
				flags := strings.TrimSpace(docker("inspect", "--format", `{{range .HostConfig.Mounts}}{{if eq .Target "/cairn-volume"}}{{.BindOptions.ReadOnlyForceRecursive}} {{.BindOptions.Propagation}}{{end}}{{end}}`, helper))
				if flags != "true rprivate" {
					t.Fatalf("helper did not require recursive read-only: %q", flags)
				}
				if output, err := exec.CommandContext(ctx, "docker", "exec", helper, "touch", "/cairn-volume/write-probe").CombinedOutput(); err == nil || !strings.Contains(string(output), "Read-only file system") {
					t.Fatalf("helper write probe did not fail read-only: %v %s", err, output)
				}
				if os.Getenv("CAIRN_DOCKER_TEST_NESTED_SOURCE") != "" {
					if got := docker("exec", helper, "cat", "/cairn-volume/nested/payload"); got != "nested mount contents\n" {
						t.Fatalf("nested mount excluded from helper: %q", got)
					}
					if output, err := exec.CommandContext(ctx, "docker", "exec", helper, "touch", "/cairn-volume/nested/write-probe").CombinedOutput(); err == nil || !strings.Contains(string(output), "Read-only file system") {
						t.Fatalf("nested mount write did not fail read-only: %v %s", err, output)
					}
				}
			}
			for _, name := range []string{app, worker, stopped} {
				if got := strings.TrimSpace(docker("inspect", "--format", "{{.State.Running}}", name)); got != "false" {
					t.Fatalf("while Borg is running: %s running = %s, want false", name, got)
				}
			}
			if got := strings.TrimSpace(docker("inspect", "--format", "{{.State.Running}}", unrelated)); got != "true" {
				t.Fatalf("unrelated container running = %s, want true", got)
			}
			assertPaused()
			observed = true
			break
		}
		if !observed {
			cancelRun(nil)
			code := <-done
			finished = true
			t.Fatalf("did not observe a running Borg create in the Docker helper: %s; exit=%d stderr=%s", lastObservation, code, &stderr)
		}
		wantCode := 0
		if locked.cancel {
			cancelRun(cancellation.Signal(syscall.SIGINT))
			wantCode = 130
		} else {
			// Release Borg only after observing all explicit targets stopped.
			if err := os.WriteFile(releasePath, nil, 0600); err != nil {
				t.Fatal(err)
			}
			if code := strings.TrimSpace(docker("wait", lockName)); code != "0" {
				t.Fatalf("Borg lock holder exit = %s", code)
			}
		}
		code := <-done
		finished = true
		if code != wantCode {
			t.Fatalf("%s helper: code=%d stderr=%s", locked.archive, code, &stderr)
		}
		assertPaused()
		if out := strings.TrimSpace(docker("ps", "-a", "--filter", "name=^/"+helper+"$", "--format", "{{.Names}}")); out != "" {
			t.Fatalf("helper still exists after %s: %s", locked.archive, out)
		}
		for _, tc := range []struct{ name, state string }{{app, "true"}, {worker, "true"}, {stopped, "false"}} {
			if got := strings.TrimSpace(docker("inspect", "--format", "{{.State.Running}}", tc.name)); got != tc.state {
				t.Fatalf("after %s: %s running = %s, want %s", locked.archive, tc.name, got, tc.state)
			}
		}
		if locked.cancel {
			if err := os.WriteFile(releasePath, nil, 0600); err != nil {
				t.Fatal(err)
			}
			if code := strings.TrimSpace(docker("wait", lockName)); code != "0" {
				t.Fatalf("Borg lock holder exit = %s", code)
			}
		}
		docker("rm", lockName)
	}

	// Inject a Docker CLI failure for one restart; this is not a daemon-side
	// restart failure. All other operations use the real CLI and daemon.
	realDocker, err := exec.LookPath("docker")
	if err != nil {
		t.Fatal(err)
	}
	appID := strings.TrimSpace(docker("inspect", "--format", "{{.Id}}", app))
	workerID := strings.TrimSpace(docker("inspect", "--format", "{{.Id}}", worker))
	bin := filepath.Join(base, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	wrapper := fmt.Sprintf(`#!/bin/sh
if [ "$TEST_DOCKER_MODE" = restart ] && [ "$3" = start ] && [ "$4" = '%s' ]; then exit 1; fi
if [ "$TEST_DOCKER_MODE" = lose-stop-response ] && [ "$3" = stop ] && [ "$4" = '%s' ]; then
    %q "$@" || exit 2
    exit 1
fi
exec %q "$@"
`, appID, workerID, realDocker, realDocker)
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(wrapper), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	if !bind {
		t.Run("partial-stop", func(t *testing.T) {
			state := filepath.Join(base, "partial-state")
			t.Setenv("XDG_STATE_HOME", state)
			t.Setenv("TEST_DOCKER_MODE", "lose-stop-response")
			partial := strings.Replace(explicitConfig, "archive_name: test", "archive_name: partial-stop", 1)
			if err := os.WriteFile(path, []byte(partial), 0600); err != nil {
				t.Fatal(err)
			}
			var out, diagnostics bytes.Buffer
			if code := Run(ctx, []string{"workflow", "run", "backup", "--config", path}, &out, &diagnostics, "test"); code != 2 ||
				!strings.Contains(diagnostics.String(), "stop container "+workerID) {
				t.Fatalf("partial stop: code=%d diagnostics=%s", code, &diagnostics)
			}
			if got := docker("inspect", "--format", "{{.State.Running}}", app, worker, stopped); got != "true\nfalse\nfalse\n" {
				t.Fatalf("only the confirmed stop should be restarted: %s", got)
			}
			assertPaused()
			markers, err := filepath.Glob(filepath.Join(state, "cairn-helper-intents", "*.stops"))
			if err != nil || len(markers) != 1 {
				t.Fatalf("partial stop marker: %v %v", markers, err)
			}
			data, err := os.ReadFile(markers[0])
			if err != nil || !bytes.Contains(data, []byte(`"id":"`+appID+`","state":"restarted"`)) ||
				!bytes.Contains(data, []byte(`"id":"`+workerID+`","state":"stop_requested"`)) {
				t.Fatalf("partial stop ledger: %s %v", data, err)
			}
			docker("start", worker)
		})
	}
	t.Setenv("TEST_DOCKER_MODE", "restart")
	if err := os.WriteFile(path, []byte(strings.Replace(config, "archive_name: test", "archive_name: restart-failure", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run(ctx, []string{"workflow", "run", "backup", "--config", path}, &stdout, &stderr, "test"); code == 0 {
		t.Fatal("restart failure unexpectedly succeeded")
	}
	assertPaused()
	for _, tc := range []struct{ name, state string }{{app, "false"}, {worker, "true"}, {stopped, "false"}} {
		if got := strings.TrimSpace(docker("inspect", "--format", "{{.State.Running}}", tc.name)); got != tc.state {
			t.Fatalf("after restart failure: %s running = %s, want %s", tc.name, got, tc.state)
		}
	}
	markers, err := filepath.Glob(filepath.Join(base, "state", "cairn-helper-intents", "*.stops"))
	if err != nil || len(markers) != 1 {
		t.Fatalf("restart failure marker: %v %v", markers, err)
	}
}

// Docker can create a replacement after a successful inspect. This documents
// why inspect alone cannot guarantee that a backup used the original volume.
func TestDockerVolumeCreationRace(t *testing.T) {
	image := os.Getenv("CAIRN_DOCKER_TEST_IMAGE")
	if image == "" {
		if os.Getenv("CAIRN_DOCKER_TEST_REQUIRED") == "1" {
			t.Fatal("missing Docker integration image")
		}
		t.Skip("set CAIRN_DOCKER_TEST_IMAGE for the Docker semantics test")
	}
	name := "cairn-193-race-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	run := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
			t.Fatalf("docker %v: %v: %s", args, err, out)
		}
	}
	run("volume", "create", name)
	t.Cleanup(func() { exec.Command("docker", "volume", "rm", name).Run() })
	run("volume", "inspect", name)
	run("volume", "rm", name)
	run("create", "--name", name, "--mount", "type=volume,src="+name+",dst=/data,readonly,volume-nocopy", image)
	t.Cleanup(func() { exec.Command("docker", "rm", "-f", name).Run() })
	run("volume", "inspect", name)
}
