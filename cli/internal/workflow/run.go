package workflow

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
	"github.com/Besi97/cairn-backup/cli/internal/display"
	"github.com/Besi97/cairn-backup/cli/internal/dockerhelper"
	"github.com/Besi97/cairn-backup/cli/internal/helperintent"
	"github.com/Besi97/cairn-backup/cli/internal/lifecycle"
	"github.com/Besi97/cairn-backup/cli/internal/recovery/drill"
	"github.com/Besi97/cairn-backup/cli/internal/recovery/report"
	"github.com/Besi97/cairn-backup/cli/internal/runlock"
)

type OperationRunner interface {
	Run(context.Context, borg.Request) (borg.Result, error)
}

type helperContextKey struct{}
type helperContext struct {
	store              *helperintent.Store
	configID, workflow string
	stops              *dockerhelper.Stops
}

type TaskResult struct {
	Result     borg.Result
	Err        error
	CleanupErr error
	Recovery   *report.Evidence
}

// CleanupError identifies a cleanup problem separately from the run outcome.
type CleanupError struct{ Err error }

func (e *CleanupError) Error() string { return e.Err.Error() }
func (e *CleanupError) Unwrap() error { return e.Err }

// Stages includes started stages in configuration order; Tasks also counts skips.
type Result struct {
	Outcome borg.Outcome
	Stages  [][]TaskResult
	Tasks   TaskCounts
	Cleanup []TaskResult
}

type Executor struct {
	Runner OperationRunner
	Stdout io.Writer
	Stderr io.Writer
	// Output optionally shares attributed, atomic output chunks across workflow
	// runs and agent reports. When set it replaces Stdout and Stderr.
	Output *Output
	// AgentLock is owned by the agent for its entire lifetime. Passing it to
	// Borg prevents a replacement agent starting while orphan work survives.
	AgentLock *os.File
}

// RunLocked is the shared manual/scheduled entry point. ErrBusy means manual
// callers fail and scheduled callers skip; no caller should queue or retry it.
// Identity must be captured once when the configuration snapshot is loaded.
// Runner must be nil or a borg.Runner so descriptor inheritance is guaranteed.
func (e Executor) RunLocked(ctx context.Context, identity runlock.Identity, plan Plan) (result Result, runErr error) {
	ctx = lifecycle.WithConfigID(ctx, identity.Digest())
	ctx, presentation := e.presentation(ctx)
	defer func() { result.Tasks = presentation.counts }()
	events := lifecycle.New(ctx, lifecycle.Event{Workflow: plan.Name})
	delegated := false
	defer func() {
		if delegated {
			return
		}
		if errors.Is(runErr, runlock.ErrBusy) {
			skipRun(events, plan, lifecycle.Busy)
			return
		}
		events.Emit(lifecycle.Event{Kind: lifecycle.RunStarted})
		reason := lifecycle.Unavailable
		if ctx.Err() != nil {
			reason = lifecycle.Cancelled
		}
		skipStages(events, plan, 0, reason)
		events.Emit(lifecycle.Event{Kind: lifecycle.RunFinished, Outcome: lifecycle.FromBorg(result.Outcome)})
	}()
	failed := Result{Outcome: borg.Failure}
	if err := ctx.Err(); err != nil {
		return Result{Outcome: borg.Interrupted}, err
	}
	store, err := runlock.Open()
	if err != nil {
		return failed, err
	}
	defer store.Close()
	lock, err := store.Workflow(identity, plan.Name)
	if err != nil {
		return failed, err
	}
	defer lock.Close()
	var intents *helperintent.Store
	var hasDocker, hasStops bool
	for i, stage := range plan.Stages {
		backups, stops := 0, 0
		for _, task := range stage {
			if task.Type == "docker_restart_stopped" {
				return failed, errors.New("docker_restart_stopped is only allowed in finally")
			}
			if task.Docker != nil {
				backups++
			}
			if task.DockerStop != nil {
				stops++
			}
		}
		if stops > 1 || stops != 0 && backups != 0 {
			return failed, fmt.Errorf("stage %d: at most one docker_stop and no concurrent Docker backups", i+1)
		}
		hasDocker = hasDocker || backups > 0
		hasStops = hasStops || stops > 0
	}
	restarts := 0
	for _, task := range plan.OnFailure {
		if task.Type == "docker_restart_stopped" {
			return failed, errors.New("docker_restart_stopped is only allowed in finally")
		}
	}
	for _, task := range plan.Finally {
		if task.Type == "docker_restart_stopped" {
			restarts++
		}
	}
	if hasStops && restarts != 1 || !hasStops && restarts != 0 {
		return failed, errors.New("exactly one docker_restart_stopped in finally is required with docker_stop, and only with docker_stop")
	}
	if hasDocker || hasStops {
		intents, err = helperintent.OpenDefault()
	} else {
		intents, err = helperintent.OpenExisting()
	}
	if err != nil {
		return failed, err
	}
	if intents != nil {
		defer intents.Close()
		if err := intents.CheckWorkflow(identity.Digest(), plan.Name); err != nil {
			return failed, fmt.Errorf("workflow helper safety check: %w", err)
		}
	}
	guard := helperContext{store: intents, configID: identity.Digest(), workflow: plan.Name}
	if hasStops {
		guard.stops = dockerhelper.NewStops(intents, guard.configID, guard.workflow)
	}
	ctx = context.WithValue(ctx, helperContextKey{}, guard)
	files := []*os.File{lock}
	if e.AgentLock != nil {
		files = append(files, e.AgentLock)
	}
	runner := borg.Runner{}
	if e.Runner != nil {
		var ok bool
		runner, ok = e.Runner.(borg.Runner)
		if !ok {
			return failed, errors.New("locked workflows require a Borg runner with descriptor inheritance")
		}
	}
	runner.InheritedFiles = append(append([]*os.File(nil), runner.InheritedFiles...), files...)
	e.Runner = runner
	events = lifecycle.New(ctx, lifecycle.Event{Workflow: plan.Name, Execution: runlock.Capture(lock)})
	delegated = true
	return e.run(ctx, plan, events, presentation)
}

