package tui

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/Besi97/cairn-backup/cli/internal/borg"
	"github.com/Besi97/cairn-backup/cli/internal/cancellation"
	"github.com/Besi97/cairn-backup/cli/internal/config"
	"github.com/Besi97/cairn-backup/cli/internal/helperintent"
	"github.com/Besi97/cairn-backup/cli/internal/history"
	"github.com/Besi97/cairn-backup/cli/internal/lifecycle"
	"github.com/Besi97/cairn-backup/cli/internal/runlock"
	"github.com/Besi97/cairn-backup/cli/internal/workflow"
)

type manualOperation func(context.Context, borg.Request) (borg.Result, error)

func (f manualOperation) Run(ctx context.Context, req borg.Request) (borg.Result, error) {
	return f(ctx, req)
}

func TestManualShowsBackupDestinations(t *testing.T) {
	m := manualModel(t)
	m.selected.Repositories["offsite"] = config.Repository{Location: "/offsite"}
	m.selected.Workflows["alpha"].Stages[0].Tasks[0] = config.Task{
		Type: "backup", Repositories: []string{"offsite", "repo"}, ArchiveName: "snapshot", Sources: []string{"."},
	}
	definition := m.selected.Workflows["alpha"]
	definition.Stages = append(definition.Stages, definition.Stages[0])
	m.selected.Workflows["alpha"] = definition
	m.runs.run = func(ctx context.Context, manual workflow.Manual) (workflow.Result, error) {
		runner := manualOperation(func(_ context.Context, req borg.Request) (borg.Result, error) {
			if strings.Contains(strings.Join(req.Args, " "), "/offsite::") {
				return borg.Result{Outcome: borg.Failure}, errors.New("ordinary failure")
			}
			return borg.Result{Outcome: borg.Success}, nil
		})
		return (workflow.Executor{Runner: runner, Stdout: io.Discard, Stderr: io.Discard}).Run(ctx, manual.Plan)
	}
	m, _ = press(m, 's', 0)
	preview := m.confirmation()
	if !strings.Contains(preview, "offsite, repo (in order)") || strings.Contains(preview, "secret-passphrase") {
		t.Fatalf("confirmation = %q", preview)
	}
	m, cmd := press(m, 'y', 0)
	<-m.runs.done
	next, _ := m.Update(cmd())
	got := next.(Model).runs.message
	want := "Stage 1 task 1 · offsite: failure.\nStage 1 task 1 · repo: success.\n" +
		"Stage 2 task 1 · offsite: skipped.\nStage 2 task 1 · repo: skipped."
	if !strings.HasSuffix(got, want) || strings.Count(got, " · ") != 4 ||
		!strings.HasPrefix(got, "FAILED:") || strings.Contains(got, "secret-passphrase") {
		t.Fatalf("result = %q", got)
	}
}

func TestManualShowsDestinationsOfTaskCancelledBeforeStart(t *testing.T) {
	r := newManualRunner()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.ctx = lifecycle.WithObserver(ctx, func(event lifecycle.Event) error {
		if event.Kind == lifecycle.StageStarted {
			cancel()
		}
		return nil
	})
	r.run = func(ctx context.Context, manual workflow.Manual) (workflow.Result, error) {
		runner := manualOperation(func(context.Context, borg.Request) (borg.Result, error) {
			t.Error("cancelled task started")
			return borg.Result{Outcome: borg.Failure}, nil
		})
		return (workflow.Executor{Runner: runner}).Run(ctx, manual.Plan)
	}
	plan := workflow.Plan{Stages: [][]workflow.Task{{{
		Type: "backup", Destinations: []workflow.BackupDestination{{Repository: "offsite"}, {Repository: "local"}},
	}}}}
	cmd := r.start(workflow.Manual{Plan: plan})
	<-r.done
	got := cmd().(manualDone).message
	want := "INTERRUPTED: check history.\nStage 1 task 1 · offsite: skipped.\nStage 1 task 1 · local: skipped."
	if got != want {
		t.Fatalf("result = %q, want %q", got, want)
	}
}

