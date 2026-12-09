// Package dockertarget preserves Docker CLI context and environment precedence.
package dockertarget

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
)

// Args never overrides DOCKER_CONTEXT. When only DOCKER_HOST is set, passing it
// explicitly is equivalent to Docker's own selection and supports older tests.
func Args(args ...string) []string {
	if host := os.Getenv("DOCKER_HOST"); host != "" && os.Getenv("DOCKER_CONTEXT") == "" {
		return append([]string{"--host", host}, args...)
	}
	return args
}

// RequireUnix enforces the existing local helper guard on the selected endpoint.
func RequireUnix(ctx context.Context) error {
	host := os.Getenv("DOCKER_HOST")
	if host == "" || os.Getenv("DOCKER_CONTEXT") != "" {
		var out bytes.Buffer
		cmd := exec.Command("docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
		cmd.Stdout = &out
		if err := borg.RunOwnedProcess(ctx, cmd); err != nil {
			return errors.New("cannot inspect selected Docker context; configure docker_remote for a remote daemon")
		}
		host = strings.TrimSpace(out.String())
	}
	if !strings.HasPrefix(host, "unix:///") {
		return errors.New("local Docker helper requires a Unix socket; configure docker_remote for a remote daemon")
	}
	return nil
}
