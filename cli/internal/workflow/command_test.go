package workflow

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
	"github.com/Besi97/cairn-backup/cli/internal/config"
)

func TestConfiguredCommandWorkflow(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	text := "version: 1\nrepositories: {}\nworkflows:\n  test:\n    stages:\n      - tasks:\n          - {type: command, program: echo, args: ['a b', '$(literal)'], timeout_seconds: 5}\n"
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
	var stdout, stderr bytes.Buffer
	result, err := (Executor{Stdout: &stdout, Stderr: &stderr}).Run(context.Background(), plan)
	if err != nil || result.Outcome != borg.Success || !strings.Contains(stdout.String(), "a b $(literal)") {
		t.Fatalf("result=%+v err=%v stdout=%s stderr=%s", result, err, &stdout, &stderr)
	}
}

func TestConfiguredShellWorkflow(t *testing.T) {
	for _, tt := range []struct {
		name, shell, command, timeout string
		wantTimeout                   time.Duration
		wantOutcome                   borg.Outcome
		wantOutput                    string
	}{
		{"path lookup and expansion", "sh", `printf '%s' "$CAIRN_SHELL_TEST" | tr a-z A-Z`, "", 5 * time.Minute, borg.Success, "SELECTED"},
		{"explicit path", "/bin/sh", `printf '%s' explicit`, "timeout_seconds: 3\n", 3 * time.Second, borg.Success, "explicit"},
		{"missing shell", "/no/such/shell", "true", "", 5 * time.Minute, borg.Failure, ""},
		{"nonzero", "/bin/sh", "exit 7", "", 5 * time.Minute, borg.Failure, ""},
		{"timeout", "/bin/sh", "sleep 10", "timeout_seconds: 1\n", time.Second, borg.Failure, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("CAIRN_SHELL_TEST", "selected")
			dir := t.TempDir()
			path := filepath.Join(dir, "config.yaml")
			text := fmt.Sprintf("version: 1\nrepositories: {}\nworkflows:\n  test:\n    stages:\n      - tasks:\n          - type: shell\n            shell: %s\n            command: %q\n            %s", tt.shell, tt.command, tt.timeout)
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
			task := plan.Stages[0][0]
			if task.Type != "shell" || task.Command.Program != tt.shell || task.Command.Timeout != tt.wantTimeout || len(task.Command.Args) != 2 || task.Command.Args[0] != "-c" || task.Command.Args[1] != tt.command {
				t.Fatalf("prepared task: %+v", task)
			}
			var stdout, stderr bytes.Buffer
			result, err := (Executor{Stdout: &stdout, Stderr: &stderr}).Run(context.Background(), plan)
			if result.Outcome != tt.wantOutcome || (err != nil) != (tt.wantOutcome == borg.Failure) || !strings.Contains(stdout.String(), tt.wantOutput) {
				t.Fatalf("result=%+v err=%v stdout=%s stderr=%s", result, err, &stdout, &stderr)
			}
		})
	}
}

func TestConfiguredCommandDefaults(t *testing.T) {
	for _, fields := range []string{"", ", args: []", ", timeout_seconds: 42"} {
		t.Run(fields, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.yaml")
			text := "version: 1\nrepositories: {}\nworkflows:\n  test:\n    stages:\n      - tasks:\n          - {type: command, program: /bin/true" + fields + "}\n"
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
			want := 5 * time.Minute
			if strings.Contains(fields, "timeout_seconds") {
				want = 42 * time.Second
			}
			command := plan.Stages[0][0].Command
			if command.Timeout != want || len(command.Args) != 0 {
				t.Fatalf("command = %+v", command)
			}
			result, err := (Executor{}).Run(context.Background(), plan)
			if err != nil || result.Outcome != borg.Success {
				t.Fatalf("result = %+v, err = %v", result, err)
			}
		})
	}
}