func TestManualShowsBlockedCleanupProgress(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "release")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	m := manualModel(t)
	started := make(chan struct{})
	m.runs.run = func(ctx context.Context, _ workflow.Manual) (workflow.Result, error) {
		ctx = lifecycle.WithAdditionalObserver(ctx, func(event lifecycle.Event) error {
			if event.Kind == lifecycle.CleanupStarted {
				close(started)
			}
			return nil
		})
		plan := workflow.Plan{Stages: [][]workflow.Task{{{Type: "backup"}}}, OnFailure: []workflow.Task{
			{Type: "shell", Command: &workflow.Command{Program: "/bin/sh", Args: []string{"-c", "read line < \"$1\"", "sh", fifo}, Timeout: 5 * time.Second}},
		}}
		runner := manualOperation(func(context.Context, borg.Request) (borg.Result, error) {
			return borg.Result{Outcome: borg.Warning}, nil
		})
		return (workflow.Executor{Runner: runner, Stdout: io.Discard, Stderr: io.Discard}).Run(ctx, plan)
	}
	m, _ = press(m, 's', 0)
	m, cmd := press(m, 'y', 0)
	<-started
	next, cmd := m.Update(cmd())
	m = next.(Model)
	if !m.runs.active || !strings.Contains(m.View().Content, "cleanup task 1 started") {
		t.Fatalf("blocked cleanup not visible: %q", m.View().Content)
	}
	f, err := os.OpenFile(fifo, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("release\n")
	_ = f.Close()
	<-m.runs.done
	next, _ = m.Update(cmd())
	m = next.(Model)
	if m.runs.active || !strings.Contains(m.runs.message, "WARNING") {
		t.Fatalf("completion: %q", m.runs.message)
	}
	for _, event := range []lifecycle.Event{
		{Kind: lifecycle.CleanupFinished, Task: 2, Outcome: lifecycle.Success},
		{Kind: lifecycle.CleanupSkipped, Task: 3, Outcome: lifecycle.Skipped},
	} {
		if !strings.Contains(progressMessage(event), string(event.Outcome)) {
			t.Fatalf("missing progress for %+v", event)
		}
	}
}

func manualModel(t *testing.T) Model {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("config"), 0600); err != nil {
		t.Fatal(err)
	}
	secret := "secret-passphrase"
	selected := &config.Config{
		Path: path, Directory: dir,
		Repositories: map[string]config.Repository{"repo": {Location: "/repo", Passphrase: &secret}},
		Workflows: map[string]config.Workflow{
			"alpha": {Stages: []config.Stage{{Tasks: []config.Task{{Type: "compact", Repository: "repo"}}}}},
			"zeta": {Stages: []config.Stage{
				{Tasks: []config.Task{{Type: "prune", Repository: "repo", ArchivePrefix: "daily", KeepDaily: 7}}},
				{Tasks: []config.Task{{Type: "compact", Repository: "repo"}}},
			}},
		},
	}
	m := New(selected)
	next, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 30})
	m = next.(Model)
	m.page = workflowsPage
	return m
}

func TestCommandConfirmationShowsEffectiveTimeout(t *testing.T) {
	m := manualModel(t)
	m.prepared = &workflow.Manual{Plan: workflow.Plan{Stages: [][]workflow.Task{{
		{Type: "command", Command: &workflow.Command{Timeout: 5 * time.Minute}},
		{Type: "shell", Command: &workflow.Command{Args: []string{"-c", "private-shell-text"}, Timeout: 42 * time.Second}},
		{Type: "docker_exec", Command: &workflow.Command{Container: "postgres", Timeout: time.Minute}},
	}}}}
	text := m.confirmation()
	for _, want := range []string{"command (trusted executable; timeout 5m0s)", "shell (trusted shell command; timeout 42s)", "docker_exec (container postgres; timeout 1m0s)"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in %q", want, text)
		}
	}
	if strings.Contains(text, "private-shell-text") {
		t.Fatal("confirmation exposed shell text")
	}
}