// Run is the uncoordinated execution primitive; entry points use RunLocked.
// It waits for all siblings even after a warning or failure. Only cancellation
// interrupts active operations, and all runners return before Run returns.
func (e Executor) Run(ctx context.Context, plan Plan) (result Result, runErr error) {
	ctx, presentation := e.presentation(ctx)
	defer func() { result.Tasks = presentation.counts }()
	return e.run(ctx, plan, lifecycle.New(ctx, lifecycle.Event{Workflow: plan.Name}), presentation)
}

func (e Executor) run(ctx context.Context, plan Plan, events *lifecycle.Run, presentation *presentation) (result Result, runErr error) {
	events.Emit(lifecycle.Event{Kind: lifecycle.RunStarted})
	var taskCleanup error
	defer func() {
		runErr = errors.Join(runErr, taskCleanup)
		reason := lifecycle.PriorFailure
		if result.Outcome == borg.Interrupted {
			reason = lifecycle.Cancelled
		} else if result.Outcome == borg.Warning {
			reason = lifecycle.PriorWarning
		}
		skipStages(events, plan, len(result.Stages), reason)
		if outputErr := errors.Join(presentation.err, e.Output.Err()); outputErr != nil {
			if result.Outcome == borg.Interrupted {
				outputErr = &borg.SecondaryError{Err: outputErr}
			} else {
				result.Outcome = borg.Failure
			}
			runErr = errors.Join(runErr, outputErr)
		}
		// Cleanup gets its own deadlines after cancellation and never overlaps an
		// unconfirmed process group, including one from an earlier cleanup task.
		cleanupCtx := context.WithoutCancel(ctx)
		blocked := errors.Is(runErr, borg.ErrProcessGroupNotStopped)
		type cleanupPhase struct {
			name  string
			tasks []Task
		}
		var phases []cleanupPhase
		if result.Outcome != borg.Success {
			phases = append(phases, cleanupPhase{"on_failure", plan.OnFailure})
		}
		phases = append(phases, cleanupPhase{"finally", plan.Finally})
		for _, phase := range phases {
			for i, task := range phase.tasks {
				if blocked {
					runErr = errors.Join(runErr, &CleanupError{Err: fmt.Errorf("%s cleanup skipped: process group did not stop", phase.name)})
					for j := i; j < len(phase.tasks); j++ {
						events.Emit(lifecycle.Event{Kind: lifecycle.CleanupSkipped, CleanupPhase: phase.name, Task: j + 1, Operation: phase.tasks[j].Type, Outcome: lifecycle.Skipped, Reason: lifecycle.ProcessNotStopped})
					}
					break
				}
				label := fmt.Sprintf("workflow %q %s task %d", plan.Name, phase.name, i+1)
				events.Emit(lifecycle.Event{Kind: lifecycle.CleanupStarted, CleanupPhase: phase.name, Task: i + 1, Operation: task.Type})
				var cleaned TaskResult
				switch {
				case task.Type == "docker_restart_stopped" && phase.name == "finally":
					cleaned = restartStopped(cleanupCtx, e.Output, label)
				case task.Command == nil:
					cleaned = TaskResult{Result: borg.Result{Outcome: borg.Failure, ExitCode: -1}, Err: errors.New("invalid cleanup command")}
				default:
					cleaned.Result, cleaned.Err = runCommand(cleanupCtx, e.Runner, e.Output, label, task.Command)
				}
				result.Cleanup = append(result.Cleanup, cleaned)
				events.Emit(lifecycle.Event{Kind: lifecycle.CleanupFinished, CleanupPhase: phase.name, Task: i + 1, Operation: task.Type, Outcome: lifecycle.FromBorg(cleaned.Result.Outcome)})
				if cleaned.Err != nil {
					runErr = errors.Join(runErr, &CleanupError{Err: fmt.Errorf("%s task %d: %w", phase.name, i+1, cleaned.Err)})
					blocked = errors.Is(cleaned.Err, borg.ErrProcessGroupNotStopped)
				}
			}
		}
		events.Emit(lifecycle.Event{Kind: lifecycle.RunFinished, Outcome: lifecycle.FromBorg(result.Outcome)})
	}()
	runner := e.Runner
	if runner == nil {
		runner = borg.Runner{}
	}
	output := e.Output
	result = Result{Outcome: borg.Success}
	for i, stage := range plan.Stages {
		if err := ctx.Err(); err != nil {
			result.Outcome = borg.Interrupted
			return result, err
		}
		results := make([]TaskResult, len(stage))
		events.Emit(lifecycle.Event{Kind: lifecycle.StageStarted, Stage: i + 1})
		var group sync.WaitGroup
		for j, task := range stage {
			group.Add(1)
			go func() {
				defer group.Done()
				event := lifecycle.Event{Stage: i + 1, Task: j + 1, Operation: task.Type, Repository: task.Repository}
				if ctx.Err() != nil {
					event.Kind, event.Outcome, event.Reason = lifecycle.TaskSkipped, lifecycle.Skipped, lifecycle.Cancelled
					events.Emit(event)
					results[j] = TaskResult{Result: borg.Result{Outcome: borg.Interrupted, ExitCode: -1}, Err: ctx.Err()}
					return
				}
				event.Kind = lifecycle.TaskStarted
				events.Emit(event)
				attribution := taskAttribution(plan.Name, i+1, j+1, task.Type, task.Repository)
				id := display.TaskID{Run: presentation.runID, Stage: i + 1, Task: j + 1}
				results[j] = runTask(ctx, runner, output, id, attribution, task)
				event.Kind, event.Outcome = lifecycle.TaskFinished, lifecycle.FromBorg(results[j].Result.Outcome)
				event.Recovery = results[j].Recovery
				if results[j].Err != nil && event.Outcome != lifecycle.Interrupted {
					event.Outcome = lifecycle.Failure
				}
				events.Emit(event)
				if results[j].CleanupErr != nil {
					event.Kind, event.Outcome, event.Recovery = lifecycle.TaskCleanupFailed, lifecycle.Failure, nil
					events.Emit(event)
				}
			}()
		}
		group.Wait()
		result.Stages = append(result.Stages, results)
		var failures []error
		interrupted := false
		for j, task := range results {
			if task.CleanupErr != nil {
				taskCleanup = errors.Join(taskCleanup, &CleanupError{Err: fmt.Errorf("stage %d task %d: %w", i+1, j+1, task.CleanupErr)})
			}
			if task.Result.Outcome == borg.Interrupted && ctx.Err() != nil && errors.Is(task.Err, ctx.Err()) {
				interrupted = true
			}
			switch task.Result.Outcome {
			case borg.Success:
			case borg.Warning:
				if result.Outcome == borg.Success {
					result.Outcome = borg.Warning
				}
			default:
				// A child signal is a task failure, not a signal to Cairn.
				result.Outcome = borg.Failure
			}
			if task.Err != nil {
				result.Outcome = borg.Failure
				failures = append(failures, fmt.Errorf("stage %d task %d: %w", i+1, j+1, task.Err))
			}
		}
		if err := ctx.Err(); err != nil && interrupted {
			result.Outcome = borg.Interrupted
			events.Emit(lifecycle.Event{Kind: lifecycle.StageFinished, Stage: i + 1, Outcome: lifecycle.Interrupted})
			return result, errors.Join(append([]error{err}, failures...)...)
		}
		if taskCleanup != nil {
			result.Outcome = borg.Failure
		}
		events.Emit(lifecycle.Event{Kind: lifecycle.StageFinished, Stage: i + 1, Outcome: lifecycle.FromBorg(result.Outcome)})
		if taskCleanup != nil {
			return result, errors.Join(failures...)
		}
		if result.Outcome != borg.Success {
			return result, errors.Join(failures...)
		}
	}
	// A completed last stage owns its outcome even if cancellation arrived
	// during process cleanup. An empty plan still observes pre-cancellation.
	if len(plan.Stages) == 0 {
		if err := ctx.Err(); err != nil {
			result.Outcome = borg.Interrupted
			return result, err
		}
	}
	return result, nil
}

