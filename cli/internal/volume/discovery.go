// Package volume discovers Docker volume consumers without changing them.
package volume

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
)

var validName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

type Consumer struct {
	Name, ID, State, Destination, Mode string
}

// DockerError keeps daemon diagnostics separate from the generic error so
// interactive callers can choose whether it is safe to display them.
type DockerError struct {
	Operation string
	Err       error
	Stderr    string
}

func (e *DockerError) Error() string { return fmt.Sprintf("%s: %v", e.Operation, e.Err) }
func (e *DockerError) Unwrap() error { return e.Err }

// Discover returns one row per matching mount, including stopped containers.
func Discover(ctx context.Context, name string) ([]Consumer, error) {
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
		out, err := exec.CommandContext(ctx, "docker", append([]string{"--host", host}, args...)...).Output()
		if err != nil {
			var exit *exec.ExitError
			diagnostic := ""
			if errors.As(err, &exit) {
				diagnostic = strings.TrimSpace(string(exit.Stderr))
			}
			return nil, &DockerError{Operation: operation, Err: err, Stderr: diagnostic}
		}
		return out, nil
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
			State    struct{ Status string }
			Mounts   []struct {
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
					result = append(result, Consumer{strings.TrimPrefix(c.Name, "/"), c.ID, c.State.Status, mount.Destination, mode})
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
