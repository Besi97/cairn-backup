// Package cli handles Cairn's command-line interface and operation outcomes.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
	"github.com/Besi97/cairn-backup/cli/internal/cancellation"
	"github.com/Besi97/cairn-backup/cli/internal/display"
	"github.com/Besi97/cairn-backup/cli/internal/helperintent"
	"github.com/Besi97/cairn-backup/cli/internal/lifecycle"
	"github.com/Besi97/cairn-backup/cli/internal/workflow"

	"github.com/spf13/cobra"
)

const (
	exitSuccess      = 0
	exitWarning      = 1
	exitFailure      = 2
	exitInvalidInput = 3
)

// exitError distinguishes an executed operation from invalid command inputs.
// Warnings need an exit code even though the runner returns no error.
type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return fmt.Sprintf("operation completed with exit code %d", e.code)
}

func (e *exitError) Unwrap() error { return e.err }

type invocationResultKey struct{}

// Operations record their outcome once cancellation can no longer change it.
func recordBorgResult(ctx context.Context, result borg.Result, err error) {
	if completed, ok := ctx.Value(invocationResultKey{}).(*bool); ok {
		*completed = result.Outcome != borg.Interrupted || !borg.IsCancellation(err)
	}
}

// Run executes one invocation with isolated arguments and output streams.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer, version string) int {
	completed := false
	ctx = context.WithValue(ctx, invocationResultKey{}, &completed)
	ctx, diagnostics := display.WithDiagnosticSink(ctx, stderr)
	history := &historyRecorder{warn: func() {
		fmt.Fprintln(diagnostics, "Warning: local run history unavailable; records may be incomplete. Operation outcomes are unchanged.")
	}}
	defer history.close()
	ctx = lifecycle.WithAdditionalObserver(ctx, history.observe)
	defer func() {
		if lifecycle.Err(ctx) != nil {
			fmt.Fprintln(diagnostics, "Warning: lifecycle event delivery failed; operation outcomes are unchanged.")
		}
	}()
	cmd := newRootCommand(version)
	cmd.SetArgs(args)
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)
	if ctx.Err() != nil {
		return reportInterruption(ctx, stderr, nil)
	}
	err := cmd.ExecuteContext(ctx)
	if ctx.Err() != nil && !completed {
		return reportInterruption(ctx, stderr, err)
	}
	if err != nil {
		var operation *exitError
		if errors.As(err, &operation) {
			if operation.err != nil {
				fmt.Fprintf(stderr, "Error: %v\n", operation.err)
			}
			return operation.code
		}
		fmt.Fprintf(stderr, "Error: %v\nRun 'cairn --help' for usage.\n", err)
		return exitInvalidInput
	}
	return exitSuccess
}

func reportInterruption(ctx context.Context, stderr io.Writer, err error) int {
	fmt.Fprintf(stderr, "Interrupted: %v\n", context.Cause(ctx))
	var secondary *borg.SecondaryError
	var cleanup *workflow.CleanupError
	var inspect *helperintent.InspectError
	inspectFailed := errors.As(err, &inspect)
	if !inspectFailed && (errors.Is(err, borg.ErrProcessGroupNotStopped) || errors.As(err, &secondary) || errors.As(err, &cleanup)) {
		fmt.Fprintf(stderr, "Error: %v\n", err)
	}
	if errors.Is(err, helperintent.ErrRecoveryRequired) || errors.Is(err, helperintent.ErrUncertain) ||
		errors.Is(err, helperintent.ErrPersistence) || inspectFailed {
		fmt.Fprintln(stderr, "Docker work may require manual recovery. Check Docker and the records in cairn-helper-intents before rerunning.")
	}
	return 128 + int(cancellation.From(ctx))
}

func newRootCommand(version string) *cobra.Command {
	cmd := &cobra.Command{
		Use:           "cairn",
		Short:         "Back up and maintain Borg repositories",
		Long:          "Cairn provides manual backups, repository maintenance, and scheduled workflows for Borg.",
		Version:       version,
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDefaultTUI(cmd)
		},
	}
	cmd.SetVersionTemplate("cairn {{.Version}}\n")
	cmd.AddCommand(newCheckCommand())
	addTUIConfigFlag(cmd)
	cmd.AddCommand(newTUICommand())
	cmd.AddCommand(newBackupCommand(), newPruneCommand(), newCompactCommand(), newConfigCommand(), newWorkflowCommand(), newAgentCommand())
	cmd.AddCommand(newArchiveCommand())
	cmd.AddCommand(newHistoryCommand())
	cmd.AddCommand(newVolumeCommand())
	return cmd
}
