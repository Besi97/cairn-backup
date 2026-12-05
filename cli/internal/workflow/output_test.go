package workflow

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
	"github.com/Besi97/cairn-backup/cli/internal/lifecycle"
)

func TestOutputSharedAcrossExecutorsAndReports(t *testing.T) {
	var buffer bytes.Buffer
	output := NewOutput(&buffer, &buffer)
	var workers sync.WaitGroup
	for i := range 20 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			name := fmt.Sprintf("workflow-%d", i)
			executor := Executor{Output: output, Runner: runnerFunc(func(_ context.Context, req borg.Request) (borg.Result, error) {
				for range 10 {
					if _, err := fmt.Fprintln(req.Diagnostics, name); err != nil {
						return borg.Result{Outcome: borg.Failure}, err
					}
				}
				return borg.Result{Outcome: borg.Success}, nil
			})}
			result, err := executor.Run(t.Context(), Plan{Name: name, Stages: [][]Task{{
				{Type: "compact", Repository: "local", Scope: name},
			}}})
			if err != nil || result.Outcome != borg.Success {
				t.Errorf("run: %+v %v", result, err)
			}
			fmt.Fprintln(output, "agent report")
		}()
	}
	workers.Wait()
	for _, line := range strings.Split(strings.TrimSpace(buffer.String()), "\n") {
		if line == "agent report" {
			continue
		}
		var index int
		source, _, ok := strings.Cut(line, " ")
		if !ok || (source != "borg" && source != "cairn") {
			t.Fatalf("missing output source: %q", line)
		}
		if _, err := fmt.Sscanf(line, source+` [workflow-%d`, &index); err != nil {
			t.Fatalf("unattributed output: %q", line)
		}
		prefix := fmt.Sprintf(`%s [workflow-%d 1.1 compact/local] `, source, index)
		if line != prefix+fmt.Sprintf("workflow-%d", index) && line != prefix+"completed" {
			t.Fatalf("interleaved label/payload: %q", line)
		}
	}
}

func TestTaskCountsAndSkipReasonsUseEvents(t *testing.T) {
	for _, tt := range []struct {
		name    string
		outcome borg.Outcome
		counts  TaskCounts
		reason  string
	}{
		{"success", borg.Success, TaskCounts{Success: 3}, ""},
		{"warning", borg.Warning, TaskCounts{Success: 1, Warning: 1, Skipped: 1}, "previous stage completed with warnings"},
		{"failure", borg.Failure, TaskCounts{Success: 1, Failed: 1, Skipped: 1}, "previous stage failed"},
		{"child signal", borg.Interrupted, TaskCounts{Success: 1, Interrupted: 1, Skipped: 1}, "previous stage failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var diagnostics bytes.Buffer
			var events []lifecycle.Event
			ctx := lifecycle.WithObserver(t.Context(), func(event lifecycle.Event) error {
				events = append(events, event)
				return errors.New("private observer failure")
			})
			executor := Executor{Stderr: &diagnostics, Runner: runnerFunc(func(_ context.Context, req borg.Request) (borg.Result, error) {
				outcome := borg.Success
				if req.Args[0] == "b" {
					outcome = tt.outcome
				}
				var err error
				if outcome == borg.Failure || outcome == borg.Interrupted {
					err = errors.New("operation failed")
				}
				return borg.Result{Outcome: outcome, Signal: 9}, err
			})}
			result, _ := executor.Run(ctx, testPlan())
			if result.Tasks != tt.counts {
				t.Fatalf("counts=%+v want=%+v", result.Tasks, tt.counts)
			}
			if tt.reason != "" && !strings.Contains(diagnostics.String(), "cairn [manual 2.1 backup/c] skipped: "+tt.reason) {
				t.Fatalf("missing skip reason: %q", diagnostics.String())
			}
			if len(events) == 0 || events[len(events)-1].Kind != lifecycle.RunFinished || lifecycle.Err(ctx) != lifecycle.ErrDelivery {
				t.Fatalf("caller observer lost: events=%+v error=%v", events, lifecycle.Err(ctx))
			}
			if tt.outcome == borg.Success && result.Outcome != borg.Success {
				t.Fatal("observer failure changed operation outcome")
			}
		})
	}
}

