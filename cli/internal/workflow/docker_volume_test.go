package workflow

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
	"github.com/Besi97/cairn-backup/cli/internal/buildinfo"
	"github.com/Besi97/cairn-backup/cli/internal/config"
	"github.com/Besi97/cairn-backup/cli/internal/dockerhelper"
	"github.com/Besi97/cairn-backup/cli/internal/lifecycle"
	"github.com/Besi97/cairn-backup/cli/internal/runlock"
)

func TestRestartFailureIsSeparateFromBackupOutcome(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "1")
	t.Setenv("DOCKER_HOST", "unix:///test.sock")
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	id := strings.Repeat("a", 64)
	script := fmt.Sprintf(`#!/bin/sh
case "$3" in
 inspect) if [ "$6" = app ]; then echo '%s true'; else echo 'exited 0'; fi ;;
 start) if [ "$4" = '%s' ]; then exit 1; fi; cat >/dev/null ;;
esac
exit 0
`, id, id)
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "cairn.yaml")
	if err := os.WriteFile(configPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	identity, err := runlock.Config(configPath)
	if err != nil {
		t.Fatal(err)
	}
	cleanupTask := func(name string) Task {
		return Task{Type: "command", Command: &Command{Program: "touch", Args: []string{filepath.Join(dir, name)}, Timeout: time.Second}}
	}
	plan := Plan{Name: "job", Stages: [][]Task{{{Type: "docker_volume_backup", Docker: &dockerhelper.Spec{
		Image: "cairn:test", Volume: "data", StopContainers: []string{"app"},
		Request: dockerhelper.Request{Args: []string{"create"}, Dir: "/cairn-volume"},
	}}}, {cleanupTask("later")}}, OnFailure: []Task{cleanupTask("on-failure")}, Finally: []Task{cleanupTask("finally")}}
	var events []lifecycle.Event
	ctx := lifecycle.WithObserver(context.Background(), func(event lifecycle.Event) error {
		events = append(events, event)
		return nil
	})
	result, err := (Executor{}).RunLocked(ctx, identity, plan)
	var cleanup *CleanupError
	if result.Outcome != borg.Failure || !errors.As(err, &cleanup) || result.Stages[0][0].Result.Outcome != borg.Success || result.Stages[0][0].Err != nil || result.Stages[0][0].CleanupErr == nil {
		t.Fatalf("result %+v, error %v", result, err)
	}
	for _, name := range []string{"on-failure", "finally"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("%s did not run: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "later")); !os.IsNotExist(err) {
		t.Fatalf("later stage ran: %v", err)
	}
	seen := map[lifecycle.Kind]lifecycle.Outcome{}
	for _, e := range events {
		if e.Kind == lifecycle.TaskFinished && e.Stage != 1 {
			continue
		}
		seen[e.Kind] = e.Outcome
	}
	for kind, want := range map[lifecycle.Kind]lifecycle.Outcome{
		lifecycle.TaskFinished: lifecycle.Success, lifecycle.TaskCleanupFailed: lifecycle.Failure,
		lifecycle.StageFinished: lifecycle.Failure, lifecycle.RunFinished: lifecycle.Failure,
		lifecycle.StageSkipped: lifecycle.Skipped,
	} {
		if seen[kind] != want {
			t.Fatalf("event %s: got %q want %q: %+v", kind, seen[kind], want, events)
		}
	}
}

func TestInterruptedBackupWithRestartFailure(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "1")
	t.Setenv("DOCKER_HOST", "unix:///test.sock")
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	id := strings.Repeat("a", 64)
	script := fmt.Sprintf(`#!/bin/sh
case "$3" in
 inspect) if [ "$6" = app ]; then echo '%s true'; else echo 'exited 0'; fi ;;
 start) if [ "$4" = '%s' ]; then exit 1; fi; cat >/dev/null; echo ready >&2; exec sleep 30 ;;
esac
exit 0
`, id, id)
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "cairn.yaml")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	identity, err := runlock.Config(path)
	if err != nil {
		t.Fatal(err)
	}
	cleanup := func(name string) Task {
		return Task{Type: "command", Command: &Command{Program: "touch", Args: []string{filepath.Join(dir, name)}, Timeout: time.Second}}
	}
	plan := Plan{Name: "job", Stages: [][]Task{{{Type: "docker_volume_backup", Docker: &dockerhelper.Spec{
		Image: "cairn:test", Volume: "data", StopContainers: []string{"app"},
		Request: dockerhelper.Request{Args: []string{"create"}, Dir: "/cairn-volume"},
	}}}}, OnFailure: []Task{cleanup("on-failure")}, Finally: []Task{cleanup("finally")}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result, err := (Executor{Stderr: cancelOnCommandOutput{cancel, "ready"}}).RunLocked(ctx, identity, plan)
	var cleanupError *CleanupError
	if result.Outcome != borg.Interrupted || !errors.Is(err, context.Canceled) || !errors.As(err, &cleanupError) ||
		result.Stages[0][0].Result.Outcome != borg.Interrupted {
		t.Fatalf("result %+v, error %v", result, err)
	}
	for _, name := range []string{"on-failure", "finally"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("%s did not run: %v", name, err)
		}
	}
}

func TestHelperImage(t *testing.T) {
	digest := "example.com/cairn@sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		version, override, want string
		fail                    bool
	}{
		{"0.6.0", "", "ghcr.io/besi97/cairn-backup:v0.6.0", false},
		{"1.2.3-rc.1", "", "ghcr.io/besi97/cairn-backup:v1.2.3-rc.1", false},
		{"dev", digest, digest, false},
		{"0.6.0", "custom:tag", "custom:tag", false},
		{"dev", "", "", true},
		{"", "", "", true},
		{"v0.6.0", "", "", true},
		{"1.2.3+build", "", "", true},
		{strings.Repeat("1", 107) + ".0.0", "", "", true},
	} {
		got, err := helperImage(tc.override, tc.version)
		if got != tc.want || (err != nil) != tc.fail {
			t.Errorf("helperImage(%q, %q) = %q, %v", tc.override, tc.version, got, err)
		}
	}
}