func skipStages(events *lifecycle.Run, plan Plan, from int, reason lifecycle.Reason) {
	for i := from; i < len(plan.Stages); i++ {
		events.Emit(lifecycle.Event{Kind: lifecycle.StageSkipped, Stage: i + 1, Outcome: lifecycle.Skipped, Reason: reason})
		for j, task := range plan.Stages[i] {
			events.Emit(lifecycle.Event{Kind: lifecycle.TaskSkipped, Stage: i + 1, Task: j + 1,
				Operation: task.Type, Repository: task.Repository, Outcome: lifecycle.Skipped, Reason: reason})
		}
	}
}

// Skip reports an unstarted occurrence using attribution-only plan fields.
func Skip(ctx context.Context, plan Plan, reason lifecycle.Reason) {
	skipRun(lifecycle.New(ctx, lifecycle.Event{Workflow: plan.Name}), plan, reason)
}

// Reject reports a failure before execution using attribution-only plan fields.
func Reject(ctx context.Context, plan Plan, reason lifecycle.Reason) {
	events := lifecycle.New(ctx, lifecycle.Event{Workflow: plan.Name})
	events.Emit(lifecycle.Event{Kind: lifecycle.RunStarted})
	skipStages(events, plan, 0, reason)
	events.Emit(lifecycle.Event{Kind: lifecycle.RunFinished, Outcome: lifecycle.Failure, Reason: reason})
}

