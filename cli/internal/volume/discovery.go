// Package volume discovers Docker volume consumers without changing them.
package volume

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
)

var validName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

type Consumer struct {
	Name, ID, State, Destination, Mode string
	Running, Paused                    bool
}

// DockerError identifies the failed operation without exposing Docker output.
type DockerError struct {
	Operation string
	Err       error
}

func (e *DockerError) Error() string {
	switch {
	case errors.Is(e.Err, context.Canceled):
		return e.Operation + ": canceled"
	case errors.Is(e.Err, context.DeadlineExceeded):
		return e.Operation + ": deadline exceeded"
	case errors.Is(e.Err, exec.ErrNotFound):
		return e.Operation + ": Docker CLI not found"
	default:
		return e.Operation + ": failed; check Docker access and volume/container availability"
	}
}
func (e *DockerError) Unwrap() error { return e.Err }

// Discover returns one row per matching mount, including stopped containers.
func Discover(ctx context.Context, name string) ([]Consumer, error) {
	return discover(ctx, name, borg.RunOwnedProcess)
}

func discover(ctx context.Context, name string, runOwned func(context.Context, *exec.Cmd) error) ([]Consumer, error) {
	if !validName.MatchString(name) {
		return nil, errors.New("invalid Docker volume name")
	}
	host := os.Getenv("DOCKER_HOST")
	if host == "" {
		host = "unix:///var/run/docker.sock"
	}
	if !strings.HasPrefix(host, "unix:///") {
		return nil, errors.New("Docker discovery requires a local Unix socket")
	}
	run := func(operation string, args ...string) ([]byte, error) {
		cmd := exec.Command("docker", append([]string{"--host", host}, args...)...)
		var out bytes.Buffer
		cmd.Stdout = &out
		// Arbitrary daemon output may contain credentials; don't expose it.
		cmd.Stderr = io.Discard
		err := runOwned(ctx, cmd)
		if err != nil {
			return nil, &DockerError{Operation: operation, Err: err}
		}
		return out.Bytes(), nil
	}
	if _, err := run("inspect Docker volume", "volume", "inspect", name); err != nil {
		return nil, err
	}
	ids, err := run("list Docker containers", "ps", "-aq", "--no-trunc", "--filter", "volume="+name)
	if err != nil {
		return nil, err
	}
	var result []Consumer
	// Batches avoid per-container process overhead and command-line size limits.
	// Fail the entire discovery if any container disappears during inspection.
	names := strings.Fields(string(ids))
	for start := 0; start < len(names); start += 128 {
		batch := names[start:min(start+128, len(names))]
		args := append([]string{"inspect", "--type", "container"}, batch...)
		data, err := run("inspect Docker containers", args...)
		if err != nil {
			return nil, err
		}
		var containers []struct {
			ID, Name string
			State    struct {
				Status  string
				Running bool
				Paused  bool
			}
			Mounts []struct {
				Type, Name, Destination string
				RW                      bool
			}
		}
		if err := json.Unmarshal(data, &containers); err != nil || len(containers) != len(batch) {
			return nil, errors.New("invalid Docker container inspection")
		}
		for _, c := range containers {
			for _, mount := range c.Mounts {
				if mount.Type == "volume" && mount.Name == name {
					mode := "read-only"
					if mount.RW {
						mode = "read-write"
					}
					result = append(result, Consumer{Name: strings.TrimPrefix(c.Name, "/"), ID: c.ID, State: c.State.Status, Destination: mount.Destination, Mode: mode, Running: c.State.Running || c.State.Status == "running", Paused: c.State.Paused || c.State.Status == "paused"})
				}
			}
		}
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Name != result[j].Name {
			return result[i].Name < result[j].Name
		}
		return result[i].Destination < result[j].Destination
	})
	return result, nil
}