func TestCancellationCountsUnstartedTasksAsSkipped(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var diagnostics bytes.Buffer
	result, err := (Executor{Stderr: &diagnostics}).Run(ctx, testPlan())
	if !errors.Is(err, context.Canceled) || result.Tasks != (TaskCounts{Skipped: 3}) {
		t.Fatalf("result=%+v error=%v", result, err)
	}
	if strings.Count(diagnostics.String(), "skipped: cancelled\n") != 3 {
		t.Fatalf("missing cancellation skips: %q", diagnostics.String())
	}
}

type brokenOutput struct{ err error }

func (w brokenOutput) Write([]byte) (int, error) { return 0, w.err }

func TestCancellationPreservedWhenPresentationFails(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	writeErr := errors.New("presentation failed")
	result, err := (Executor{Stderr: brokenOutput{writeErr}}).Run(ctx, testPlan())
	var secondary *borg.SecondaryError
	if result.Outcome != borg.Interrupted || !errors.Is(err, context.Canceled) ||
		!errors.Is(err, writeErr) || !errors.As(err, &secondary) {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

type failAfterFirstWrite struct {
	err    error
	writes int
}

func (w *failAfterFirstWrite) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == 1 {
		return len(p), nil
	}
	return 0, w.err
}

func TestTaskOutputFailurePreservesCancellation(t *testing.T) {
	for _, failure := range []string{"diagnostic write", "diagnostic flush", "completion"} {
		for _, mode := range []string{"success", "cancellation", "child signal", "child signal then cancellation"} {
			t.Run(fmt.Sprintf("%s/%s", failure, mode), func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				writeErr := errors.New("output failed")
				signalErr := errors.New("child signaled")
				var stdout, stderr io.Writer = io.Discard, io.Discard
				if failure == "completion" {
					stdout = brokenOutput{writeErr}
				} else {
					stderr = &failAfterFirstWrite{err: writeErr}
				}
				var completion bytes.Buffer
				if failure != "completion" {
					stdout = &completion
				}
				runner := runnerFunc(func(ctx context.Context, req borg.Request) (borg.Result, error) {
					if failure == "diagnostic write" {
						fmt.Fprintln(req.Diagnostics, "diagnostic")
					} else if failure == "diagnostic flush" {
						fmt.Fprint(req.Diagnostics, "diagnostic")
					}
					switch mode {
					case "cancellation":
						cancel()
						return borg.Result{Outcome: borg.Interrupted, Signal: 15}, ctx.Err()
					case "child signal", "child signal then cancellation":
						if mode == "child signal then cancellation" {
							cancel()
						}
						return borg.Result{Outcome: borg.Interrupted, Signal: 9}, signalErr
					}
					return borg.Result{Outcome: borg.Success}, nil
				})
				result, err := (Executor{Runner: runner, Stdout: stdout, Stderr: stderr}).Run(ctx,
					Plan{Name: "manual", Stages: [][]Task{{{Type: "backup", Scope: "scope"}}}})
				task := result.Stages[0][0]
				if !errors.Is(err, writeErr) || !errors.Is(task.Err, writeErr) {
					t.Fatalf("missing output error: result=%+v err=%v", result, err)
				}
				var secondary *borg.SecondaryError
				if mode == "cancellation" {
					if result.Outcome != borg.Interrupted || task.Result.Outcome != borg.Interrupted ||
						task.Result.Signal != 15 || !errors.Is(err, context.Canceled) ||
						!errors.As(task.Err, &secondary) || !errors.Is(secondary, writeErr) ||
						result.Tasks.Interrupted != 1 {
						t.Fatalf("cancellation lost: result=%+v err=%v", result, err)
					}
					if failure != "completion" && !strings.Contains(completion.String(), "interrupted (signal 15)") {
						t.Fatalf("missing interruption completion: %q", completion.String())
					}
				} else if result.Outcome != borg.Failure || task.Result.Outcome != borg.Failure ||
					errors.As(task.Err, &secondary) {
					t.Fatalf("output failure lost: result=%+v err=%v", result, err)
				}
				if strings.HasPrefix(mode, "child signal") &&
					(task.Result.Signal != 9 || !errors.Is(err, signalErr)) {
					t.Fatalf("child signal lost: result=%+v err=%v", result, err)
				}
			})
		}
	}
}
