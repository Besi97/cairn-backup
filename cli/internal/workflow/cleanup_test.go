package workflow

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
	"github.com/Besi97/cairn-backup/cli/internal/config"
	"github.com/Besi97/cairn-backup/cli/internal/lifecycle"
	"github.com/Besi97/cairn-backup/cli/internal/runlock"
)

type failingOutput struct{ err error }

func (w failingOutput) Write([]byte) (int, error) { return 0, w.err }

func TestCleanupDoesNotInheritPreviousOutputFailure(t *testing.T) {
	outputErr := errors.New("output unavailable")
	plan := Plan{Name: "test", Stages: [][]Task{{{Type: "backup"}}}, OnFailure: []Task{
		{Type: "command", Command: &Command{Program: "/bin/true", Timeout: time.Second}},
		{Type: "command", Command: &Command{Program: "/bin/echo", Args: []string{"cannot display"}, Timeout: time.Second}},
	}}
	runner := runnerFunc(func(context.Context, borg.Request) (borg.Result, error) {
		return borg.Result{Outcome: borg.Failure}, errors.New("original failure")
	})
	var events []lifecycle.Event
	ctx := lifecycle.WithObserver(t.Context(), func(event lifecycle.Event) error {
		events = append(events, event)
		return nil
	})
	result, err := (Executor{Runner: runner, Stdout: failingOutput{outputErr}, Stderr: io.Discard}).Run(ctx, plan)
	if result.Outcome != borg.Failure || !errors.Is(err, outputErr) || len(result.Cleanup) != 2 ||
		result.Cleanup[0].Result.Outcome != borg.Success || result.Cleanup[0].Err != nil ||
		result.Cleanup[1].Result.Outcome != borg.Failure || !errors.Is(result.Cleanup[1].Err, outputErr) {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	var outcomes []lifecycle.Outcome
	for _, event := range events {
		if event.Kind == lifecycle.CleanupFinished {
			outcomes = append(outcomes, event.Outcome)
		}
	}
	if len(outcomes) != 2 || outcomes[0] != lifecycle.Success || outcomes[1] != lifecycle.Failure {
		t.Fatalf("cleanup outcomes: %v", outcomes)
	}
}

func TestCompletedFailureSurvivesCancellationDuringTaskCleanup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	original := errors.New("completed failure")
	runner := runnerFunc(func(context.Context, borg.Request) (borg.Result, error) {
		// Simulate a runner that selected the completed child before cancellation,
		// but returned only after its descendants had stopped.
		cancel()
		return borg.Result{Outcome: borg.Failure, ExitCode: 2}, original
	})
	var events []lifecycle.Event
	ctx = lifecycle.WithObserver(ctx, func(event lifecycle.Event) error {
		events = append(events, event)
		return nil
	})
	plan := Plan{Stages: [][]Task{{{Type: "backup"}}, {{Type: "backup"}}}, OnFailure: []Task{
		{Type: "command", Command: &Command{Program: "/bin/true", Timeout: time.Second}},
	}}
	result, err := (Executor{Runner: runner}).Run(ctx, plan)
	if result.Outcome != borg.Failure || !errors.Is(err, original) || errors.Is(err, context.Canceled) ||
		len(result.Cleanup) != 1 || result.Cleanup[0].Err != nil {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	for _, event := range events {
		if event.Kind == lifecycle.StageFinished && event.Outcome != lifecycle.Failure ||
			event.Kind == lifecycle.StageSkipped && event.Reason != lifecycle.PriorFailure ||
			event.Kind == lifecycle.RunFinished && event.Outcome != lifecycle.Failure {
			t.Fatalf("unexpected event: %+v", event)
		}
	}
}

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
	}, Finally: []Task{{Type: "command", Command: &Command{Program: "/bin/true", Timeout: time.Second}}}}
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
	if !errors.Is(err, context.Canceled) || result.Outcome != borg.Interrupted || len(result.Cleanup) != 2 {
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

func TestFinallyOrderingOutcomesAndCancellation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		outcome borg.Outcome
		cancel  bool
	}{
		{"success", borg.Success, false},
		{"warning", borg.Warning, false},
		{"failure", borg.Failure, false},
		{"cancellation", borg.Interrupted, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			runner := runnerFunc(func(context.Context, borg.Request) (borg.Result, error) {
				if tc.cancel {
					cancel()
					return borg.Result{Outcome: tc.outcome}, context.Canceled
				}
				return borg.Result{Outcome: tc.outcome}, nil
			})
			task := func(script string) Task {
				return Task{Type: "shell", Command: &Command{Program: "/bin/sh", Args: []string{"-c", script}, Timeout: time.Second}}
			}
			plan := Plan{Name: "test", Stages: [][]Task{{{Type: "backup"}}},
				OnFailure: []Task{task("echo failure; exit 7")},
				Finally:   []Task{task("echo finally; exit 8"), task("echo last")}}
			var output bytes.Buffer
			var events []lifecycle.Event
			ctx = lifecycle.WithObserver(ctx, func(e lifecycle.Event) error { events = append(events, e); return nil })
			result, err := (Executor{Runner: runner, Stdout: &output}).Run(ctx, plan)
			if result.Outcome != tc.outcome || err == nil || !strings.Contains(err.Error(), "finally task 1") || !strings.Contains(output.String(), "last") {
				t.Fatalf("result=%+v err=%v output=%s", result, err, &output)
			}
			if tc.cancel && !errors.Is(err, context.Canceled) {
				t.Fatalf("lost cancellation: %v", err)
			}
			if tc.outcome != borg.Success && (!strings.Contains(err.Error(), "on_failure task 1") || strings.Index(output.String(), "failure") > strings.Index(output.String(), "finally")) {
				t.Fatalf("ordering/error: %v %s", err, &output)
			}
			var phases []string
			for _, e := range events {
				if e.Kind == lifecycle.CleanupFinished {
					phases = append(phases, e.CleanupPhase)
				}
			}
			if phases[len(phases)-1] != "finally" || len(phases) != len(result.Cleanup) {
				t.Fatalf("phases=%v", phases)
			}
		})
	}
}

