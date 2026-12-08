package workflow

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
	"github.com/Besi97/cairn-backup/cli/internal/config"
)

func TestDockerExecWorkflow(t *testing.T) {
	dir := t.TempDir()
	// A test client exercises argument construction and local client cancellation;
	// Docker itself is covered separately when CAIRN_TEST_DOCKER is set.
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\n[ \"$1\" = exec ] && [ \"$2\" = container1 ] || exit 99\nshift 2\nexec \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, tc := range []struct {
		name, task string
		outcome    borg.Outcome
		want       string
		next       bool
		uncertain  bool
	}{
		{"literal", `program: /usr/bin/printf, args: ['%s|%s', 'a b', '$(literal)']`, borg.Success, "a b|$(literal)", true, false},
		{"failure", `program: /bin/false`, borg.Failure, "process state is not confirmed", false, false},
		{"ambiguous exit", `program: /bin/sh, args: ['-c', 'exit 125']`, borg.Failure, "process state is not confirmed", false, false},
		{"timeout", `program: /bin/sleep, args: ['10'], timeout_seconds: 1`, borg.Failure, "may still be running", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, tc.name+".yaml")
			text := "version: 1\nrepositories: {}\nworkflows:\n  test:\n    stages:\n      - tasks:\n          - {type: docker_exec, container: container1, " + tc.task + "}\n      - tasks:\n          - {type: command, program: /usr/bin/printf, args: [NEXT]}\n"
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
			var out, stderr bytes.Buffer
			result, err := (Executor{Stdout: &out, Stderr: &stderr}).Run(context.Background(), plan)
			if result.Outcome != tc.outcome || (tc.outcome == borg.Success && err != nil) {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			output := out.String() + stderr.String()
			if err != nil {
				output += err.Error()
			}
			if !strings.Contains(output, tc.want) || strings.Contains(output, "NEXT") != tc.next {
				t.Fatalf("output=%s", output)
			}
			if errors.Is(err, ErrDockerExecMayBeRunning) != tc.uncertain {
				t.Fatalf("remote warning: %v", err)
			}
		})
	}
}

func TestDockerExecRealContainer(t *testing.T) {
	if os.Getenv("CAIRN_TEST_DOCKER") != "1" {
		t.Skip("set CAIRN_TEST_DOCKER=1 to run against Docker")
	}
	start := exec.Command("docker", "run", "-d", "--rm", "alpine:3.22", "sleep", "120")
	idBytes, err := start.Output()
	if err != nil {
		t.Fatal(err)
	}
	id := strings.TrimSpace(string(idBytes))
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", id).Run() })
	for _, tc := range []struct {
		name    string
		args    []string
		timeout time.Duration
		cancel  bool
		outcome borg.Outcome
		want    string
	}{
		{"literal", []string{"printf", "%s|%s", "a b", "$(literal)"}, 5 * time.Second, false, borg.Success, "a b|$(literal)"},
		{"failure", []string{"false"}, 5 * time.Second, false, borg.Failure, "process state is not confirmed"},
		{"timeout", []string{"sleep", "10"}, time.Second, false, borg.Failure, "may still be running"},
		{"cancel", []string{"sleep", "10"}, 5 * time.Second, true, borg.Interrupted, "may still be running"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancel {
				timer := time.AfterFunc(500*time.Millisecond, cancel)
				defer timer.Stop()
			}
			task := Task{Type: "docker_exec", Command: &Command{Program: "docker", Args: append([]string{"exec", id}, tc.args...), Container: id, Timeout: tc.timeout}}
			var out, stderr bytes.Buffer
			result, err := (Executor{Stdout: &out, Stderr: &stderr}).Run(ctx, Plan{Stages: [][]Task{{task}, {{Type: "command", Command: &Command{Program: "/usr/bin/printf", Args: []string{"NEXT"}, Timeout: time.Second}}}}})
			text := out.String() + stderr.String()
			if err != nil {
				text += err.Error()
			}
			if result.Outcome != tc.outcome || !strings.Contains(text, tc.want) || (tc.outcome != borg.Success && strings.Contains(text, "NEXT")) {
				t.Fatalf("outcome=%v err=%v output=%s", result.Outcome, err, text)
			}
		})
	}
}