func TestCommandHelper(t *testing.T) {
	if os.Getenv("CAIRN_COMMAND_HELPER") != "1" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" {
			switch os.Args[i+1] {
			case "echo":
				fmt.Fprintf(os.Stdout, "%q", os.Args[i+2:])
				fmt.Fprint(os.Stderr, "diagnostic")
				os.Exit(0)
			case "fail":
				os.Exit(1)
			case "wait":
				time.Sleep(time.Minute)
			case "deadline-cleanup":
				signals := make(chan os.Signal, 1)
				signal.Notify(signals, syscall.SIGTERM)
				fmt.Fprintln(os.Stdout, "ready")
				<-signals
				fmt.Fprintln(os.Stdout, "cleanup")
				os.Exit(0)
			case "partial":
				fmt.Fprint(os.Stdout, "partial")
				time.Sleep(time.Minute)
			case "descendant":
				mode := "child"
				if len(os.Args) > i+3 {
					mode = os.Args[i+3]
				}
				child := exec.Command(os.Args[0], "-test.run=^TestCommandHelper$", "--", mode, os.Args[i+2])
				child.Stdout = os.Stdout
				if child.Start() != nil {
					os.Exit(3)
				}
				for {
					if _, err := os.Stat(os.Args[i+2]); err == nil {
						os.Exit(0)
					}
					time.Sleep(time.Millisecond)
				}
			case "child":
				signal.Ignore(syscall.SIGTERM)
				if os.WriteFile(os.Args[i+2], []byte("ready"), 0600) != nil {
					os.Exit(4)
				}
				time.Sleep(1200 * time.Millisecond)
				os.Exit(0)
			case "child-term":
				signals := make(chan os.Signal, 1)
				signal.Notify(signals, syscall.SIGTERM)
				if os.WriteFile(os.Args[i+2], []byte("ready"), 0600) != nil {
					os.Exit(4)
				}
				<-signals
				_ = os.WriteFile(os.Args[i+2]+".stopped", []byte("stopped"), 0600)
				os.Exit(0)
			case "child-slow-term":
				signals := make(chan os.Signal, 1)
				signal.Notify(signals, syscall.SIGTERM)
				if os.WriteFile(os.Args[i+2], []byte("ready"), 0600) != nil {
					os.Exit(4)
				}
				<-signals
				_ = os.WriteFile(os.Args[i+2]+".stopped", []byte("stopped"), 0600)
				time.Sleep(300 * time.Millisecond)
				os.Exit(0)
			case "child-cleanup-output":
				signals := make(chan os.Signal, 1)
				signal.Notify(signals, syscall.SIGTERM)
				if os.WriteFile(os.Args[i+2], []byte("ready"), 0600) != nil {
					os.Exit(4)
				}
				<-signals
				fmt.Fprintln(os.Stdout, "descendant cleanup started")
				os.Exit(0)
			}
		}
	}
	os.Exit(2)
}

