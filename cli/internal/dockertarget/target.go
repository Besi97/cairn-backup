// Package dockertarget captures Docker's selected endpoint for a task.
package dockertarget

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"strings"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
)

type key struct{}

// lookupError keeps process lifecycle errors without exposing subprocess text.
type lookupError struct {
	message string
	err     error
}

func (e *lookupError) Error() string { return e.message }
func (e *lookupError) Unwrap() error { return e.err }

// Target pins either an explicit context or DOCKER_HOST. Host is never persisted.
type Target struct {
	Context  string
	Host     string
	HostHash string
}

// Capture respects Docker's DOCKER_CONTEXT-over-DOCKER_HOST precedence.
func Capture(ctx context.Context) (context.Context, error) {
	return capture(ctx, borg.RunOwnedProcess)
}

func capture(ctx context.Context, run func(context.Context, *exec.Cmd) error) (context.Context, error) {
	if _, ok := ctx.Value(key{}).(Target); ok {
		return ctx, nil
	}
	target := Target{Context: os.Getenv("DOCKER_CONTEXT")}
	if target.Context == "" || target.Context == "default" {
		target.Host = os.Getenv("DOCKER_HOST")
		if target.Host != "" {
			target.Context = ""
		}
		if target.Host == "" {
			if target.Context == "default" {
				return context.WithValue(ctx, key{}, target), nil
			}
			var out bytes.Buffer
			cmd := exec.Command("docker", "context", "show")
			cmd.Stdout = &out
			if err := run(ctx, cmd); err != nil {
				return ctx, &lookupError{"cannot determine selected Docker context", err}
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
		endpoint, err := url.Parse(target.Host)
		if err != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" {
			return ctx, errors.New("invalid DOCKER_HOST; configure a Docker context without embedded credentials")
		}
		if endpoint.User != nil {
			if _, hasPassword := endpoint.User.Password(); hasPassword {
				return ctx, errors.New("DOCKER_HOST must not contain credentials; configure Docker transport authentication separately")
			}
		}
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
	return requireUnix(ctx, borg.RunOwnedProcess)
}

func requireUnix(ctx context.Context, run func(context.Context, *exec.Cmd) error) error {
	target := Selected(ctx)
	host := target.Host
	if target.Context != "" {
		var out bytes.Buffer
		cmd := exec.Command("docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}", target.Context)
		cmd.Stdout = &out
		if err := run(ctx, cmd); err != nil {
			return &lookupError{"cannot inspect selected Docker context; configure docker_remote for a remote daemon", err}
		}
		host = strings.TrimSpace(out.String())
	}
	if !strings.HasPrefix(host, "unix:///") {
		return errors.New("local Docker helper requires a Unix socket; configure docker_remote for a remote daemon")
	}
	return nil
}
