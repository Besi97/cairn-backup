package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"syscall"

	tea "charm.land/bubbletea/v2"
	"github.com/Besi97/cairn-backup/cli/internal/borg"
	"github.com/Besi97/cairn-backup/cli/internal/cancellation"
	"github.com/Besi97/cairn-backup/cli/internal/config"
	"github.com/Besi97/cairn-backup/cli/internal/dockerhelper"
	"github.com/Besi97/cairn-backup/cli/internal/helperintent"
	"github.com/Besi97/cairn-backup/cli/internal/lifecycle"
	"github.com/Besi97/cairn-backup/cli/internal/runlock"
	"github.com/Besi97/cairn-backup/cli/internal/workflow"
)

type manualDone struct{ message string }
type manualProgress struct{ message string }

type manualRunner struct {
	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
	active   bool
	message  string
	recovery bool
	name     string
	run      func(context.Context, workflow.Manual) (workflow.Result, error)
}

func newManualRunner() *manualRunner {
	return &manualRunner{ctx: context.Background(), run: func(ctx context.Context, manual workflow.Manual) (workflow.Result, error) {
		return manual.Run(ctx, workflow.Executor{Stdout: io.Discard, Stderr: io.Discard})
	}}
}

func (r *manualRunner) start(manual workflow.Manual) tea.Cmd {
	ctx, cancel := context.WithCancelCause(r.ctx)
	stop := func() { cancel(cancellation.Signal(syscall.SIGINT)) }
	r.cancel, r.done, r.active = stop, make(chan struct{}), true
	r.name = config.DisplayText(manual.Plan.Name)
	r.recovery = false
	r.message = "RUNNING: q / Ctrl+C cancels and waits."
	done := r.done
	result := make(chan manualDone, 1)
	progress := make(chan manualProgress, 1)
	go func() {
		defer close(done)
		defer stop()
		var mu sync.Mutex
		targetSummary := ""
		send := func(message string) {
			mu.Lock()
			defer mu.Unlock()
			if targetSummary != "" {
				message += "\n" + targetSummary
			}
			select {
			case progress <- manualProgress{message}:
			default:
				select {
				case <-progress:
				default:
				}
				select {
				case progress <- manualProgress{message}:
				default:
				}
			}
		}
		ctx = dockerhelper.WithTargetsObserver(ctx, func(event dockerhelper.AutoStopEvent) {
			mu.Lock()
			if targetSummary != "" {
				targetSummary += "\n"
			}
			targetSummary += autoStopMessage(event)
			mu.Unlock()
			send("RUNNING: auto-stop update.")
		})
		ctx = lifecycle.WithAdditionalObserver(ctx, func(event lifecycle.Event) error {
			message := progressMessage(event)
			if message != "" {
				send(message)
			}
			return nil
		})
		outcome, err := r.run(ctx, manual)
		message := "FAILED: Borg diagnostics were not retained; check history."
		var cleanup *workflow.CleanupError
		var inspect *helperintent.InspectError
		switch {
		case errors.Is(err, runlock.ErrBusy):
			message = "BUSY: workflow already running; not queued."
		case outcome.Outcome == borg.Interrupted:
			message = "INTERRUPTED: check history."
		case outcome.Outcome == borg.Success && (err == nil || errors.As(err, &cleanup)):
			message = "SUCCESS: see History for details."
		case outcome.Outcome == borg.Warning:
			message = "WARNING: Borg diagnostics were not retained."
		}
		if errors.As(err, &cleanup) {
			message += " Cleanup failed or was skipped; use the CLI for diagnostics."
		}
		if errors.Is(err, workflow.ErrDockerExecMayBeRunning) {
			message += " Docker exec may still be running inside the container."
		}
		r.recovery = errors.Is(err, helperintent.ErrRecoveryRequired) || errors.Is(err, helperintent.ErrUncertain) || errors.As(err, &inspect)
		if r.recovery {
			message += " " + helperRecoveryNotice
		}
		mu.Lock()
		if targetSummary != "" {
			message += "\n" + targetSummary
		}
		mu.Unlock()
		result <- manualDone{message}
	}()
	return waitManual(result, progress)
}