func TestCommandExecution(t *testing.T) {
	t.Setenv("CAIRN_COMMAND_HELPER", "1")
	// Race-instrumented helper processes otherwise pause for a second on exit.
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := func(args ...string) Task {
		return Task{Type: "command", Scope: "command", Command: &Command{
			Program: binary, Args: append([]string{"-test.run=^TestCommandHelper$", "--"}, args...),
			Dir: t.TempDir(), Timeout: time.Second * 10,
		}}
	}
	t.Run("literal arguments and output", func(t *testing.T) {
		var out, stderr bytes.Buffer
		plan := Plan{Name: "test", Stages: [][]Task{{command("echo", "a b", "$(not a shell)", "")}}}
		result, err := (Executor{Stdout: &out, Stderr: &stderr}).Run(context.Background(), plan)
		if err != nil || result.Outcome != borg.Success || !strings.Contains(out.String(), `"a b" "$(not a shell)" ""`) || !strings.Contains(stderr.String(), "diagnostic") {
			t.Fatalf("result=%+v err=%v stdout=%s stderr=%s", result, err, &out, &stderr)
		}
	})
	t.Run("nonzero stops later stage", func(t *testing.T) {
		plan := Plan{Name: "test", Stages: [][]Task{{command("fail")}, {command("echo")}}}
		result, err := (Executor{}).Run(context.Background(), plan)
		if err == nil || result.Outcome != borg.Failure || len(result.Stages) != 1 || result.Stages[0][0].Result.ExitCode != 1 {
			t.Fatalf("result=%+v err=%v", result, err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		task := command("wait")
		task.Command.Timeout = 100 * time.Millisecond
		result, err := (Executor{}).Run(context.Background(), Plan{Stages: [][]Task{{task}}})
		if err == nil || !strings.Contains(err.Error(), "timed out") || result.Outcome != borg.Failure {
			t.Fatalf("result=%+v err=%v", result, err)
		}
	})
	t.Run("leader exits before timeout while descendant cleans up", func(t *testing.T) {
		task := command("descendant", filepath.Join(t.TempDir(), "ready"))
		task.Command.Timeout = 600 * time.Millisecond
		start := time.Now()
		result, err := (Executor{}).Run(context.Background(), Plan{Stages: [][]Task{{task}}})
		if err != nil || result.Outcome != borg.Success || time.Since(start) < task.Command.Timeout {
			t.Fatalf("result=%+v err=%v elapsed=%v", result, err, time.Since(start))
		}
	})
	t.Run("shell leader exits before timeout while descendant cleans up", func(t *testing.T) {
		t.Setenv("CAIRN_HELPER_BINARY", binary)
		t.Setenv("CAIRN_HELPER_READY", filepath.Join(t.TempDir(), "ready"))
		task := Task{Type: "shell", Command: &Command{
			Program: "/bin/sh", Args: []string{"-c", `exec "$CAIRN_HELPER_BINARY" -test.run=^TestCommandHelper$ -- descendant "$CAIRN_HELPER_READY"`},
			Timeout: 600 * time.Millisecond,
		}}
		start := time.Now()
		result, err := (Executor{}).Run(context.Background(), Plan{Stages: [][]Task{{task}}})
		if err != nil || result.Outcome != borg.Success || time.Since(start) < task.Command.Timeout {
			t.Fatalf("result=%+v err=%v elapsed=%v", result, err, time.Since(start))
		}
	})
	t.Run("leader exit stops descendant", func(t *testing.T) {
		ready := filepath.Join(t.TempDir(), "ready")
		task := command("descendant", ready, "child-term")
		result, err := (Executor{}).Run(context.Background(), Plan{Stages: [][]Task{{task}}})
		if err != nil || result.Outcome != borg.Success {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		if _, err := os.Stat(ready + ".stopped"); err != nil {
			t.Fatalf("descendant did not receive termination: %v", err)
		}
	})
	t.Run("partial output streams before exit", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		writes := make(chan string, 10)
		done := make(chan error, 1)
		go func() {
			_, err := (Executor{Stdout: commandWriter(writes)}).Run(ctx, Plan{Stages: [][]Task{{command("partial")}}})
			done <- err
		}()
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		for {
			select {
			case text := <-writes:
				if strings.Contains(text, "partial") {
					cancel()
					if err := <-done; !errors.Is(err, context.Canceled) {
						t.Fatal(err)
					}
					return
				}
			case <-timer.C:
				cancel()
				<-done
				t.Fatal("partial output was not streamed")
			}
		}
	})
	t.Run("cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		timer := time.AfterFunc(100*time.Millisecond, cancel)
		defer timer.Stop()
		result, err := (Executor{}).Run(ctx, Plan{Stages: [][]Task{{command("wait")}}})
		if !errors.Is(err, context.Canceled) || result.Outcome != borg.Interrupted {
			t.Fatalf("result=%+v err=%v", result, err)
		}
	})
	t.Run("shell cancellation stops descendant", func(t *testing.T) {
		ready := filepath.Join(t.TempDir(), "ready")
		t.Setenv("CAIRN_HELPER_BINARY", binary)
		t.Setenv("CAIRN_HELPER_READY", ready)
		task := Task{Type: "shell", Command: &Command{
			Program: "/bin/sh", Args: []string{"-c", `"$CAIRN_HELPER_BINARY" -test.run=^TestCommandHelper$ -- child-term "$CAIRN_HELPER_READY" & wait`},
			Timeout: 30 * time.Second,
		}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		type runResult struct {
			result Result
			err    error
		}
		done := make(chan runResult, 1)
		go func() {
			result, err := (Executor{}).Run(ctx, Plan{Stages: [][]Task{{task}}})
			done <- runResult{result, err}
		}()
		deadline := time.NewTimer(10 * time.Second)
		defer deadline.Stop()
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			if _, err := os.Stat(ready); err == nil {
				break
			}
			select {
			case <-tick.C:
			case <-deadline.C:
				cancel()
				<-done
				t.Fatal("descendant did not start")
			}
		}
		cancel()
		select {
		case got := <-done:
			if !errors.Is(got.err, context.Canceled) || got.result.Outcome != borg.Interrupted {
				t.Fatalf("result=%+v err=%v", got.result, got.err)
			}
			if _, err := os.Stat(ready + ".stopped"); err != nil {
				t.Fatalf("descendant did not finish cleanup: %v", err)
			}
		case <-deadline.C:
			t.Fatal("shell cancellation hung")
		}
	})
	t.Run("shell exit survives cancellation during cleanup", func(t *testing.T) {
		for _, code := range []int{0, 7} {
			t.Run(fmt.Sprint(code), func(t *testing.T) {
				ready := filepath.Join(t.TempDir(), "ready")
				t.Setenv("CAIRN_HELPER_BINARY", binary)
				t.Setenv("CAIRN_HELPER_READY", ready)
				command := &Command{Program: "/bin/sh", Args: []string{"-c", fmt.Sprintf(
					`"$CAIRN_HELPER_BINARY" -test.run=^TestCommandHelper$ -- child-slow-term "$CAIRN_HELPER_READY" & while [ ! -f "$CAIRN_HELPER_READY" ]; do sleep 0.01; done; exit %d`, code),
				}, Timeout: 10 * time.Second}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				type runResult struct {
					result borg.Result
					err    error
				}
				done := make(chan runResult, 1)
				go func() {
					result, err := runCommand(ctx, borg.Runner{}, NewOutput(nil, nil), "test", command)
					done <- runResult{result, err}
				}()
				deadline := time.NewTimer(5 * time.Second)
				defer deadline.Stop()
				tick := time.NewTicker(10 * time.Millisecond)
				defer tick.Stop()
				for {
					if _, err := os.Stat(ready + ".stopped"); err == nil {
						break
					}
					select {
					case <-tick.C:
					case <-deadline.C:
						cancel()
						<-done
						t.Fatal("cleanup did not start")
					}
				}
				cancel()
				got := <-done
				if got.result.ExitCode != code || errors.Is(got.err, context.Canceled) ||
					(code == 0 && (got.err != nil || got.result.Outcome != borg.Success)) ||
					(code != 0 && (got.err == nil || got.result.Outcome != borg.Failure)) {
					t.Fatalf("result=%+v err=%v", got.result, got.err)
				}
			})
		}
	})
	t.Run("startup failure", func(t *testing.T) {
		task := command("echo")
		task.Command.Program = "/nonexistent/cairn-command"
		result, err := (Executor{}).Run(context.Background(), Plan{Stages: [][]Task{{task}}})
		if err == nil || result.Outcome != borg.Failure || strings.Contains(err.Error(), task.Command.Program) {
			t.Fatalf("result=%+v err=%v", result, err)
		}
	})
}

type commandWriter chan string

func (w commandWriter) Write(p []byte) (int, error) {
	w <- string(p)
	return len(p), nil
}

type cancelOnCommandOutput struct {
	cancel context.CancelFunc
	text   string
}

func (w cancelOnCommandOutput) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(w.text)) {
		w.cancel()
	}
	return len(p), nil
}