func TestCleanupConfirmationAndInspector(t *testing.T) {
	m := manualModel(t)
	w := m.selected.Workflows["alpha"]
	w.OnFailure = []config.Task{{Type: "shell"}}
	w.Finally = []config.Task{{Type: "command"}}
	m.selected.Workflows["alpha"] = w
	m.prepared = &workflow.Manual{Plan: workflow.Plan{Name: "alpha", OnFailure: []workflow.Task{
		{Type: "shell", Command: &workflow.Command{Timeout: 42 * time.Second}},
	}, Finally: []workflow.Task{{Type: "command", Command: &workflow.Command{Timeout: 5 * time.Minute}}}}}
	for _, text := range []string{m.confirmation(), m.workflowDetail("alpha")} {
		if !strings.Contains(text, "On failure cleanup") || !strings.Contains(text, "Finally cleanup") {
			t.Fatalf("cleanup missing: %q", text)
		}
	}
	if text := m.confirmation(); !strings.Contains(text, "warning, failure or interruption") || !strings.Contains(text, "42s") {
		t.Fatalf("cleanup details missing: %q", text)
	}
}

func TestDockerVolumePlanAndProgress(t *testing.T) {
	m := manualModel(t)
	m.selected.Workflows["alpha"] = config.Workflow{Stages: []config.Stage{
		{Tasks: []config.Task{{Type: "docker_volume_backup", Repository: "repo", Volume: "app-data", Image: "cairn:test", ArchiveName: "daily", StopContainers: []string{"app", "worker"}}}},
		{Tasks: []config.Task{{Type: "compact", Repository: "repo"}}},
	}}
	plan, err := workflow.Prepare(m.selected, "alpha", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	m.prepared = &workflow.Manual{Plan: plan}
	text := m.confirmation()
	for _, want := range []string{"docker_volume_backup → repo", "Volume: app-data", "Image: cairn:test", "daily", "not a snapshot", "Helper cleanup is part of this task", "may fail or require manual recovery", "Stage 2", "Stop targets: app, worker", "restart attempts during task cleanup", "external stop", "may resume"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in %q", want, text)
		}
	}
	if strings.Contains(text, "Finally cleanup") || strings.Contains(text, "secret-passphrase") {
		t.Fatalf("unexpected cleanup or secret: %q", text)
	}
	for _, tc := range []struct {
		event lifecycle.Event
		want  string
	}{
		{lifecycle.Event{Kind: lifecycle.TaskStarted, Stage: 1, Task: 1, Operation: "docker_volume_backup"}, "Docker volume backup started"},
		{lifecycle.Event{Kind: lifecycle.TaskFinished, Stage: 1, Task: 1, Operation: "docker_volume_backup", Outcome: lifecycle.Failure}, "Docker volume backup failure"},
		{lifecycle.Event{Kind: lifecycle.TaskSkipped, Stage: 1, Task: 1, Operation: "docker_volume_backup", Outcome: lifecycle.Skipped}, "Docker volume backup skipped"},
	} {
		m.page = progressPage
		m.runs.message = progressMessage(tc.event)
		m.refresh()
		if !strings.Contains(m.View().Content, tc.want) {
			t.Fatalf("missing progress %q: %q", tc.want, m.View().Content)
		}
	}
}

