package workflow

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
	"github.com/Besi97/cairn-backup/cli/internal/config"
	"github.com/Besi97/cairn-backup/cli/internal/lifecycle"
)

func TestPrepareBackupDestinations(t *testing.T) {
	dir := t.TempDir()
	secret := "inline credential"
	task := config.Task{
		Type: "backup", Repositories: []string{"remote", "local"}, ArchivePrefix: "{hostname}-docs",
		SourceRoot: "source", Sources: []string{".", "-literal"}, Exclude: []string{"*.tmp"},
	}
	selected := &config.Config{
		Directory: dir,
		Repositories: map[string]config.Repository{
			"local":  {Location: "repo", Passphrase: &secret},
			"remote": {Location: "ssh://user@host/repo", PassphraseFile: "./secret", IdentityFile: "./key"},
		},
		// A sibling may target either destination; Borg owns repository locks.
		Workflows: map[string]config.Workflow{"manual": {Stages: []config.Stage{{Tasks: []config.Task{
			task, {Type: "check", Repository: "local"}, {Type: "check", Repository: "remote"},
		}}}}},
	}
	plan, err := Prepare(selected, "manual", time.Date(2026, 11, 14, 9, 0, 0, 123, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	const archive = "{hostname}-docs-20261114T090000.000000123Z"
	destinations := plan.Stages[0][0].Destinations
	if len(destinations) != 2 {
		t.Fatalf("destination count = %d", len(destinations))
	}
	for i, name := range task.Repositories {
		destination := destinations[i]
		repo := "ssh://user@host/repo"
		if name == "local" {
			repo = filepath.Join(dir, "repo")
		}
		want := []string{"create", "--lock-wait", "60", "--stats", "--progress", "--exclude=*.tmp", "--", repo + "::" + archive, ".", "-literal"}
		if destination.Repository != name || destination.Request.Dir != filepath.Join(dir, "source") || !slices.Equal(destination.Request.Args, want) {
			t.Fatalf("destination %d: alias=%q dir=%q args=%q", i, destination.Repository, destination.Request.Dir, destination.Request.Args)
		}
	}
	remote, local := destinations[0].Request.Access, destinations[1].Request.Access
	if !remote.SSH || remote.Passphrase != nil || remote.PassphraseFile != filepath.Join(dir, "secret") || remote.IdentityFile != filepath.Join(dir, "key") {
		t.Fatal("remote access settings not isolated")
	}
	if local.SSH || local.Passphrase == nil || *local.Passphrase != secret || local.PassphraseFile != "" || local.IdentityFile != "" {
		t.Fatal("local access settings not isolated")
	}
}

func TestBackupDestinations(t *testing.T) {
	ordinary := errors.New("ordinary Borg failure")
	for _, tc := range []struct {
		name     string
		first    borg.Outcome
		err      error
		cancel   bool
		between  bool
		want     borg.Outcome
		reported []lifecycle.Outcome
		reason   lifecycle.Reason
	}{
		{"success", borg.Success, nil, false, false, borg.Success, []lifecycle.Outcome{lifecycle.Success, lifecycle.Success}, ""},
		{"warning", borg.Warning, nil, false, false, borg.Warning, []lifecycle.Outcome{lifecycle.Warning, lifecycle.Success}, ""},
		{"failure", borg.Failure, ordinary, false, false, borg.Failure, []lifecycle.Outcome{lifecycle.Failure, lifecycle.Success}, ""},
		{"child signal", borg.Interrupted, ordinary, false, false, borg.Failure, []lifecycle.Outcome{lifecycle.Failure, lifecycle.Success}, ""},
		{"cancellation", borg.Interrupted, context.Canceled, true, false, borg.Interrupted, []lifecycle.Outcome{lifecycle.Interrupted, lifecycle.Skipped}, lifecycle.Cancelled},
		{"between destinations", borg.Success, nil, false, true, borg.Interrupted, []lifecycle.Outcome{lifecycle.Success, lifecycle.Skipped}, lifecycle.Cancelled},
		{"unsafe", borg.Failure, borg.ErrProcessGroupNotStopped, false, false, borg.Failure, []lifecycle.Outcome{lifecycle.Failure, lifecycle.Skipped}, lifecycle.ProcessNotStopped},
		{"unsafe cancellation", borg.Interrupted, errors.Join(context.Canceled, borg.ErrProcessGroupNotStopped), true, false, borg.Interrupted, []lifecycle.Outcome{lifecycle.Interrupted, lifecycle.Skipped}, lifecycle.ProcessNotStopped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var called []string
			runner := runnerFunc(func(_ context.Context, req borg.Request) (borg.Result, error) {
				name := req.Args[0]
				called = append(called, name)
				if name == "offsite" {
					if tc.cancel {
						cancel()
					}
					return borg.Result{Outcome: tc.first}, tc.err
				}
				return borg.Result{Outcome: borg.Success}, nil
			})
			var updates []lifecycle.Event
			ctx = lifecycle.WithObserver(ctx, func(event lifecycle.Event) error {
				updates = append(updates, event)
				if tc.between && event.Kind == lifecycle.DestinationFinished && event.Repository == "offsite" {
					cancel()
				}
				return nil
			})
			task := Task{Type: "backup", Destinations: []BackupDestination{
				{Repository: "offsite", Request: borg.Request{Args: []string{"offsite"}}},
				{Repository: "local", Request: borg.Request{Args: []string{"local"}}},
			}}
			cleanup := Task{Type: "command", Command: &Command{Program: "/bin/true", Timeout: time.Second}}
			plan := Plan{Name: "manual", Stages: [][]Task{{task}, {{
				Type: "check", Repository: "next", Request: borg.Request{Args: []string{"next"}},
			}}}, Finally: []Task{cleanup}}
			var output bytes.Buffer
			result, err := (Executor{Runner: runner, Stdout: &output, Stderr: &output}).Run(ctx, plan)
			wantCalls := []string{"offsite"}
			if tc.reason == "" {
				wantCalls = append(wantCalls, "local")
			}
			if tc.want == borg.Success {
				wantCalls = append(wantCalls, "next")
			}
			if !slices.Equal(called, wantCalls) || result.Outcome != tc.want {
				t.Fatalf("calls=%v outcome=%v err=%v; want %v and %v", called, result.Outcome, err, wantCalls, tc.want)
			}
			if tc.err != nil && (err == nil || !strings.Contains(err.Error(), `repository "offsite"`)) {
				t.Fatalf("destination missing from error: %v", err)
			}
			if tc.want == borg.Interrupted && !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation lost: %v", err)
			}
			if tc.reason == lifecycle.ProcessNotStopped {
				var cleanupErr *CleanupError
				if !errors.Is(err, borg.ErrProcessGroupNotStopped) || !errors.As(err, &cleanupErr) || len(result.Cleanup) != 0 {
					t.Fatalf("unsafe cleanup was not blocked: %+v, %v", result.Cleanup, err)
				}
			} else if len(result.Cleanup) != 1 || result.Cleanup[0].Err != nil {
				t.Fatalf("finally did not run: %+v", result.Cleanup)
			}
			wantResults := []DestinationResult{{"offsite", tc.reported[0]}, {"local", tc.reported[1]}}
			if got := result.Stages[0][0].Destinations; !slices.Equal(got, wantResults) {
				t.Fatalf("destination results = %v, want %v", got, wantResults)
			}
			var reported []DestinationResult
			for _, event := range updates {
				if event.Kind == lifecycle.DestinationFinished || event.Kind == lifecycle.DestinationSkipped {
					reported = append(reported, DestinationResult{event.Repository, event.Outcome})
					if event.Stage != 1 || event.Task != 1 || event.Operation != "backup" || event.Kind == lifecycle.DestinationSkipped && event.Reason != tc.reason {
						t.Fatalf("unexpected attribution: %+v", event)
					}
				}
			}
			if !slices.Equal(reported, wantResults) || result.Tasks.Success+result.Tasks.Warning+result.Tasks.Failed+result.Tasks.Interrupted+result.Tasks.Skipped != 2 {
				t.Fatalf("reported=%v, task counts=%+v", reported, result.Tasks)
			}
			for _, alias := range []string{"offsite", "local"} {
				if !strings.Contains(output.String(), "backup/"+alias) {
					t.Fatalf("destination %s missing from output: %s", alias, &output)
				}
			}
		})
	}
}

