package workflow

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
	"github.com/Besi97/cairn-backup/cli/internal/display"
	"github.com/Besi97/cairn-backup/cli/internal/lifecycle"
)

type DestinationResult struct {
	Repository string
	Outcome    lifecycle.Outcome
}

// ErrMultiRepositoryPassphraseFD identifies a credential setup that would use a shared descriptor.
var ErrMultiRepositoryPassphraseFD = errors.New("multi-repository backups cannot use inherited BORG_PASSPHRASE_FD; configure passphrase_file for each destination that relies on it")

func runBackupDestinations(ctx context.Context, runner OperationRunner, output *Output, id display.TaskID,
	events *lifecycle.Run, name string, event lifecycle.Event, task Task,
) TaskResult {
	combined := TaskResult{Result: borg.Result{Outcome: borg.Success, ExitCode: -1}}
	rejectDescriptor := len(task.Destinations) > 1 && slices.ContainsFunc(task.Destinations, func(destination BackupDestination) bool {
		return destination.Request.UsesInheritedPassphraseFD()
	})
	var stop lifecycle.Reason
	for _, destination := range task.Destinations {
		event.Repository = destination.Repository
		if err := ctx.Err(); stop == "" && err != nil {
			stop = lifecycle.Cancelled
			combined.Result.Outcome = borg.Interrupted
			combined.Err = errors.Join(combined.Err, err)
		}
		if stop == "" && rejectDescriptor {
			stop = lifecycle.Unavailable
			combined.Result.Outcome = borg.Failure
			combined.Err = ErrMultiRepositoryPassphraseFD
		}
		if stop != "" {
			event.Kind, event.Outcome, event.Reason = lifecycle.DestinationSkipped, lifecycle.Skipped, stop
		} else {
			event.Kind = lifecycle.DestinationStarted
			events.Emit(event)
			attribution := taskAttribution(name, event.Stage, event.Task, event.Operation, destination.Repository)
			result := runTask(ctx, runner, output, id, attribution, Task{Scope: task.Scope, Request: destination.Request})
			outcome := result.Result.Outcome
			if cancelErr := ctx.Err(); outcome == borg.Interrupted && cancelErr != nil && errors.Is(result.Err, cancelErr) {
				stop = lifecycle.Cancelled
				combined.Result.Outcome = borg.Interrupted
			} else if result.Err != nil || outcome == borg.Failure || outcome == borg.Interrupted {
				// A signal to Borg alone is a failure, as it is for a single repository.
				outcome, combined.Result.Outcome = borg.Failure, borg.Failure
			} else if outcome == borg.Warning && combined.Result.Outcome == borg.Success {
				combined.Result.Outcome = borg.Warning
			}
			if result.Err != nil {
				combined.Err = errors.Join(combined.Err, fmt.Errorf("repository %q: %w", destination.Repository, result.Err))
			}
			switch {
			case errors.Is(result.Err, borg.ErrProcessGroupNotStopped):
				stop = lifecycle.ProcessNotStopped
			case stop == "" && output.Err() != nil:
				stop = lifecycle.Unavailable
			}
			event.Kind, event.Outcome = lifecycle.DestinationFinished, lifecycle.FromBorg(outcome)
		}
		events.Emit(event)
		combined.Destinations = append(combined.Destinations, DestinationResult{destination.Repository, event.Outcome})
	}
	return combined
}