func autoStopMessage(event dockerhelper.AutoStopEvent) string {
	var names []string
	for _, row := range event.Consumers {
		names = append(names, config.DisplayText(row.Name)+" ("+config.DisplayText(row.ID)+")")
	}
	if len(names) == 0 {
		names = append(names, "none")
	}
	label := "Discovered auto-stop candidates"
	switch event.Kind {
	case "paused":
		label = "Skipped paused consumers"
	case "stopped":
		label = "Stop request succeeded"
	}
	return label + " for " + config.DisplayText(event.Volume) + ": " + strings.Join(names, ", ")
}

const helperRecoveryNotice = "Docker work may require manual recovery. Stop the affected agent and prevent other runs. Check cairn-helper-intents under absolute XDG_STATE_HOME, or $HOME/.local/state with absolute HOME. An incomplete marker may not identify all containers. See docs/docker-volume-backup.md#recovery-after-uncertain-cleanup."

func waitManual(result <-chan manualDone, progress <-chan manualProgress) tea.Cmd {
	return func() tea.Msg {
		select {
		case done := <-result:
			return done
		default:
		}
		select {
		case done := <-result:
			return done
		case update := <-progress:
			return manualProgressWait{manualProgress: update, next: waitManual(result, progress)}
		}
	}
}

type manualProgressWait struct {
	manualProgress
	next tea.Cmd
}

func progressMessage(event lifecycle.Event) string {
	switch event.Kind {
	case lifecycle.RunStarted:
		return "RUNNING: workflow started."
	case lifecycle.StageStarted:
		return fmt.Sprintf("RUNNING: stage %d started.", event.Stage)
	case lifecycle.StageFinished, lifecycle.StageSkipped:
		return fmt.Sprintf("RUNNING: stage %d %s.", event.Stage, config.DisplayText(string(event.Outcome)))
	case lifecycle.TaskStarted:
		switch event.Operation {
		case "docker_volume_backup":
			return fmt.Sprintf("RUNNING: stage %d task %d Docker volume backup started (includes helper cleanup).", event.Stage, event.Task)
		case "docker_stop":
			return fmt.Sprintf("RUNNING: stage %d task %d stopping Docker containers.", event.Stage, event.Task)
		}
		return fmt.Sprintf("RUNNING: stage %d task %d started.", event.Stage, event.Task)
	case lifecycle.TaskFinished, lifecycle.TaskSkipped:
		switch event.Operation {
		case "docker_volume_backup":
			return fmt.Sprintf("RUNNING: stage %d task %d Docker volume backup %s.", event.Stage, event.Task, config.DisplayText(string(event.Outcome)))
		case "docker_stop":
			return fmt.Sprintf("RUNNING: stage %d task %d Docker stop %s.", event.Stage, event.Task, config.DisplayText(string(event.Outcome)))
		}
		return fmt.Sprintf("RUNNING: stage %d task %d %s.", event.Stage, event.Task, config.DisplayText(string(event.Outcome)))
	case lifecycle.TaskCleanupFailed:
		return fmt.Sprintf("RUNNING: stage %d task %d Docker cleanup failed; manual recovery may be required.", event.Stage, event.Task)
	case lifecycle.CleanupStarted:
		if event.Operation == "docker_restart_stopped" {
			return "RUNNING: restarting containers stopped by this run."
		}
		if event.CleanupPhase == "finally" {
			return fmt.Sprintf("RUNNING: finally task %d started.", event.Task)
		}
		return fmt.Sprintf("RUNNING: cleanup task %d started.", event.Task)
	case lifecycle.CleanupFinished, lifecycle.CleanupSkipped:
		if event.Operation == "docker_restart_stopped" {
			return fmt.Sprintf("RUNNING: restart of stopped containers %s.", config.DisplayText(string(event.Outcome)))
		}
		if event.CleanupPhase == "finally" {
			return fmt.Sprintf("RUNNING: finally task %d %s.", event.Task, config.DisplayText(string(event.Outcome)))
		}
		return fmt.Sprintf("RUNNING: cleanup task %d %s.", event.Task, config.DisplayText(string(event.Outcome)))
	}
	return ""
}

func (r *manualRunner) close() {
	if r.done != nil {
		r.cancel()
		<-r.done
	}
}