func skipRun(events *lifecycle.Run, plan Plan, reason lifecycle.Reason) {
	skipStages(events, plan, 0, reason)
	events.Emit(lifecycle.Event{Kind: lifecycle.RunSkipped, Outcome: lifecycle.Skipped, Reason: reason})
}

func restartStopped(ctx context.Context, output *Output, label string) TaskResult {
	guard, _ := ctx.Value(helperContextKey{}).(helperContext)
	result := TaskResult{Result: borg.Result{Outcome: borg.Success, ExitCode: 0}}
	diagnostics := display.NewLines(output.Writer(false, display.Label("cairn", label)))
	if guard.stops == nil {
		result.Err = errors.New("docker_restart_stopped requires a locked workflow with docker_stop")
	} else {
		result.Err = guard.stops.Restart(ctx, diagnostics)
	}
	result.Err = errors.Join(result.Err, diagnostics.Flush(), output.Err())
	if result.Err != nil {
		result.Result = borg.Result{Outcome: borg.Failure, ExitCode: -1}
	}
	return result
}

func runTask(ctx context.Context, runner OperationRunner, output *Output, id display.TaskID, attribution string, task Task) TaskResult {
	failed := TaskResult{Result: borg.Result{Outcome: borg.Failure, ExitCode: -1}}
	if err := ctx.Err(); err != nil {
		failed.Result.Outcome, failed.Err = borg.Interrupted, err
		return failed
	}
	label := display.Label("cairn", attribution)
	if _, err := fmt.Fprintln(output.Writer(false, label), task.Scope); err != nil {
		failed.Err = err
		return failed
	}
	component := "borg"
	if task.DockerStop != nil {
		component = "cairn"
	}
	diagnostics := display.NewLines(output.Writer(false, display.Label(component, attribution)))
	var result borg.Result
	var err error
	var cleanupErr error
	var recovery *report.Evidence
	if task.Command != nil {
		result, err = runCommand(ctx, runner, output, attribution, task.Command)
	} else if task.Docker != nil {
		guard, ok := ctx.Value(helperContextKey{}).(helperContext)
		if !ok {
			result = borg.Result{Outcome: borg.Failure, ExitCode: -1}
			err = errors.New("Docker volume backups require a locked workflow")
		} else {
			spec := *task.Docker
			spec.IntentStore, spec.ConfigID, spec.Workflow = guard.store, guard.configID, guard.workflow
			result, err, cleanupErr = dockerhelper.RunWithCleanup(ctx, spec, diagnostics)
		}
	} else if task.DockerStop != nil {
		guard, _ := ctx.Value(helperContextKey{}).(helperContext)
		result = borg.Result{Outcome: borg.Success, ExitCode: 0}
		if guard.stops == nil {
			err = errors.New("docker_stop requires a locked workflow")
		} else {
			err = guard.stops.Stop(ctx, *task.DockerStop, diagnostics)
		}
		if err != nil {
			result = borg.Result{Outcome: borg.Failure, ExitCode: -1}
			if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
				result.Outcome = borg.Interrupted
			}
		}
	} else if task.Drill != nil {
		borgRunner, ok := runner.(borg.Runner)
		if !ok {
			result = borg.Result{Outcome: borg.Failure, ExitCode: -1}
			err = errors.New("recovery drills require a Borg runner")
		} else {
			drilled, drillErr := drill.Run(ctx, borgRunner, *task.Drill, diagnostics)
			recovery = &drilled.Evidence
			result = borg.Result{Outcome: borg.Success, ExitCode: -1}
			switch {
			case ctx.Err() != nil:
				result.Outcome = borg.Interrupted
				err = ctx.Err()
			case drillErr != nil:
				result.Outcome = borg.Failure
				err = errors.New("recovery drill failed; inspect diagnostics and evidence")
			case drilled.Warning:
				result.Outcome = borg.Warning
			}
			if errors.Is(drillErr, borg.ErrProcessGroupNotStopped) {
				err = errors.Join(err, borg.ErrProcessGroupNotStopped)
			}
			err = errors.Join(err, report.WriteText(output.Writer(false, label), drilled.Evidence))
			if err != nil && result.Outcome != borg.Interrupted {
				result.Outcome = borg.Failure
			}
		}
	} else {
		request := task.Request
		request.Diagnostics = diagnostics
		request.Progress = func(progress borg.Progress) error { return output.Progress(id, attribution, progress) }
		result, err = runner.Run(ctx, request)
	}
	// Match stage aggregation: a child signal alone is not workflow cancellation.
	cancelErr := ctx.Err()
	canceled := result.Outcome == borg.Interrupted && cancelErr != nil && errors.Is(err, cancelErr)
	outputErr := diagnostics.Flush()
	output.FinishTask(id)
	if outputErr = errors.Join(outputErr, output.Err()); outputErr != nil {
		if canceled {
			outputErr = &borg.SecondaryError{Err: outputErr}
		} else {
			result.Outcome = borg.Failure
		}
		err = errors.Join(err, outputErr)
	}
	outcome := "failed"
	switch result.Outcome {
	case borg.Success:
		outcome = "completed"
	case borg.Warning:
		outcome = "completed with warnings"
	case borg.Interrupted:
		outcome = "interrupted"
		if result.Signal != 0 {
			outcome = fmt.Sprintf("interrupted (signal %d)", result.Signal)
		}
	}
	writer := output.Writer(true, label)
	if _, outputErr := fmt.Fprintln(writer, outcome); outputErr != nil {
		if canceled {
			outputErr = &borg.SecondaryError{Err: outputErr}
		} else {
			result.Outcome = borg.Failure
		}
		err = errors.Join(err, outputErr)
	}
	return TaskResult{Result: result, Err: err, CleanupErr: cleanupErr, Recovery: recovery}
}