func TestDockerVolumeImageSchemaAndPreparation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	old := buildinfo.Version
	t.Cleanup(func() { buildinfo.Version = old })
	template := `version: 1
repositories:
  local: {location: ./repo}
workflows:
  job:
    stages:
      - tasks:
          - {type: docker_volume_backup, repository: local, volume: data, archive_name: daily%s}
`
	for _, tc := range []struct {
		field, version, want    string
		loadError, prepareError bool
	}{
		{"", "0.6.0", "ghcr.io/besi97/cairn-backup:v0.6.0", false, false},
		{"", "dev", "", false, true},
		{", image: custom:test", "dev", "custom:test", false, false},
		{", image: ''", "0.6.0", "", true, false},
	} {
		if err := os.WriteFile(path, []byte(fmt.Sprintf(template, tc.field)), 0600); err != nil {
			t.Fatal(err)
		}
		selected, err := config.Load(config.Options{Path: path, Explicit: true, Directory: dir, Home: dir})
		if tc.loadError {
			if err == nil {
				t.Fatal("empty image accepted")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		buildinfo.Version = tc.version
		plan, err := Prepare(selected, "job", time.Now())
		if tc.prepareError {
			if err == nil || !strings.Contains(err.Error(), "set image") {
				t.Fatalf("missing actionable error: %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if got := plan.Stages[0][0].Docker.Image; got != tc.want {
			t.Fatalf("image = %q, want %q", got, tc.want)
		}
	}
}

func TestPrepareDockerVolumeBackup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	text := `version: 1
repositories:
  local: {location: ./repo, passphrase_file: ./pass}
workflows:
  job:
    stages:
      - tasks:
          - {type: docker_volume_backup, repository: local, volume: app-data, image: cairn:test, archive_name: daily, exclude: ['*.tmp'], stop_containers: [app, worker]}
`
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	selected, err := config.Load(config.Options{Path: path, Explicit: true, Directory: dir, Home: dir})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := Prepare(selected, "job", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	task := plan.Stages[0][0]
	if task.Docker == nil || task.Docker.LocalRepository != filepath.Join(dir, "repo") ||
		task.Docker.Request.Access.PassphraseFile != filepath.Join(dir, "pass") ||
		strings.Join(task.Docker.StopContainers, ",") != "app,worker" ||
		!strings.Contains(strings.Join(task.Docker.Request.Args, " "), filepath.Join(dir, "repo")+"::daily") {
		t.Fatalf("unexpected helper request: %+v", task.Docker)
	}
}

func TestStopContainerSchema(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	template := `version: 1
repositories: {local: {location: ./repo}}
workflows:
  job:
    stages:
      - tasks:
          - {type: docker_volume_backup, repository: local, volume: data, image: cairn:test, archive_name: daily, stop_containers: %s}
`
	for _, tc := range []struct {
		value string
		valid bool
	}{{"[]", true}, {"[app, worker]", true}, {"[app, app]", false}, {"['-bad']", false}, {"['']", false}, {"not-a-list", false},
		{"[a,b,c,d,e,f,g,h,i,j,k,l,m,n,o,p,q]", false}} {
		if err := os.WriteFile(path, []byte(fmt.Sprintf(template, tc.value)), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := config.Load(config.Options{Path: path, Explicit: true, Directory: dir, Home: dir})
		if (err == nil) != tc.valid {
			t.Errorf("%s: %v", tc.value, err)
		}
	}
}

func TestAutoStopSchemaAndPreparation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	template := `version: 1
repositories: {local: {location: ./repo}}
workflows:
  job:
    stages:
      - tasks:
          - {type: docker_volume_backup, repository: local, volume: data, image: cairn:test, archive_name: daily%s}
`
	for _, tc := range []struct {
		options     string
		valid, auto bool
	}{
		{"", true, false},
		{", auto_stop: true", true, true},
		{", auto_stop: false, stop_containers: [app]", true, false},
		{", auto_stop: true, stop_containers: [app]", false, false},
		{", auto_stop: true, stop_containers: []", false, false},
		{", auto_stop: invalid", false, false},
	} {
		if err := os.WriteFile(path, []byte(fmt.Sprintf(template, tc.options)), 0600); err != nil {
			t.Fatal(err)
		}
		selected, err := config.Load(config.Options{Path: path, Explicit: true, Directory: dir, Home: dir})
		if (err == nil) != tc.valid {
			t.Errorf("%q: %v", tc.options, err)
			continue
		}
		if !tc.valid {
			continue
		}
		plan, err := Prepare(selected, "job", time.Now())
		if err != nil || plan.Stages[0][0].Docker.AutoStop != tc.auto {
			t.Fatalf("%q: %+v %v", tc.options, plan, err)
		}
	}
}

func TestRejectConcurrentDockerTasks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	text := `version: 1
repositories:
  local: {location: ./repo}
workflows:
  job:
    stages:
      - tasks:
          - {type: docker_volume_backup, repository: local, volume: a, image: cairn:test, archive_name: one}
          - {type: docker_volume_backup, repository: local, volume: b, image: cairn:test, archive_name: two}
`
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := config.Load(config.Options{Path: path, Explicit: true, Directory: dir, Home: dir})
	if err == nil || !strings.Contains(err.Error(), "only one Docker volume backup") {
		t.Fatalf("concurrent helpers: %v", err)
	}
}
