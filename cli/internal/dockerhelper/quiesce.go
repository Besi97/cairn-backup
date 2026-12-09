package dockerhelper

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
	"github.com/Besi97/cairn-backup/cli/internal/config"
	"github.com/Besi97/cairn-backup/cli/internal/dockertarget"
	"github.com/Besi97/cairn-backup/cli/internal/helperintent"
	"github.com/Besi97/cairn-backup/cli/internal/volume"
)

type targetsObserverKey struct{}

// AutoStopEvent distinguishes discovery from successful Docker stop requests.
type AutoStopEvent struct {
	Volume    string
	Kind      string // candidates, paused, or stopped
	Consumers []volume.Consumer
}

func WithTargetsObserver(ctx context.Context, observe func(AutoStopEvent)) context.Context {
	return context.WithValue(ctx, targetsObserverKey{}, observe)
}

type helperCleanupFailure struct {
	primary error
	cleanup error
}

func (e *helperCleanupFailure) Error() string { return e.cleanup.Error() }

// Run retains the original interface for callers that do not need to report
// cleanup independently.
func Run(ctx context.Context, spec Spec, diagnostics io.Writer) (borg.Result, error) {
	result, err, cleanup := RunWithCleanup(ctx, spec, diagnostics)
	if result.Outcome == borg.Interrupted && cleanup != nil {
		cleanup = &borg.SecondaryError{Err: cleanup}
	}
	return result, errors.Join(err, cleanup)
}

// RunWithCleanup preserves the backup outcome independently of restart errors.
func RunWithCleanup(ctx context.Context, spec Spec, diagnostics io.Writer) (result borg.Result, runErr, cleanupErr error) {
	return runWithCleanup(ctx, spec, diagnostics, 10*time.Second)
}

const maxStopTargets = 16

