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
	run := func(args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, "docker", append([]string{"--host", host}, args...)...).Output()
	}
	if _, err := run("volume", "inspect", name); err != nil {
		return nil, fmt.Errorf("inspect Docker volume: %w", err)
	}
	ids, err := run("ps", "-aq", "--no-trunc", "--filter", "volume="+name)
	if err != nil {
		return nil, fmt.Errorf("list Docker containers: %w", err)
	}
	var result []Consumer
	// Inspect individually to avoid argument limits and fail rather than silently
	// presenting an incomplete result if a container disappears.
	for _, id := range strings.Fields(string(ids)) {
		data, err := run("inspect", "--type", "container", id)
		if err != nil {
			return nil, fmt.Errorf("inspect Docker container: %w", err)
		}
		var containers []struct {
			ID, Name string
			State    struct{ Status string }
			Mounts   []struct {
				Type, Name, Destination string
				RW                      bool
			}
		}
		if err := json.Unmarshal(data, &containers); err != nil || len(containers) != 1 {
			return nil, errors.New("invalid Docker container inspection")
		}
		c := containers[0]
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
	sort.Slice(result, func(i, j int) bool {
		if result[i].Name != result[j].Name {
			return result[i].Name < result[j].Name
		}
		return result[i].Destination < result[j].Destination
	})
	return result, nil
}