func (m Model) confirmation() string {
	plan := m.prepared.Plan
	instructions := "y: confirm start · Esc: cancel · ↑↓: scroll"
	if m.volumeLoading {
		instructions = "Waiting for volume preview · Esc: cancel · ↑↓: scroll"
	}
	rows := []string{instructions,
		section("Workflow", config.DisplayText(plan.Name)), "Stages run in order; tasks in each stage run concurrently."}
	for i, stage := range plan.Stages {
		rows = append(rows, heading(fmt.Sprintf("Stage %d", i+1)))
		for j, task := range stage {
			if task.Command != nil {
				kind := "command (trusted executable"
				if task.Type == "shell" {
					kind = "shell (trusted shell command"
				}
				if task.Type == "docker_exec" {
					kind = "docker_exec (container " + config.DisplayText(task.Command.Container)
				}
				rows = append(rows, fmt.Sprintf("  %d. %s; timeout %s)", j+1, kind, task.Command.Timeout))
			} else if task.Docker != nil {
				label := "Volume"
				if task.Docker.BindSource != "" {
					label = "Bind source"
				}
				rows = append(rows, fmt.Sprintf("  %d. docker_volume_backup → %s\n%s: %s · Image: %s\n%s",
					j+1, config.DisplayText(task.Repository), label, config.DisplayText(task.Docker.Source()),
					config.DisplayText(task.Docker.Image), config.DisplayText(task.Scope)),
					"Helper cleanup is part of this task, before later stages and workflow cleanup. Removal may fail or require manual recovery.")
			} else if task.DockerStop != nil {
				rows = append(rows, fmt.Sprintf("  %d. docker_stop (trusted local Docker)", j+1))
				if len(task.DockerStop.Containers) > 0 {
					var targets []string
					for _, target := range task.DockerStop.Containers {
						targets = append(targets, config.DisplayText(target))
					}
					rows = append(rows, "Stop targets: "+strings.Join(targets, ", ")+".")
				}
				if source := task.DockerStop.Source(); source != "" {
					text := "Discovering current matches..."
					if p, ok := m.volumePreview[source]; ok {
						text = previewTargets(p)
					}
					rows = append(rows, "Auto-stop preview (point-in-time) for "+config.DisplayText(source)+": "+text+"\nCandidates are discovered again during execution. Containers observed paused at discovery or recheck are skipped.")
				}
				rows = append(rows, "Coordinate stack changes during backup. Docker may report success after an external stop, causing Cairn to attempt a restart; Docker stop may resume a container paused after the check.")
			} else {
				rows = append(rows, fmt.Sprintf("  %d. %s → %s", j+1, config.DisplayText(task.Type), config.DisplayText(task.Repository)))
			}
		}
	}
	if len(plan.OnFailure) > 0 {
		rows = append(rows, heading("On failure cleanup"), "Runs sequentially after warning, failure or interruption.")
		for i, task := range plan.OnFailure {
			rows = append(rows, fmt.Sprintf("%d. %s (trusted; timeout %s)", i+1, config.DisplayText(task.Type), task.Command.Timeout),
				m.configuredFields("workflows", plan.Name, "on_failure", strconv.Itoa(i)))
		}
	}
	if len(plan.Finally) > 0 {
		rows = append(rows, heading("Finally cleanup"), "Runs sequentially after the workflow and on failure cleanup.")
		for i, task := range plan.Finally {
			if task.Type == "docker_restart_stopped" {
				rows = append(rows, fmt.Sprintf("%d. %s: %s", i+1, task.Type, task.Scope))
				continue
			}
			rows = append(rows, fmt.Sprintf("%d. %s (trusted; timeout %s)", i+1, config.DisplayText(task.Type), task.Command.Timeout),
				m.configuredFields("workflows", plan.Name, "finally", strconv.Itoa(i)))
		}
	}
	rows = append(rows, "Commands run with Cairn's permissions. Prune can delete archives; compact reclaims repository space.")
	if m.volumeLoading {
		rows = append(rows, "Wait for the preview before confirming; Esc cancels.")
	} else {
		rows = append(rows, "Review all stages. Press y to start; Esc cancels.")
	}
	return strings.Join(rows, "\n\n")
}