func runWithCleanup(ctx context.Context, spec Spec, diagnostics io.Writer, restartTimeout time.Duration) (result borg.Result, runErr, cleanupErr error) {
	ctx, err := dockertarget.Capture(ctx)
	if err != nil {
		outcome := borg.Failure
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			outcome = borg.Interrupted
		}
		return borg.Result{Outcome: outcome, ExitCode: -1}, err, nil
	}
	if spec.Remote == nil && (spec.AutoStop || len(spec.StopContainers) != 0) {
		if os.Getenv("CAIRN_DOCKER_TRUST_SHARED_PATHS") != "1" {
			return borg.Result{Outcome: borg.Failure, ExitCode: -1}, errors.New("Docker helper requires CAIRN_DOCKER_TRUST_SHARED_PATHS=1 after verifying the daemon shares host paths"), nil
		}
		if err := dockertarget.RequireUnix(ctx); err != nil {
			outcome := borg.Failure
			if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
				outcome = borg.Interrupted
			}
			return borg.Result{Outcome: outcome, ExitCode: -1}, err, nil
		}
	}
	consumers := make(map[string]volume.Consumer)
	report := func(kind string, rows []volume.Consumer) {
		if kind == "paused" {
			for _, row := range rows {
				fmt.Fprintf(diagnostics, "Auto-stop skipped paused container %s (%s)\n", config.DisplayText(row.Name), config.DisplayText(row.ID))
			}
		}
		if observe, ok := ctx.Value(targetsObserverKey{}).(func(AutoStopEvent)); ok {
			observe(AutoStopEvent{Volume: spec.Volume, Kind: kind, Consumers: rows})
		}
	}
	if spec.AutoStop {
		result = borg.Result{Outcome: borg.Failure, ExitCode: -1}
		if len(spec.StopContainers) != 0 {
			runErr = errors.New("auto stop and explicit stop targets are mutually exclusive")
			return
		}
		if spec.IntentStore == nil || (spec.Remote == nil && os.Getenv("CAIRN_DOCKER_TRUST_SHARED_PATHS") != "1") {
			runErr = errors.New("container stops require a locked workflow and trusted local Docker socket")
			return
		}
		rows, err := volume.Discover(ctx, spec.Volume)
		if err != nil {
			runErr = fmt.Errorf("discover stop targets: %w", err)
			if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
				result.Outcome = borg.Interrupted
			}
			return
		}
		seen := make(map[string]bool)
		var targets, paused []volume.Consumer
		for _, row := range rows {
			if !seen[row.ID] && (row.Running || row.Paused) {
				seen[row.ID] = true
				consumers[row.ID] = row
				if row.Paused {
					paused = append(paused, row)
				} else {
					spec.StopContainers = append(spec.StopContainers, row.ID)
					targets = append(targets, row)
				}
			}
		}
		report("candidates", targets)
		report("paused", paused)
	}
	if len(spec.StopContainers) == 0 {
		result, runErr = runHelper(ctx, spec, diagnostics)
		var helperCleanup *helperCleanupFailure
		if errors.As(runErr, &helperCleanup) {
			runErr, cleanupErr = helperCleanup.primary, helperCleanup.cleanup
		}
		return
	}
	result = borg.Result{Outcome: borg.Failure, ExitCode: -1}
	if !spec.AutoStop && len(spec.StopContainers) > maxStopTargets {
		runErr = errors.New("too many stop targets")
		return
	}
	if spec.IntentStore == nil {
		runErr = errors.New("container stops require a locked workflow")
		return
	}
	dockerCommand := func(args ...string) *exec.Cmd {
		return exec.Command("docker", dockertarget.Args(ctx, args...)...)
	}
	record := helperintent.Record{Version: 1, HelperState: "not_created"}
	record.DockerContext = dockertarget.Selected(ctx).Context
	record.DockerHostSHA256 = dockertarget.Selected(ctx).HostHash
	var random [16]byte
	if _, runErr = rand.Read(random[:]); runErr != nil {
		return
	}
	record.Helper = "cairn-helper-" + hex.EncodeToString(random[:])
	seen := make(map[string]bool)
	for _, target := range spec.StopContainers {
		if target == "" || strings.HasPrefix(target, "-") || strings.ContainsAny(target, "\x00\n\r") {
			runErr = errors.New("invalid container target")
			return
		}
		var out bytes.Buffer
		cmd := dockerCommand("inspect", "--format", "{{.Id}} {{.State.Running}}", target)
		cmd.Stdout, cmd.Stderr = &out, io.Discard
		if runErr = borg.RunOwnedProcess(ctx, cmd); runErr != nil {
			runErr = fmt.Errorf("inspect stop target: %w", runErr)
			if ctx.Err() != nil && errors.Is(runErr, ctx.Err()) {
				result.Outcome = borg.Interrupted
			}
			return
		}
		fields := strings.Fields(out.String())
		if len(fields) != 2 || len(fields[0]) != 64 || (fields[1] != "true" && fields[1] != "false") {
			runErr = errors.New("invalid Docker target inspection")
			return
		}
		if _, err := hex.DecodeString(fields[0]); err != nil || seen[fields[0]] {
			runErr = errors.New("invalid or duplicate resolved container ID")
			return
		}
		seen[fields[0]] = true
		state := "initially_stopped"
		if fields[1] == "true" {
			state = "running"
		}
		record.Targets = append(record.Targets, helperintent.Target{ID: fields[0], State: state})
	}
	intent, err := spec.IntentStore.Begin(spec.ConfigID, spec.Workflow, record.Helper)
	if err != nil {
		runErr = err
		if errors.Is(err, helperintent.ErrUncertain) {
			runErr = errors.Join(err, borg.ErrProcessGroupNotStopped)
		}
		return
	}
	if err = intent.WriteRecord(record); err != nil {
		runErr = err
		return
	}
	spec.intent, spec.record = intent, &record
	defer func() {
		// A helper or client that may still be running can still use the volume.
		if record.HelperState != "not_created" && record.HelperState != "removed" || errors.Is(runErr, borg.ErrProcessGroupNotStopped) || errors.Is(cleanupErr, borg.ErrProcessGroupNotStopped) {
			cleanupErr = errors.Join(cleanupErr, helperintent.ErrRecoveryRequired, borg.ErrProcessGroupNotStopped,
				errors.New("container restart skipped because Docker work may still be running"))
			return
		}
		for i := range record.Targets {
			target := &record.Targets[i]
			if target.State != "stopped" {
				continue
			}
			target.State = "restart_requested"
			if err := intent.WriteRecord(record); err != nil {
				cleanupErr = errors.Join(cleanupErr, err)
				break
			}
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), restartTimeout)
			cmd := dockerCommand("start", target.ID)
			cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
			err := borg.RunOwnedProcess(cleanupCtx, cmd)
			cancel()
			if err != nil {
				if cmd.Process == nil {
					// The request was never issued; preserve the confirmed stop.
					target.State = "stopped"
					if persistErr := intent.WriteRecord(record); persistErr != nil {
						cleanupErr = errors.Join(cleanupErr, err, persistErr)
						break
					}
				}
				cleanupErr = errors.Join(cleanupErr, fmt.Errorf("restart container %s: %w", target.ID, err), helperintent.ErrRecoveryRequired)
				if errors.Is(err, borg.ErrProcessGroupNotStopped) {
					break
				}
				continue
			}
			target.State = "restarted"
			if err := intent.WriteRecord(record); err != nil {
				cleanupErr = errors.Join(cleanupErr, err)
				break
			}
		}
		for _, target := range record.Targets {
			if target.State == "stop_requested" || target.State == "restart_requested" || target.State == "stopped" {
				cleanupErr = errors.Join(cleanupErr, helperintent.ErrRecoveryRequired)
			}
		}
		if cleanupErr == nil {
			cleanupErr = intent.Clear()
		}
	}()
	for i := range record.Targets {
		target := &record.Targets[i]
		if target.State != "running" {
			continue
		}
		if spec.AutoStop {
			var out bytes.Buffer
			cmd := dockerCommand("inspect", "--format", "{{.State.Running}} {{.State.Paused}}", target.ID)
			cmd.Stdout, cmd.Stderr = &out, io.Discard
			if runErr = borg.RunOwnedProcess(ctx, cmd); runErr != nil {
				runErr = fmt.Errorf("recheck stop target: %w", runErr)
				if ctx.Err() != nil && errors.Is(runErr, ctx.Err()) {
					result.Outcome = borg.Interrupted
				}
				return
			}
			fields := strings.Fields(out.String())
			if len(fields) != 2 || (fields[0] != "true" && fields[0] != "false") || (fields[1] != "true" && fields[1] != "false") {
				runErr = errors.New("invalid Docker target state")
				return
			}
			if fields[0] == "false" || fields[1] == "true" {
				target.State = "skipped"
				if runErr = intent.WriteRecord(record); runErr != nil {
					return
				}
				if fields[1] == "true" {
					report("paused", []volume.Consumer{consumers[target.ID]})
				}
				continue
			}
		}
		target.State = "stop_requested"
		if runErr = intent.WriteRecord(record); runErr != nil {
			return
		}
		cmd := dockerCommand("stop", target.ID)
		cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
		if runErr = borg.RunOwnedProcess(ctx, cmd); runErr != nil {
			runErr = errors.Join(fmt.Errorf("stop container %s: %w", target.ID, runErr), helperintent.ErrRecoveryRequired)
			if ctx.Err() != nil && errors.Is(runErr, ctx.Err()) {
				result.Outcome = borg.Interrupted
			}
			return
		}
		target.State = "stopped"
		if runErr = intent.WriteRecord(record); runErr != nil {
			return
		}
		if spec.AutoStop {
			report("stopped", []volume.Consumer{consumers[target.ID]})
		}
	}
	result, runErr = runHelper(ctx, spec, diagnostics)
	var helperCleanup *helperCleanupFailure
	if errors.As(runErr, &helperCleanup) {
		runErr, cleanupErr = helperCleanup.primary, helperCleanup.cleanup
	}
	return
}
