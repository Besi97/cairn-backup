package dockerhelper

import (
	"bytes"
	"context"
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

type StopSpec struct {
	Containers         []string
	Volume, BindSource string
}

func (s StopSpec) Source() string {
	if s.BindSource != "" {
		return s.BindSource
	}
	return s.Volume
}

// Stops belongs to a locked run. Stages serialize its use; it never reads or
// replays an earlier run's ledger.
type Stops struct {
	store                    *helperintent.Store
	configID, workflow, host string
	intent                   *helperintent.Intent
	targets                  []helperintent.Target
	seen                     map[string]bool // ID -> whether this run stopped it
	persistErr               error
}

func NewStops(store *helperintent.Store, configID, workflow string) *Stops {
	return &Stops{store: store, configID: configID, workflow: workflow, seen: make(map[string]bool)}
}

func (s *Stops) persist() error {
	var err error
	if s.intent == nil {
		s.intent, err = s.store.BeginStops(s.configID, s.workflow, s.targets)
	} else {
		err = s.intent.WriteStops(s.targets)
	}
	if err != nil {
		s.persistErr = errors.Join(helperintent.ErrRecoveryRequired, helperintent.ErrPersistence, err)
	}
	return s.persistErr
}

func (s *Stops) docker(ctx context.Context, stdout, stderr io.Writer, args ...string) (issued bool, err error) {
	cmd := exec.Command("docker", append([]string{"--host", s.host}, args...)...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err = borg.RunOwnedProcess(ctx, cmd)
	return cmd.Process != nil, err
}

func (s *Stops) inspect(ctx context.Context, target string, diagnostics io.Writer) (volume.Consumer, error) {
	if !volumeName.MatchString(target) {
		return volume.Consumer{}, errors.New("invalid container target")
	}
	var out bytes.Buffer
	if _, err := s.docker(ctx, &out, diagnostics, "inspect", "--type", "container", "--format",
		"{{.Id}} {{.State.Running}} {{.State.Paused}}", target); err != nil {
		return volume.Consumer{}, fmt.Errorf("inspect stop target: %w", err)
	}
	fields := strings.Fields(out.String())
	if len(fields) != 3 || len(fields[0]) != 64 ||
		(fields[1] != "true" && fields[1] != "false") || (fields[2] != "true" && fields[2] != "false") {
		return volume.Consumer{}, errors.New("invalid Docker target inspection")
	}
	if _, err := hex.DecodeString(fields[0]); err != nil {
		return volume.Consumer{}, errors.New("invalid resolved container ID")
	}
	return volume.Consumer{ID: fields[0], Name: target, Running: fields[1] == "true", Paused: fields[2] == "true"}, nil
}

// CheckStopTrust checks the opt-in before a workflow can issue Docker stops.
func CheckStopTrust() error {
	if os.Getenv("CAIRN_DOCKER_TRUST_SHARED_PATHS") != "1" {
		return errors.New("docker_stop requires CAIRN_DOCKER_TRUST_SHARED_PATHS=1 after verifying the daemon shares host paths")
	}
	return nil
}

func (s *Stops) Stop(ctx context.Context, spec StopSpec, diagnostics io.Writer) error {
	if s.persistErr != nil {
		return s.persistErr
	}
	if err := CheckStopTrust(); err != nil {
		return err
	}
	host := os.Getenv("DOCKER_HOST")
	if host == "" {
		host = "unix:///var/run/docker.sock"
	}
	if s.store == nil || !strings.HasPrefix(host, "unix:///") || (s.host != "" && s.host != host) {
		return errors.New("docker_stop requires a locked workflow and a trusted local Docker socket")
	}
	s.host = host
	source := spec.Source()
	switch {
	case spec.Volume != "" && spec.BindSource != "", source != "" && len(spec.Containers) != 0,
		source == "" && len(spec.Containers) == 0, len(spec.Containers) > 16:
		return errors.New("docker_stop requires one selector: containers (1–16), volume or bind_source")
	case spec.Volume != "" && !volumeName.MatchString(spec.Volume):
		return errors.New("invalid Docker volume name")
	case spec.BindSource != "":
		if err := volume.BindDirectory(spec.BindSource); err != nil {
			return err
		}
	}
	report := func(kind string, rows []volume.Consumer) {
		if observe, ok := ctx.Value(targetsObserverKey{}).(func(AutoStopEvent)); source != "" && ok {
			observe(AutoStopEvent{Volume: source, Kind: kind, Consumers: rows})
		}
	}
	var targets []volume.Consumer
	if source != "" {
		rows, err := volume.Discover(ctx, source)
		if err != nil {
			return fmt.Errorf("discover stop targets: %w", err)
		}
		seen := make(map[string]bool)
		var candidates, paused []volume.Consumer
		for _, row := range rows {
			if seen[row.ID] {
				continue
			}
			seen[row.ID] = true
			targets = append(targets, row)
			if row.Paused {
				paused = append(paused, row)
			} else if row.Running {
				candidates = append(candidates, row)
			}
		}
		report("candidates", candidates)
		if len(paused) != 0 {
			report("paused", paused)
		}
	} else {
		resolved := make(map[string]bool)
		for _, target := range spec.Containers {
			row, err := s.inspect(ctx, target, diagnostics)
			if err != nil {
				return err
			}
			if !resolved[row.ID] {
				resolved[row.ID] = true
				targets = append(targets, row)
			}
		}
	}
	for _, row := range targets {
		id := row.ID
		if stopped, seen := s.seen[id]; seen {
			if stopped && row.Running {
				return fmt.Errorf("container %s was restarted outside the workflow", id)
			}
			continue
		}
		if row.Running && !row.Paused {
			state, err := s.inspect(ctx, id, diagnostics)
			if err != nil {
				return err
			}
			if state.ID != id {
				return errors.New("Docker stop target changed during discovery")
			}
			row.Running, row.Paused = state.Running, state.Paused
			if row.Paused {
				report("paused", []volume.Consumer{row})
			}
		}
		s.seen[id] = false
		if row.Paused {
			fmt.Fprintf(diagnostics, "Docker stop skipped paused container %s (%s)\n", config.DisplayText(row.Name), config.DisplayText(id))
			continue
		}
		if !row.Running {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		s.targets = append(s.targets, helperintent.Target{ID: id, State: "stop_requested"})
		target := &s.targets[len(s.targets)-1]
		if err := s.persist(); err != nil {
			return err
		}
		issued, err := s.docker(ctx, io.Discard, diagnostics, "stop", id)
		if err != nil {
			err = fmt.Errorf("stop container %s: %w", id, err)
			if issued {
				return errors.Join(err, helperintent.ErrRecoveryRequired)
			}
			target.State = "not_stopped"
			return errors.Join(err, s.persist())
		}
		target.State = "stopped"
		if err := s.persist(); err != nil {
			return err
		}
		s.seen[id] = true
		fmt.Fprintf(diagnostics, "Stopped container %s\n", id)
		report("stopped", []volume.Consumer{row})
	}
	return nil
}

func (s *Stops) Restart(ctx context.Context, diagnostics io.Writer) error {
	if s.persistErr != nil || s.intent == nil {
		return s.persistErr
	}
	if err := s.store.CheckHelpers(s.configID, s.workflow); err != nil {
		return errors.Join(fmt.Errorf("container restart blocked by outstanding Docker helper work: %w", err),
			helperintent.ErrRecoveryRequired, borg.ErrProcessGroupNotStopped)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var cleanupErr error
	for i := range s.targets {
		target := &s.targets[i]
		switch target.State {
		case "stop_requested", "restart_requested":
			cleanupErr = errors.Join(cleanupErr, helperintent.ErrRecoveryRequired)
			continue
		case "stopped":
		default:
			continue
		}
		if err := ctx.Err(); err != nil {
			return errors.Join(cleanupErr, err, helperintent.ErrRecoveryRequired)
		}
		target.State = "restart_requested"
		if err := s.persist(); err != nil {
			return errors.Join(cleanupErr, err)
		}
		requestCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		issued, err := s.docker(requestCtx, io.Discard, diagnostics, "start", target.ID)
		cancel()
		if err != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("restart container %s: %w", target.ID, err), helperintent.ErrRecoveryRequired)
			if !issued {
				target.State = "stopped"
				if err := s.persist(); err != nil {
					return errors.Join(cleanupErr, err)
				}
			}
			if errors.Is(err, borg.ErrProcessGroupNotStopped) {
				return cleanupErr
			}
			continue
		}
		target.State = "restarted"
		if err := s.persist(); err != nil {
			return errors.Join(cleanupErr, err)
		}
		fmt.Fprintf(diagnostics, "Restarted container %s\n", target.ID)
	}
	if cleanupErr != nil {
		return cleanupErr
	}
	return s.intent.Clear()
}