func TestExecutorCancellationDuringProcessCleanup(t *testing.T) {
	t.Setenv("CAIRN_COMMAND_HELPER", "1")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := func(args ...string) Task {
		return Task{Type: "command", Command: &Command{
			Program: binary, Args: append([]string{"-test.run=^TestCommandHelper$", "--"}, args...),
			Timeout: 10 * time.Second,
		}}
	}
	for _, moreStages := range []bool{false, true} {
		t.Run(fmt.Sprintf("more_stages=%v", moreStages), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ready := filepath.Join(t.TempDir(), "ready")
			plan := Plan{Stages: [][]Task{{command("descendant", ready, "child-cleanup-output")}},
				OnFailure: []Task{command("echo", "cleanup")}}
			if moreStages {
				plan.Stages = append(plan.Stages, []Task{command("fail")})
			}
			result, err := (Executor{Stdout: cancelOnCommandOutput{cancel, "descendant cleanup started"}}).Run(ctx, plan)
			if ctx.Err() == nil || len(result.Stages) != 1 || result.Stages[0][0].Result.Outcome != borg.Success ||
				result.Stages[0][0].Err != nil {
				t.Fatalf("result=%+v err=%v context=%v", result, err, ctx.Err())
			}
			if moreStages {
				if result.Outcome != borg.Interrupted || !errors.Is(err, context.Canceled) || len(result.Cleanup) != 1 || result.Cleanup[0].Result.Outcome != borg.Success {
					t.Fatalf("result=%+v err=%v", result, err)
				}
			} else if result.Outcome != borg.Success || err != nil || len(result.Cleanup) != 0 {
				t.Fatalf("result=%+v err=%v", result, err)
			}
		})
	}
	t.Run("active task", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		plan := Plan{Stages: [][]Task{{command("deadline-cleanup")}}, OnFailure: []Task{command("echo", "cleanup")}}
		result, err := (Executor{Stdout: cancelOnCommandOutput{cancel, "ready"}}).Run(ctx, plan)
		if !errors.Is(err, context.Canceled) || result.Outcome != borg.Interrupted ||
			len(result.Stages) != 1 || result.Stages[0][0].Result.Outcome != borg.Interrupted ||
			len(result.Cleanup) != 1 || result.Cleanup[0].Result.Outcome != borg.Success {
			t.Fatalf("result=%+v err=%v", result, err)
		}
	})
}