func TestBackupDestinationsPassphraseFD(t *testing.T) {
	for _, key := range []string{"BORG_PASSPHRASE", "BORG_PASSCOMMAND"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	empty := ""
	fileAccess := borg.AccessOptions{PassphraseFile: "first-secret"}
	inlineAccess := borg.AccessOptions{Passphrase: &empty}
	for _, tc := range []struct {
		name       string
		access     []borg.AccessOptions
		override   string
		sibling    bool
		wantCalls  []string
		wantReject bool
	}{
		{name: "both fall back", access: []borg.AccessOptions{{}, {}}, wantReject: true},
		{name: "reject before first destination even with a same-stage consumer", access: []borg.AccessOptions{fileAccess, {}}, sibling: true, wantCalls: []string{"sibling"}, wantReject: true},
		{name: "repository credentials override descriptor", access: []borg.AccessOptions{fileAccess, inlineAccess}, wantCalls: []string{"first", "second"}},
		{name: "empty inherited passphrase overrides descriptor", access: []borg.AccessOptions{{}, {}}, override: "BORG_PASSPHRASE", wantCalls: []string{"first", "second"}},
		{name: "inherited command overrides descriptor", access: []borg.AccessOptions{{}, {}}, override: "BORG_PASSCOMMAND", wantCalls: []string{"first", "second"}},
		{name: "one destination retains descriptor fallback", access: []borg.AccessOptions{{}}, wantCalls: []string{"first"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			const credential = "test passphrase\n"
			_, writeErr := io.WriteString(writer, credential)
			if err := errors.Join(writeErr, writer.Close()); err != nil {
				t.Fatal(err)
			}
			t.Setenv("BORG_PASSPHRASE_FD", strconv.FormatUint(uint64(reader.Fd()), 10))
			if tc.override != "" {
				t.Setenv(tc.override, "")
			}
			task := Task{Type: "backup"}
			for i, access := range tc.access {
				name := []string{"first", "second"}[i]
				task.Destinations = append(task.Destinations, BackupDestination{name, borg.Request{Args: []string{name}, Access: access}})
			}
			stage := []Task{task}
			if tc.sibling {
				stage = append(stage, Task{Type: "backup", Repository: "sibling", Request: borg.Request{Args: []string{"sibling"}}})
			}
			var calls []string
			var mu sync.Mutex
			runner := runnerFunc(func(_ context.Context, req borg.Request) (borg.Result, error) {
				mu.Lock()
				defer mu.Unlock()
				calls = append(calls, req.Args[0])
				if req.Args[0] == "sibling" {
					if got, err := io.ReadAll(reader); err != nil || string(got) != credential {
						t.Errorf("same-stage single-repository consumer read %d bytes, err = %v", len(got), err)
					}
				}
				return borg.Result{Outcome: borg.Success}, nil
			})
			result, err := (Executor{Runner: runner}).Run(t.Context(), Plan{Stages: [][]Task{stage}})
			if !slices.Equal(calls, tc.wantCalls) {
				t.Fatalf("called %v, want %v", calls, tc.wantCalls)
			}
			if tc.wantReject {
				want := []DestinationResult{{"first", lifecycle.Skipped}, {"second", lifecycle.Skipped}}
				if !errors.Is(err, ErrMultiRepositoryPassphraseFD) || result.Outcome != borg.Failure ||
					!slices.Equal(result.Stages[0][0].Destinations, want) || result.Tasks.Failed != 1 {
					t.Fatalf("result = %+v, err = %v", result, err)
				}
			} else if err != nil || result.Outcome != borg.Success {
				t.Fatalf("result = %+v, err = %v", result, err)
			}
			if !tc.sibling {
				if got, err := io.ReadAll(reader); err != nil || string(got) != credential {
					t.Fatalf("passphrase descriptor was consumed: read %d bytes, err = %v", len(got), err)
				}
			}
		})
	}
}