func TestFinallyTimeoutAndUnsafeProcess(t *testing.T) {
	task := func(script string, timeout time.Duration) Task {
		return Task{Type: "shell", Command: &Command{Program: "/bin/sh", Args: []string{"-c", script}, Timeout: timeout}}
	}
	plan := Plan{Stages: [][]Task{{{Type: "backup"}}}, Finally: []Task{task("sleep 10", 100*time.Millisecond), task("true", time.Second)}}
	runner := runnerFunc(func(context.Context, borg.Request) (borg.Result, error) {
		return borg.Result{Outcome: borg.Success}, nil
	})
	result, err := (Executor{Runner: runner}).Run(context.Background(), plan)
	if result.Outcome != borg.Success || len(result.Cleanup) != 2 || !strings.Contains(err.Error(), "command timed out") || result.Cleanup[1].Err != nil {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	runner = runnerFunc(func(context.Context, borg.Request) (borg.Result, error) {
		return borg.Result{Outcome: borg.Failure}, borg.ErrProcessGroupNotStopped
	})
	plan.OnFailure = []Task{task("true", time.Second), task("true", time.Second)}
	var events []lifecycle.Event
	ctx := lifecycle.WithObserver(context.Background(), func(e lifecycle.Event) error { events = append(events, e); return nil })
	result, err = (Executor{Runner: runner}).Run(ctx, plan)
	if len(result.Cleanup) != 0 || !strings.Contains(err.Error(), "on_failure cleanup skipped") ||
		!strings.Contains(err.Error(), "finally cleanup skipped") {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	skipped := map[string][]int{}
	for _, e := range events {
		if e.Kind == lifecycle.CleanupSkipped && e.Reason == lifecycle.ProcessNotStopped {
			skipped[e.CleanupPhase] = append(skipped[e.CleanupPhase], e.Task)
		}
	}
	if !slices.Equal(skipped["on_failure"], []int{1, 2}) || !slices.Equal(skipped["finally"], []int{1, 2}) {
		t.Fatalf("events=%+v", events)
	}
}

func TestFinallyConfigValidationAndDefault(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	prefix := "version: 1\nrepositories: {}\nworkflows:\n  test:\n    stages:\n      - tasks:\n          - {type: command, program: /bin/true}\n    finally:\n      - "
	for _, invalid := range []string{"{type: backup, repository: local, sources: [.]}", "{type: command, program: /bin/true, timeout_seconds: 0}", "{type: shell, shell: /bin/sh, command: ''}"} {
		if err := os.WriteFile(path, []byte(prefix+invalid+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := config.Load(config.Options{Path: path, Explicit: true, Directory: dir}); err == nil {
			t.Fatalf("accepted %s", invalid)
		}
	}
	if err := os.WriteFile(path, []byte(prefix+"{type: command, program: /bin/true}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{Path: path, Explicit: true, Directory: dir})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := Prepare(cfg, "test", time.Now())
	if err != nil || plan.Finally[0].Command.Timeout != 5*time.Minute {
		t.Fatalf("plan=%+v err=%v", plan, err)
	}
}