// controlledDeadline lets the test expire the parent at a process handshake.
type controlledDeadline struct {
	context.Context
	done chan struct{}
}

func (c *controlledDeadline) Done() <-chan struct{} { return c.done }
func (c *controlledDeadline) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

type expireOnOutput struct {
	parent *controlledDeadline
	text   string
}

func (w expireOnOutput) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(w.text)) {
		close(w.parent.done)
	}
	return len(p), nil
}

func TestTaskTimeoutBeforeParentDeadlineDuringCleanup(t *testing.T) {
	t.Setenv("CAIRN_COMMAND_HELPER", "1")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, taskType := range []string{"command", "shell"} {
		for _, trigger := range []string{"ready", "cleanup"} {
			t.Run(taskType+"/"+trigger, func(t *testing.T) {
				parent := &controlledDeadline{Context: context.Background(), done: make(chan struct{})}
				command := &Command{Program: binary, Args: []string{"-test.run=^TestCommandHelper$", "--", "deadline-cleanup"}, Timeout: time.Second}
				if taskType == "shell" {
					command.Program = "/bin/sh"
					command.Args = []string{"-c", `exec "$1" -test.run=^TestCommandHelper$ -- deadline-cleanup`, "sh", binary}
				}
				result, err := runCommand(parent, borg.Runner{}, NewOutput(expireOnOutput{parent, trigger}, nil), taskType, command)
				if parent.Err() != context.DeadlineExceeded || (trigger == "cleanup" &&
					(result.Outcome != borg.Failure || err == nil || !strings.Contains(err.Error(), "command timed out") || errors.Is(err, context.DeadlineExceeded))) ||
					(trigger == "ready" && (result.Outcome != borg.Interrupted || !errors.Is(err, context.DeadlineExceeded))) {
					t.Fatalf("result=%+v err=%v parent=%v", result, err, parent.Err())
				}
			})
		}
	}
}
