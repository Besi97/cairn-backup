package workflow

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
	"github.com/Besi97/cairn-backup/cli/internal/config"
	"github.com/Besi97/cairn-backup/cli/internal/lifecycle"
	"github.com/Besi97/cairn-backup/cli/internal/runlock"
)

func TestOnFailureTriggersAndPreservesOutcome(t *testing.T) {
	for _, tc := range []struct {
		name    string
		outcome borg.Outcome
		cancel  bool
		err     error
		want    borg.Outcome
	}{
		{"success", borg.Success, false, nil, borg.Success},
		{"last stage warning", borg.Warning, false, nil, borg.Warning},
		{"failure", borg.Failure, false, errors.New("original failure"), borg.Failure},
		{"cancellation", borg.Interrupted, true, context.Canceled, borg.Interrupted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			runner := runnerFunc(func(context.Context, borg.Request) (borg.Result, error) {
				if tc.cancel {
					cancel()
				}
				return borg.Result{Outcome: tc.outcome}, tc.err
			})
			plan := Plan{Name: "test", Stages: [][]Task{{{Type: "backup"}}}, OnFailure: []Task{
				{Command: &Command{Program: "/bin/sh", Args: []string{"-c", "exit 7"}, Timeout: time.Second}},
				{Command: &Command{Program: "/bin/echo", Args: []string{"cleanup-ran"}, Timeout: time.Second}},
			}}
			var output bytes.Buffer
			result, err := (Executor{Runner: runner, Stdout: &output, Stderr: &output}).Run(ctx, plan)
			if result.Outcome != tc.want {
				t.Fatalf("outcome %v", result.Outcome)
			}
			if tc.want == borg.Success {
				if len(result.Cleanup) != 0 || err != nil {
					t.Fatalf("result=%+v err=%v", result, err)
				}
				return
			}
			if len(result.Cleanup) != 2 || result.Cleanup[0].Err == nil || result.Cleanup[1].Err != nil || !strings.Contains(output.String(), "cleanup-ran") || !strings.Contains(err.Error(), "on_failure task 1") {
				t.Fatalf("result=%+v err=%v output=%s", result, err, &output)
			}
			if tc.err != nil && !errors.Is(err, tc.err) {
				t.Fatalf("original error lost: %v", err)
			}
		})
	}
}

func TestOnFailureConfiguredCommandsAndTimeout(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	text := `version: 1
repositories: {}
workflows:
  test:
    stages:
      - tasks:
          - {type: shell, shell: /bin/sh, command: "sleep 10", timeout_seconds: 1}
    on_failure:
      - {type: shell, shell: /bin/sh, command: "exit 9"}
      - {type: command, program: /bin/echo, args: [cleaned]}
`
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{Path: path, Explicit: true, Directory: dir})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := Prepare(cfg, "test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if plan.OnFailure[0].Command.Timeout != 5*time.Minute {
		t.Fatal("cleanup default timeout")
	}
	var output bytes.Buffer
	result, err := (Executor{Stdout: &output, Stderr: &output}).Run(context.Background(), plan)
	if result.Outcome != borg.Failure || len(result.Cleanup) != 2 || result.Cleanup[0].Err == nil || result.Cleanup[1].Err != nil || !strings.Contains(err.Error(), "command timed out") || !strings.Contains(err.Error(), "on_failure task 1") || !strings.Contains(output.String(), "cleaned") {
		t.Fatalf("result=%+v err=%v output=%s", result, err, &output)
	}
}

func TestOnFailureTimeoutContinues(t *testing.T) {
	plan := Plan{Name: "test", Stages: [][]Task{{{Type: "backup"}}}, OnFailure: []Task{
		{Command: &Command{Program: "/bin/sh", Args: []string{"-c", "sleep 10"}, Timeout: 100 * time.Millisecond}},
		{Command: &Command{Program: "/bin/true", Timeout: time.Second}},
	}}
	runner := runnerFunc(func(context.Context, borg.Request) (borg.Result, error) {
		return borg.Result{Outcome: borg.Warning}, nil
	})
	result, err := (Executor{Runner: runner}).Run(context.Background(), plan)
	if result.Outcome != borg.Warning || len(result.Cleanup) != 2 || !strings.Contains(err.Error(), "command timed out") || result.Cleanup[1].Err != nil {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestOnFailureSkipsWhenNormalProcessGroupNotStopped(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "cleanup")
	plan := Plan{Name: "test", Stages: [][]Task{{{Type: "backup"}}}, OnFailure: []Task{
		{Command: &Command{Program: "/usr/bin/touch", Args: []string{marker}, Timeout: time.Second}},
	}}
	runner := runnerFunc(func(context.Context, borg.Request) (borg.Result, error) {
		return borg.Result{Outcome: borg.Failure}, borg.ErrProcessGroupNotStopped
	})
	result, err := (Executor{Runner: runner}).Run(context.Background(), plan)
	var cleanup *CleanupError
	if result.Outcome != borg.Failure || len(result.Cleanup) != 0 || !errors.As(err, &cleanup) ||
		!strings.Contains(err.Error(), "cleanup skipped") {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cleanup unexpectedly ran: %v", err)
	}
}

func TestLockedCancellationBoundary(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "config")
	if err := os.WriteFile(path, []byte("config"), 0600); err != nil {
		t.Fatal(err)
	}
	identity, err := runlock.Config(path)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "cleanup")
	plan := Plan{Name: "test", Stages: [][]Task{{{Type: "backup"}}}, OnFailure: []Task{
		{Type: "command", Command: &Command{Program: "/usr/bin/touch", Args: []string{marker}, Timeout: time.Second}},
	}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = (Executor{}).RunLocked(ctx, identity, plan)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-lock error: %v", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cleanup ran before lock: %v", err)
	}
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	lockHeld := false
	ctx = lifecycle.WithObserver(ctx, func(event lifecycle.Event) error {
		if event.Kind == lifecycle.RunStarted {
			cancel()
		}
		if event.Kind == lifecycle.CleanupStarted {
			store, openErr := runlock.Open()
			if openErr != nil {
				t.Errorf("open lock store: %v", openErr)
				return nil
			}
			defer store.Close()
			lock, lockErr := store.Workflow(identity, plan.Name)
			lockHeld = errors.Is(lockErr, runlock.ErrBusy)
			if lock != nil {
				lock.Close()
			}
		}
		return nil
	})
	result, err := (Executor{}).RunLocked(ctx, identity, plan)
	if !errors.Is(err, context.Canceled) || result.Outcome != borg.Interrupted || len(result.Cleanup) != 1 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("cleanup did not run after lock: %v", err)
	}
	if !lockHeld {
		t.Fatal("cleanup did not hold workflow lock")
	}
}

func TestOnFailureRejectsOtherTasks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	for _, task := range []string{
		"{type: backup, repository: local, archive_name: test, sources: [.] }",
		"{type: command, program: /bin/true, timeout_seconds: 0}",
		"{type: shell, shell: /bin/sh, command: ''}",
	} {
		text := "version: 1\nrepositories: {}\nworkflows:\n  test:\n    stages:\n      - tasks:\n          - {type: command, program: /bin/true}\n    on_failure:\n      - " + task + "\n"
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := config.Load(config.Options{Path: path, Explicit: true, Directory: dir}); err == nil {
			t.Fatalf("accepted %s", task)
		}
	}
}
