package workflow

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
	"github.com/Besi97/cairn-backup/cli/internal/helperintent"
	"github.com/Besi97/cairn-backup/cli/internal/runlock"
)

func TestPreCanceledLockedWorkflow(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// No usable environment or identity: cancellation must win before IO.
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", "")
	result, err := (Executor{}).RunLocked(ctx, runlock.Identity{}, Plan{})
	if !errors.Is(err, context.Canceled) || result.Outcome != borg.Interrupted {
		t.Fatalf("pre-canceled: %+v, %v", result, err)
	}
}

func TestLockedWorkflowRejectsUncertainHelper(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv("XDG_STATE_HOME", base)
	path := filepath.Join(base, "config")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	id, err := runlock.Config(path)
	if err != nil {
		t.Fatal(err)
	}
	intents, err := helperintent.OpenDefault()
	if err != nil {
		t.Fatal(err)
	}
	defer intents.Close()
	marker, err := intents.Begin(id.Digest(), "nightly", "cairn-helper-test")
	if err != nil {
		t.Fatal(err)
	}
	result, err := (Executor{}).RunLocked(t.Context(), id, Plan{Name: "nightly"})
	if !errors.Is(err, helperintent.ErrUncertain) || result.Outcome != borg.Failure {
		t.Fatalf("uncertain helper: %+v, %v", result, err)
	}
	// The workflow guard remains local even though the agent guard covers the
	// entire configuration. An unrelated workflow must not be serialized.
	result, err = (Executor{}).RunLocked(t.Context(), id, Plan{Name: "weekly"})
	if err != nil || result.Outcome != borg.Success {
		t.Fatalf("unrelated workflow: %+v, %v", result, err)
	}
	if !errors.Is(intents.CheckConfig(id.Digest()), helperintent.ErrUncertain) {
		t.Fatal("agent guard must still block the affected configuration")
	}
	if err := marker.Clear(); err != nil {
		t.Fatal(err)
	}
	result, err = (Executor{}).RunLocked(t.Context(), id, Plan{Name: "nightly"})
	if err != nil || result.Outcome != borg.Success {
		t.Fatalf("after confirmed cleanup: %+v, %v", result, err)
	}
}

func TestLockedWorkflowRequiresInheritance(t *testing.T) {
	base := t.TempDir()
	runtime := filepath.Join(base, "runtime")
	if err := os.Mkdir(runtime, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	path := filepath.Join(base, "config")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	id, err := runlock.Config(path)
	if err != nil {
		t.Fatal(err)
	}
	executor := Executor{Runner: runnerFunc(func(context.Context, borg.Request) (borg.Result, error) {
		t.Fatal("custom runner executed without inheriting locks")
		return borg.Result{}, nil
	})}
	result, err := executor.RunLocked(t.Context(), id, Plan{Name: "nightly"})
	if err == nil || result.Outcome != borg.Failure {
		t.Fatalf("custom runner: %+v, %v", result, err)
	}
	store, err := runlock.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	lock, err := store.Workflow(id, "nightly")
	if err != nil {
		t.Fatal("setup failure leaked lock:", err)
	}
	lock.Close()
}

func TestOrdinaryWorkflowWithoutPersistentState(t *testing.T) {
	base := t.TempDir()
	runtime := filepath.Join(base, "runtime")
	if err := os.Mkdir(runtime, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", "")
	path := filepath.Join(base, "config")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	id, err := runlock.Config(path)
	if err != nil {
		t.Fatal(err)
	}
	result, err := (Executor{}).RunLocked(t.Context(), id, Plan{Name: "ordinary"})
	if err != nil || result.Outcome != borg.Success {
		t.Fatalf("ordinary workflow: %+v %v", result, err)
	}
}
