package dockerhelper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
	"github.com/Besi97/cairn-backup/cli/internal/helperintent"
)

// Only the isolated child test process is killed; the fake Docker client never
// contacts a daemon. Both sides of the action boundary must leave a guard.
func TestStopCrashBoundaryRetainsRequestedState(t *testing.T) {
	if dir := os.Getenv("CAIRN_TEST_STOP_CRASH"); dir != "" {
		os.Setenv("TEST_VICTIM", strconv.Itoa(os.Getpid()))
		store, err := helperintent.Open(filepath.Join(dir, "state"))
		if err != nil {
			t.Fatal(err)
		}
		spec := Spec{Image: "cairn:test", Volume: "data", ConfigID: strings.Repeat("d", 64), Workflow: "job",
			IntentStore: store, StopContainers: []string{"one"}, Request: Request{Args: []string{"create"}, Dir: "/cairn-volume"}}
		RunWithCleanup(context.Background(), spec, &bytes.Buffer{})
		t.Fatal("expected isolated test process to be killed")
	}
	for _, mode := range []string{"before", "after"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			script := `#!/bin/sh
case "$3" in
 inspect) printf '%064d true\n' 0 ;;
 stop)
   if [ "$TEST_CRASH_MODE" = after ]; then touch "$TEST_ACTION"; fi
   [ "$PPID" = "$TEST_VICTIM" ] || exit 90
   kill -KILL "$TEST_VICTIM"
   exit 0 ;;
esac
`
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			child := exec.Command(os.Args[0], "-test.run=^TestStopCrashBoundaryRetainsRequestedState$")
			child.Env = append(os.Environ(), "CAIRN_TEST_STOP_CRASH="+dir, "TEST_CRASH_MODE="+mode,
				"TEST_ACTION="+filepath.Join(dir, "action"), "HOME="+dir,
				"XDG_CONFIG_HOME="+filepath.Join(dir, "config"), "XDG_CACHE_HOME="+filepath.Join(dir, "cache"),
				"CAIRN_DOCKER_TRUST_SHARED_PATHS=1", "DOCKER_HOST=unix:///test.sock", "PATH="+dir+":"+os.Getenv("PATH"))
			if err := child.Run(); err == nil {
				t.Fatal("isolated process survived simulated crash")
			}
			_, actionErr := os.Stat(filepath.Join(dir, "action"))
			if (actionErr == nil) != (mode == "after") {
				t.Fatalf("fake action: %v", actionErr)
			}
			store, err := helperintent.Open(filepath.Join(dir, "state"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if !errors.Is(store.CheckWorkflow(strings.Repeat("d", 64), "job"), helperintent.ErrUncertain) {
				t.Fatal("crash did not retain workflow guard")
			}
			files, err := filepath.Glob(filepath.Join(dir, "state", "cairn-helper-intents", "*.intent"))
			if err != nil || len(files) != 1 {
				t.Fatalf("markers: %v %v", files, err)
			}
			data, err := os.ReadFile(files[0])
			if err != nil || !bytes.Contains(data, []byte(`"state":"stop_requested"`)) {
				t.Fatalf("marker after crash: %s %v", data, err)
			}
		})
	}
}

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
		{"restart timeout", "restart-timeout", borg.Success, false, true, true, true, true, true},
		{"cancel and restart timeout", "cancel-timeout", borg.Interrupted, true, true, true, true, true, true},
		{"helper removal failure", "remove-fail", borg.Success, false, true, true, true, false, false},
		{"cancellation", "cancel", borg.Interrupted, true, false, false, true, true, true},
		{"cancel before create", "pre-create-cancel", borg.Interrupted, true, false, false, false, true, true},
		{"cannot persist unissued create", "pre-create-persist-fail", borg.Interrupted, true, true, true, false, false, false},
		{"ambiguous create", "create-fail", borg.Failure, true, true, true, true, false, false},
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
 volume) : ;;
 create) [ "$TEST_MODE" = create-fail ] && exit 1 ;;
 start)
   case "$4" in
     --attach) cat >/dev/null; case "$TEST_MODE" in cancel|cancel-timeout) touch "$TEST_READY"; sleep 30;; esac; [ "$TEST_MODE" = backup-fail ] && exit 2 ;;
     *) cat "$TEST_STATE"/*.intent >> "$TEST_AUDIT"; [ "$TEST_MODE" = restart-fail ] && [ "$4" = "$ID_A" ] && exit 1; case "$TEST_MODE" in restart-timeout|cancel-timeout) [ "$4" = "$ID_A" ] && sleep 30;; esac ;;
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
			if strings.HasPrefix(tc.mode, "pre-create-") {
				cancelCtx, cancel := context.WithCancel(t.Context())
				defer cancel()
				ctx = beforeCreateContext{cancelCtx, filepath.Join(dir, "state", "cairn-helper-intents"), func() {
					if tc.mode == "pre-create-persist-fail" {
						if err := store.Close(); err != nil {
							t.Error(err)
						}
					}
					cancel()
				}}
			}
			if tc.mode == "cancel" || tc.mode == "cancel-timeout" {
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
			timeout := 10 * time.Second
			if strings.HasSuffix(tc.mode, "timeout") {
				timeout = 150 * time.Millisecond
			}
			result, primary, cleanup := runWithCleanup(ctx, spec, &bytes.Buffer{}, timeout)
			if result.Outcome != tc.outcome || (primary != nil) != tc.primary || (cleanup != nil) != tc.cleanup {
				t.Fatalf("result %+v, primary %v, cleanup %v", result, primary, cleanup)
			}
			check, err := helperintent.Open(filepath.Join(dir, "state"))
			if err != nil {
				t.Fatal(err)
			}
			defer check.Close()
			if got := errors.Is(check.CheckConfig(id), helperintent.ErrUncertain); got != tc.marker {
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
				if (tc.mode == "restart-fail" || strings.HasSuffix(tc.mode, "timeout")) && (record.Targets[0].State != "restart_requested" || record.Targets[1].State != "restarted") {
					t.Fatalf("restart failure record: %+v", record)
				}
				if tc.mode == "pre-create-persist-fail" || tc.mode == "create-fail" {
					if record.HelperState != "create_requested" || record.Targets[0].State != "stopped" || record.Targets[1].State != "stopped" ||
						!errors.Is(cleanup, helperintent.ErrRecoveryRequired) || !errors.Is(cleanup, borg.ErrProcessGroupNotStopped) {
						t.Fatalf("uncertain create state: %+v; cleanup: %v", record, cleanup)
					}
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
			if tc.mode == "pre-create-cancel" && !bytes.Contains(audit, []byte(`"helper_state":"not_created","targets":[{"id":"`+a+`","state":"restart_requested"`)) {
				t.Fatalf("restart did not record that create was never issued: %s", audit)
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

// Cancel in RunOwnedProcess's preflight check, after the create intent is
// durable but before Cmd.Start. No timing or daemon behavior is involved.
type beforeCreateContext struct {
	context.Context
	state string
	reach func()
}

func (c beforeCreateContext) Err() error {
	if err := c.Context.Err(); err != nil {
		return err
	}
	files, _ := filepath.Glob(filepath.Join(c.state, "*.intent"))
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err == nil && bytes.Contains(data, []byte(`"helper_state":"create_requested"`)) {
			c.reach()
			break
		}
	}
	return c.Context.Err()
}