func TestManualCleanupProblemKeepsOutcomeMessage(t *testing.T) {
	for _, tc := range []struct {
		outcome borg.Outcome
		want    string
	}{{borg.Success, "SUCCESS"}, {borg.Warning, "WARNING"}, {borg.Failure, "FAILED"}, {borg.Interrupted, "INTERRUPTED"}} {
		r := newManualRunner()
		r.run = func(context.Context, workflow.Manual) (workflow.Result, error) {
			return workflow.Result{Outcome: tc.outcome}, &workflow.CleanupError{Err: errors.New("private details")}
		}
		msg := r.start(workflow.Manual{})().(manualDone).message
		if !strings.Contains(msg, tc.want) || !strings.Contains(msg, "Cleanup failed or was skipped") || strings.Contains(msg, "private details") {
			t.Fatalf("message=%q", msg)
		}
		r.close()
	}
}

func TestManualRecoveryGuidanceDoesNotUseGenericErrors(t *testing.T) {
	r := newManualRunner()
	r.run = func(context.Context, workflow.Manual) (workflow.Result, error) {
		return workflow.Result{Outcome: borg.Failure}, errors.Join(borg.ErrProcessGroupNotStopped, errors.New("private-secret"))
	}
	msg := r.start(workflow.Manual{})().(manualDone).message
	r.close()
	if strings.Contains(msg, "private-secret") || strings.Contains(msg, helperRecoveryNotice) {
		t.Fatalf("unsafe or misleading completion: %q", msg)
	}
}

func TestManualPersistenceFailureGuidance(t *testing.T) {
	r := newManualRunner()
	r.run = func(context.Context, workflow.Manual) (workflow.Result, error) {
		return workflow.Result{Outcome: borg.Failure}, errors.Join(helperintent.ErrRecoveryRequired, helperintent.ErrPersistence, errors.New("private-secret"))
	}
	msg := r.start(workflow.Manual{})().(manualDone).message
	r.close()
	for _, want := range []string{"FAILED", "An incomplete marker may not identify all containers", "absolute XDG_STATE_HOME", "absolute HOME"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("missing %q: %q", want, msg)
		}
	}
	if strings.Contains(msg, "private-secret") {
		t.Fatalf("private error exposed: %q", msg)
	}
}

func TestManualStateIOFailureGuidanceIsRedacted(t *testing.T) {
	r := newManualRunner()
	r.run = func(context.Context, workflow.Manual) (workflow.Result, error) {
		return workflow.Result{Outcome: borg.Failure}, &helperintent.InspectError{
			Err: &os.PathError{Op: "open", Path: "private-secret", Err: syscall.EIO},
		}
	}
	msg := r.start(workflow.Manual{})().(manualDone).message
	r.close()
	if !strings.Contains(msg, helperRecoveryNotice) || strings.Contains(msg, "private-secret") {
		t.Fatalf("unsafe or missing guidance: %q", msg)
	}
}

func TestManualConfirmationAndCancellation(t *testing.T) {
	m := manualModel(t)
	started := make(chan string, 1)
	release := make(chan struct{})
	m.runs.run = func(ctx context.Context, manual workflow.Manual) (workflow.Result, error) {
		started <- manual.Plan.Name
		<-ctx.Done()
		if got := cancellation.From(ctx); got != syscall.SIGINT {
			t.Errorf("cancellation signal = %v, want SIGINT", got)
		}
		<-release
		return workflow.Result{Outcome: borg.Interrupted}, ctx.Err()
	}
	m, _ = press(m, tea.KeyDown, 0)
	m, cmd := press(m, 's', 0)
	if cmd != nil || m.page != confirmPage {
		t.Fatal("start did not open confirmation")
	}
	text := m.confirmation()
	for _, want := range []string{"zeta", "Stage 1", "prune", "Stage 2", "compact", "repo"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in %q", want, text)
		}
	}
	if strings.Contains(text, "secret-passphrase") {
		t.Fatal("confirmation exposed secret")
	}
	m, _ = press(m, tea.KeyEscape, 0)
	select {
	case <-started:
		t.Fatal("cancelled confirmation started work")
	default:
	}
	m, _ = press(m, 's', 0)
	m, cmd = press(m, 'y', 0)
	if cmd == nil || !m.runs.active || <-started != "zeta" {
		t.Fatal("confirmation did not start selected workflow")
	}
	m, other := press(m, 's', 0)
	if other != nil || m.page == confirmPage {
		t.Fatal("started a second run")
	}
	m, _ = press(m, tea.KeyEscape, 0)
	if m.page != workflowsPage || !m.runs.active || m.exiting {
		t.Fatal("escape should browse without cancelling")
	}
	m, other = press(m, 'q', 0)
	if other != nil || !m.exiting {
		t.Fatal("quit did not wait")
	}
	done := make(chan tea.Msg, 1)
	go func() { done <- cmd() }()
	select {
	case <-done:
		t.Fatal("quit detached before work stopped")
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	msg := <-done
	next, quit := m.Update(msg)
	if !next.(Model).exiting {
		t.Fatal("lost exit state")
	}
	if _, ok := quit().(tea.QuitMsg); !ok {
		t.Fatal("did not quit after run stopped")
	}
}

