package dockerhelper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
	"github.com/Besi97/cairn-backup/cli/internal/helperintent"
)

func TestQuiesceLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		outcome    borg.Outcome
		primary    bool
		cleanup    bool
		marker     bool
		helper     bool
		restartA   bool
		restartB   bool
	}{
		{"success", "", borg.Success, false, false, false, true, true, true},
		{"partial stop", "stop-fail", borg.Failure, true, true, true, false, true, false},
		{"backup failure", "backup-fail", borg.Failure, true, false, false, true, true, true},
		{"restart failure", "restart-fail", borg.Success, false, true, true, true, true, true},
		{"helper removal failure", "remove-fail", borg.Success, false, true, true, true, false, false},
		{"cancellation", "cancel", borg.Interrupted, true, false, false, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
			t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
			t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "1")
			t.Setenv("DOCKER_HOST", "unix:///test.sock")
			t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
			t.Setenv("TEST_MODE", tc.mode)
			t.Setenv("TEST_LOG", filepath.Join(dir, "log"))
			t.Setenv("TEST_AUDIT", filepath.Join(dir, "audit"))
			t.Setenv("TEST_STATE", filepath.Join(dir, "state", "cairn-helper-intents"))
			t.Setenv("TEST_READY", filepath.Join(dir, "ready"))
			a, b, c := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
			t.Setenv("ID_A", a)
			t.Setenv("ID_B", b)
			t.Setenv("ID_C", c)
			script := `#!/bin/sh
echo "$*" >> "$TEST_LOG"
case "$3" in
 inspect)
   case "$6" in
     one) echo "$ID_A true" ;;
     two) echo "$ID_B true" ;;
     three) echo "$ID_C false" ;;
     *) echo "exited $([ "$TEST_MODE" = backup-fail ] && echo 2 || echo 0)" ;;
   esac ;;
 stop) cat "$TEST_STATE"/*.intent >> "$TEST_AUDIT"; [ "$TEST_MODE" = stop-fail ] && [ "$4" = "$ID_B" ] && exit 1 ;;
 volume|create) : ;;
 start)
   case "$4" in
     --attach) cat >/dev/null; if [ "$TEST_MODE" = cancel ]; then touch "$TEST_READY"; sleep 30; fi; [ "$TEST_MODE" = backup-fail ] && exit 2 ;;
     *) cat "$TEST_STATE"/*.intent >> "$TEST_AUDIT"; [ "$TEST_MODE" = restart-fail ] && [ "$4" = "$ID_A" ] && exit 1 ;;
   esac ;;
 rm) [ "$TEST_MODE" = remove-fail ] && exit 1 ;;
esac
exit 0
`
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			store, err := helperintent.Open(filepath.Join(dir, "state"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			id := strings.Repeat("d", 64)
			spec := Spec{Image: "cairn:test", Volume: "data", ConfigID: id, Workflow: "job", IntentStore: store,
				StopContainers: []string{"one", "two", "three"}, Request: Request{Args: []string{"create"}, Dir: "/cairn-volume"}}
			ctx := context.Background()
			if tc.mode == "cancel" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 15*time.Second)
				defer cancel()
				go func() {
					for ctx.Err() == nil {
						if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
							cancel()
							return
						}
						time.Sleep(10 * time.Millisecond)
					}
				}()
			}
			result, primary, cleanup := RunWithCleanup(ctx, spec, &bytes.Buffer{})
			if result.Outcome != tc.outcome || (primary != nil) != tc.primary || (cleanup != nil) != tc.cleanup {
				t.Fatalf("result %+v, primary %v, cleanup %v", result, primary, cleanup)
			}
			if got := errors.Is(store.CheckConfig(id), helperintent.ErrUncertain); got != tc.marker {
				t.Fatalf("marker retained: %v", got)
			}
			if tc.marker {
				files, err := filepath.Glob(filepath.Join(dir, "state", "cairn-helper-intents", "*.intent"))
				if err != nil || len(files) != 1 {
					t.Fatalf("recovery markers: %v, %v", files, err)
				}
				data, err := os.ReadFile(files[0])
				if err != nil {
					t.Fatal(err)
				}
				var record helperintent.Record
				if err := json.Unmarshal(data, &record); err != nil {
					t.Fatal(err)
				}
				if len(record.Targets) != 3 || record.Targets[0].ID != a || record.Targets[1].ID != b || record.Targets[2].State != "initially_stopped" {
					t.Fatalf("recovery record: %+v", record)
				}
				if tc.mode == "stop-fail" && (record.Targets[0].State != "restarted" || record.Targets[1].State != "stop_requested") {
					t.Fatalf("partial stop record: %+v", record)
				}
				if tc.mode == "restart-fail" && (record.Targets[0].State != "restart_requested" || record.Targets[1].State != "restarted") {
					t.Fatalf("restart failure record: %+v", record)
				}
			}
			data, err := os.ReadFile(filepath.Join(dir, "log"))
			if err != nil {
				t.Fatal(err)
			}
			log := string(data)
			audit, err := os.ReadFile(filepath.Join(dir, "audit"))
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{`"version":1`, `"helper":"cairn-helper-`, `"id":"` + a + `"`, `"id":"` + b + `"`, `"id":"` + c + `"`, `"state":"stop_requested"`} {
				if !bytes.Contains(audit, []byte(want)) {
					t.Fatalf("missing durable state %q: %s", want, audit)
				}
			}
			if tc.restartA && !bytes.Contains(audit, []byte(`"state":"restart_requested"`)) {
				t.Fatalf("restart without durable request: %s", audit)
			}
			for _, check := range []struct {
				needle string
				want   bool
			}{
				{" create ", tc.helper},
				{" start " + a, tc.restartA},
				{" start " + b, tc.restartB},
				{" stop " + c, false},
				{" start " + c, false},
			} {
				if got := strings.Contains(log, check.needle); got != check.want {
					t.Fatalf("%q found %v, want %v; log:\n%s", check.needle, got, check.want, log)
				}
			}
		})
	}
}
