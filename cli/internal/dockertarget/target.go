// Package dockertarget captures Docker's selected endpoint for a task.
package dockertarget

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"strings"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
)

type key struct{}

// Target pins either an explicit context or DOCKER_HOST. Host is never persisted.
type Target struct {
	Context  string
	Host     string
	HostHash string
}

// Capture respects Docker's DOCKER_CONTEXT-over-DOCKER_HOST precedence.
func Capture(ctx context.Context) (context.Context, error) {
	if _, ok := ctx.Value(key{}).(Target); ok {
		return ctx, nil
	}
	target := Target{Context: os.Getenv("DOCKER_CONTEXT")}
	if target.Context == "" {
		target.Host = os.Getenv("DOCKER_HOST")
		if target.Host == "" {
			var out bytes.Buffer
			cmd := exec.Command("docker", "context", "show")
			cmd.Stdout = &out
			if err := borg.RunOwnedProcess(ctx, cmd); err != nil {
				return ctx, errors.New("cannot determine selected Docker context")
			}
			target.Context = strings.TrimSpace(out.String())
		}
	}
	if target.Context == "" && target.Host == "" {
		return ctx, errors.New("selected Docker context is empty")
	}
	if strings.ContainsAny(target.Context, "\x00\r\n") || strings.HasPrefix(target.Context, "-") {
		return ctx, errors.New("invalid Docker context")
	}
	if target.Host != "" {
		digest := sha256.Sum256([]byte(target.Host))
		target.HostHash = hex.EncodeToString(digest[:])
	}
	return context.WithValue(ctx, key{}, target), nil
}

func Selected(ctx context.Context) Target {
	target, _ := ctx.Value(key{}).(Target)
	return target
}

func Args(ctx context.Context, args ...string) []string {
	target := Selected(ctx)
	if target.Context != "" {
		return append([]string{"--context", target.Context}, args...)
	}
	return append([]string{"--host", target.Host}, args...)
}

// RequireUnix enforces the existing local helper guard on the pinned endpoint.
func RequireUnix(ctx context.Context) error {
	target := Selected(ctx)
	host := target.Host
	if target.Context != "" {
		var out bytes.Buffer
		cmd := exec.Command("docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}", target.Context)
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
