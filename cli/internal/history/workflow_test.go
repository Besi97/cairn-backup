package history_test

import (
	"context"
	"testing"
	"time"

	"github.com/Besi97/cairn-backup/cli/internal/history"
	"github.com/Besi97/cairn-backup/cli/internal/lifecycle"
	"github.com/Besi97/cairn-backup/cli/internal/workflow"
)

func TestExecutorCleanupHistory(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := history.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := lifecycle.WithObserver(context.Background(), s.Observe)
	plan := workflow.Plan{Name: "cleanup", Stages: [][]workflow.Task{{
		{Type: "command", Command: &workflow.Command{Program: "/bin/false", Timeout: time.Second}},
	}}, OnFailure: []workflow.Task{
		{Type: "command", Command: &workflow.Command{Program: "/bin/true", Timeout: time.Second}},
		{Type: "command", Command: &workflow.Command{Program: "/bin/false", Timeout: time.Second}},
	}}
	result, err := (workflow.Executor{}).Run(ctx, plan)
	if err == nil || len(result.Cleanup) != 2 || lifecycle.Err(ctx) != nil {
		t.Fatalf("result=%+v err=%v delivery=%v", result, err, lifecycle.Err(ctx))
	}
	runs, err := s.List()
	if err != nil || len(runs) != 1 || runs[0].Outcome != lifecycle.Failure ||
		runs[0].Cleanup.Success != 1 || runs[0].Cleanup.Failure != 1 || runs[0].Incomplete || runs[0].Partial {
		t.Fatalf("history=%+v err=%v", runs, err)
	}
}