func TestManualProgressAndHistoryRefresh(t *testing.T) {
	m := manualModel(t)
	started, release := make(chan struct{}), make(chan struct{})
	m.runs.run = func(ctx context.Context, _ workflow.Manual) (workflow.Result, error) {
		events := lifecycle.New(ctx, lifecycle.Event{Workflow: "secret-passphrase"})
		events.Emit(lifecycle.Event{Kind: lifecycle.TaskStarted, Stage: 2, Task: 1, Repository: "secret-passphrase"})
		close(started)
		<-release
		return workflow.Result{Outcome: borg.Success}, nil
	}
	m.history.attempted = true
	m.history.source = func(context.Context) ([]history.Observation, error) {
		return []history.Observation{{Summary: history.Summary{RunID: "new-run"}}}, nil
	}
	m, _ = press(m, 's', 0)
	m, cmd := press(m, 'y', 0)
	if m.page != progressPage || !strings.Contains(m.View().Content, "Workflow progress") {
		t.Fatal("run did not open progress page")
	}
	<-started
	update := cmd()
	next, cmd := m.Update(update)
	m = next.(Model)
	if !strings.Contains(m.runs.message, "stage 2 task 1 started") || strings.Contains(m.runs.message, "secret") {
		t.Fatalf("unsafe or missing progress: %q", m.runs.message)
	}
	m, _ = press(m, tea.KeyEscape, 0)
	if m.page != workflowsPage || !m.runs.active {
		t.Fatal("leaving progress stopped the run")
	}
	if !strings.Contains(m.View().Content, "stage 2 task 1 started") {
		t.Fatal("progress not visible while browsing")
	}
	next, _ = m.Update(manualProgressWait{manualProgress: manualProgress{"RUNNING: stage 2 task 1 success."}})
	m = next.(Model)
	if !strings.Contains(m.View().Content, "stage 2 task 1 success") {
		t.Fatal("new progress not visible while browsing")
	}
	m, _ = press(m, '?', 0)
	if m.page != helpPage {
		t.Fatal("navigation blocked during run")
	}
	m, _ = press(m, 'p', 0)
	if m.page != progressPage || !strings.Contains(m.View().Content, "stage 2 task 1 success") {
		t.Fatal("could not return to progress")
	}
	m, _ = press(m, tea.KeyEscape, 0)
	if m.page != helpPage {
		t.Fatal("progress did not return to previous page")
	}
	close(release)
	next, cmd = m.Update(cmd())
	m = next.(Model)
	if m.runs.active || !strings.Contains(m.runs.message, "SUCCESS") || cmd == nil {
		t.Fatal("completion did not start history refresh")
	}
	if !strings.Contains(m.View().Content, "SUCCESS") {
		t.Fatal("outcome not visible while browsing")
	}
	m, _ = press(m, 'p', 0)
	if m.page != progressPage || !strings.Contains(m.View().Content, "SUCCESS") {
		t.Fatal("outcome not visible on progress page")
	}
	next, _ = m.Update(cmd())
	m = next.(Model)
	if len(m.history.runs) != 1 || m.history.runs[0].Summary.RunID != "new-run" {
		t.Fatal("history did not refresh")
	}
	m.runs.close()
	m.history.close()
}

