package dockerhelper

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
)

func TestBindValidationBeforeStops(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "alias")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	// No Docker executable is available: invalid selections must fail before
	// discovery or explicit stop requests, without touching source paths.
	t.Setenv("PATH", dir)
	for _, auto := range []bool{false, true} {
		for _, spec := range []Spec{
			{Volume: "data", BindSource: dir},
			{},
			{BindSource: filepath.Join(dir, "missing")},
			{BindSource: "relative"},
			{BindSource: link},
		} {
			spec.AutoStop = auto
			if !auto {
				spec.StopContainers = []string{"app"}
			}
			var out bytes.Buffer
			result, err, cleanup := RunWithCleanup(context.Background(), spec, &out)
			if result.Outcome != borg.Failure || err == nil || cleanup != nil || out.Len() != 0 {
				t.Fatalf("invalid source: %+v %v %v %s", result, err, cleanup, &out)
			}
		}
	}
}
