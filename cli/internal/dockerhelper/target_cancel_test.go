package dockerhelper

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
)

func TestCanceledContextLookupInterruptsTask(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\nexec sleep 30\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result, err, cleanup := RunWithCleanup(ctx, Spec{}, io.Discard)
	if result.Outcome != borg.Interrupted || !errors.Is(err, context.Canceled) || cleanup != nil {
		t.Fatalf("result=%+v err=%v cleanup=%v", result, err, cleanup)
	}
}