func TestManualCompletionRefreshWaitsForEarlierHistoryRead(t *testing.T) {
	m := manualModel(t)
	started, release := make(chan struct{}), make(chan struct{})
	calls := 0
	m.history.source = func(ctx context.Context) ([]history.Observation, error) {
		calls++
		if calls == 1 {
			close(started)
			<-ctx.Done()
			<-release
			return nil, ctx.Err()
		}
		return []history.Observation{{Summary: history.Summary{RunID: "fresh"}}}, nil
	}
	_, old := m.startHistory()
	<-started
	next, wait := m.refreshHistoryAfterRun()
	m = next.(Model)
	close(release)
	if msg := old(); msg != nil {
		t.Fatal("cancelled read published stale history")
	}
	next, load := m.Update(wait())
	m = next.(Model)
	next, _ = m.Update(load())
	m = next.(Model)
	if len(m.history.runs) != 1 || m.history.runs[0].Summary.RunID != "fresh" {
		t.Fatal("history was not reread after previous read stopped")
	}
	m.history.close()
}

func TestManualContentionUsesSharedLock(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	m := manualModel(t)
	id, err := runlock.Config(m.selected.Path)
	if err != nil {
		t.Fatal(err)
	}
	store, err := runlock.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	lock, err := store.Workflow(id, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	events := make(chan lifecycle.Event, 20)
	m.runs.ctx = lifecycle.WithObserver(t.Context(), func(event lifecycle.Event) error {
		events <- event
		return nil
	})
	m, _ = press(m, 's', 0)
	m, cmd := press(m, 'y', 0)
	var msg manualDone
	for {
		switch update := cmd().(type) {
		case manualDone:
			msg = update
		case manualProgressWait:
			cmd = update.next
			continue
		}
		break
	}
	if !strings.Contains(msg.message, "already running") {
		t.Fatalf("contention: %s", msg.message)
	}
	m.runs.close()
	close(events)
	found := false
	for event := range events {
		if event.Kind == lifecycle.RunSkipped && event.Reason == lifecycle.Busy {
			found = true
		}
	}
	if !found {
		t.Fatal("busy attempt did not emit lifecycle history event")
	}
}

func TestManualInterruptAndExternalShutdownWait(t *testing.T) {
	for _, external := range []bool{false, true} {
		t.Run(map[bool]string{false: "ctrl-c", true: "program shutdown"}[external], func(t *testing.T) {
			m := manualModel(t)
			started, stopped := make(chan struct{}), make(chan struct{})
			m.runs.run = func(ctx context.Context, _ workflow.Manual) (workflow.Result, error) {
				close(started)
				<-ctx.Done()
				<-stopped
				return workflow.Result{Outcome: borg.Interrupted}, ctx.Err()
			}
			m, _ = press(m, 's', 0)
			m, cmd := press(m, 'y', 0)
			<-started
			wait := make(chan struct{})
			if external {
				go func() { m.runs.close(); close(wait) }()
			} else {
				var quit tea.Cmd
				m, quit = press(m, 'c', tea.ModCtrl)
				if quit != nil || !m.exiting || !m.interrupted {
					t.Fatal("interrupt did not wait")
				}
				go func() { msg := cmd(); _, quit = m.Update(msg); close(wait) }()
				defer func() {
					if _, ok := quit().(tea.InterruptMsg); !ok {
						t.Error("did not preserve interrupt")
					}
				}()
			}
			select {
			case <-wait:
				t.Fatal("returned before workflow stopped")
			case <-time.After(30 * time.Millisecond):
			}
			close(stopped)
			<-wait
		})
	}
}