// ErrDockerExecMayBeRunning indicates that losing the client does not prove the
// remote exec has stopped.
var ErrDockerExecMayBeRunning = errors.New("Docker exec may still be running inside the container")

func runCommand(ctx context.Context, runner OperationRunner, output *Output, attribution string, command *Command) (borg.Result, error) {
	result := borg.Result{Outcome: borg.Failure, ExitCode: -1}
	if command.Timeout <= 0 {
		return result, errors.New("invalid command timeout")
	}
	// The parent can expire during cleanup with the same DeadlineExceeded error.
	// The child's first cancellation cause preserves which deadline fired first.
	timeoutCause := errors.New("command timeout")
	childCtx, cancel := context.WithTimeoutCause(ctx, command.Timeout, timeoutCause)
	defer cancel()
	cmd := exec.Command(command.Program, command.Args...)
	cmd.Dir = command.Dir
	if r, ok := runner.(borg.Runner); ok {
		cmd.ExtraFiles = r.InheritedFiles
	}
	stdout := output.Writer(true, display.Label("command stdout", attribution))
	stderr := output.Writer(false, display.Label("command stderr", attribution))
	outTrack, errTrack := &trackedCommandWriter{writer: stdout}, &trackedCommandWriter{writer: stderr}
	cmd.Stdout = outTrack
	cmd.Stderr = errTrack
	err := borg.RunOwnedProcess(childCtx, cmd)
	outputErr := errors.Join(outTrack.err, errTrack.err, stdout.Flush(), stderr.Flush())
	if cmd.ProcessState != nil {
		result.ExitCode = cmd.ProcessState.ExitCode()
		if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			result.Signal = int(status.Signal())
		}
	}
	var cleanupErr error
	// A plain nonzero client exit may be either the container command's status
	// or a Docker client/daemon error. Only distinguish it from loss of the
	// client; it is not proof that the remote process stopped.
	_, normalExit := err.(*exec.ExitError)
	uncertainExec := err != nil && (!normalExit || result.Signal != 0) || outputErr != nil
	if command.Container != "" && cmd.Process != nil && uncertainExec {
		cleanupErr = &borg.SecondaryError{Err: ErrDockerExecMayBeRunning}
	}
	if errors.Is(err, borg.ErrProcessGroupNotStopped) {
		cleanupErr = errors.Join(cleanupErr, fmt.Errorf("command process group did not stop: %w", borg.ErrProcessGroupNotStopped))
	}
	if errors.Is(err, context.DeadlineExceeded) && context.Cause(childCtx) == timeoutCause {
		return result, errors.Join(errors.New("command timed out"), cleanupErr, outputErr)
	}
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		result.Outcome = borg.Interrupted
		return result, errors.Join(ctx.Err(), cleanupErr, outputErr)
	}
	if outputErr != nil {
		return result, errors.Join(errors.New("command output failed"), cleanupErr, outputErr)
	}
	if err != nil {
		if result.Signal != 0 {
			return result, errors.Join(fmt.Errorf("command terminated by signal %d", result.Signal), cleanupErr)
		}
		if result.ExitCode > 0 {
			if command.Container != "" && normalExit {
				return result, errors.Join(fmt.Errorf("Docker client exited with code %d; container process state is not confirmed", result.ExitCode), cleanupErr)
			}
			return result, errors.Join(fmt.Errorf("command exited with code %d", result.ExitCode), cleanupErr)
		}
		return result, errors.Join(errors.New("command could not run"), cleanupErr)
	}
	result.Outcome = borg.Success
	return result, nil
}

type trackedCommandWriter struct {
	writer io.Writer
	err    error
}

func (w *trackedCommandWriter) Write(p []byte) (int, error) {
	n, err := w.writer.Write(p)
	w.err = errors.Join(w.err, err)
	return n, err
}

type Output = display.Output

func NewOutput(stdout, stderr io.Writer) *Output {
	return display.NewOutput(stdout, stderr)
}
