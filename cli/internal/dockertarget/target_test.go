package dockertarget

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
)

func TestLookupPreservesLifecycleErrorsWithoutOutput(t *testing.T) {
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", "")
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded, borg.ErrProcessGroupNotStopped} {
		secret := errors.Join(cause, errors.New("sensitive credential path"))
		run := func(context.Context, *exec.Cmd) error { return secret }
		_, err := capture(context.Background(), run)
		if !errors.Is(err, cause) || strings.Contains(err.Error(), "sensitive") {
			t.Fatalf("capture: %v", err)
		}
		ctx := context.WithValue(context.Background(), key{}, Target{Context: "selected"})
		err = requireUnix(ctx, run)
		if !errors.Is(err, cause) || strings.Contains(err.Error(), "sensitive") {
			t.Fatalf("inspect: %v", err)
		}
	}
}

func TestDefaultContextUsesDockerHost(t *testing.T) {
	t.Setenv("DOCKER_CONTEXT", "default")
	t.Setenv("DOCKER_HOST", "unix:///selected.sock")
	ctx, err := Capture(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	target := Selected(ctx)
	if target.Context != "" || target.Host != "unix:///selected.sock" || target.HostHash == "" {
		t.Fatalf("selected target = %+v", target)
	}
}

func TestRejectCredentialBearingDockerHost(t *testing.T) {
	t.Setenv("DOCKER_CONTEXT", "")
	for _, host := range []string{"ssh://user:secret@example.org", "tcp://example.org:2376?token=secret"} {
		t.Setenv("DOCKER_HOST", host)
		_, err := Capture(context.Background())
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("error = %v", err)
		}
	}
}
