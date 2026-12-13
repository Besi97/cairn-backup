package dockerhelper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Besi97/cairn-backup/cli/internal/helperintent"
)

var testConfigID = strings.Repeat("d", 64)

func TestStopRequiresSharedPathOptIn(t *testing.T) {
	t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "")
	store, err := helperintent.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	err = NewStops(store, testConfigID, "job").Stop(t.Context(), StopSpec{Volume: "data"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "CAIRN_DOCKER_TRUST_SHARED_PATHS=1") {
		t.Fatalf("missing stop trust diagnostic: %v", err)
	}
}

// Only the isolated test process is killed; the fake Docker client never
// contacts a daemon.
func TestStopCrashBoundaryRetainsRequestedState(t *testing.T) {
	if dir := os.Getenv("CAIRN_TEST_STOP_CRASH"); dir != "" {
		os.Setenv("TEST_VICTIM", strconv.Itoa(os.Getpid()))
		store, err := helperintent.Open(filepath.Join(dir, "state"))
		if err != nil {
			t.Fatal(err)
		}
		NewStops(store, testConfigID, "job").Stop(t.Context(), StopSpec{Containers: []string{"one"}}, io.Discard)
		t.Fatal("expected isolated test process to be killed")
	}
	for _, mode := range []string{"before", "after"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			script := `#!/bin/sh
case "$3" in
 inspect) printf '%064d true false\n' 0 ;;
 stop)
   if [ "$TEST_CRASH_MODE" = after ]; then touch "$TEST_ACTION"; fi
   [ "$PPID" = "$TEST_VICTIM" ] || exit 90
   kill -KILL "$TEST_VICTIM" ;;
esac
`
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			child := exec.Command(os.Args[0], "-test.run=^TestStopCrashBoundaryRetainsRequestedState$")
			child.Env = append(os.Environ(), "CAIRN_TEST_STOP_CRASH="+dir, "TEST_CRASH_MODE="+mode,
				"TEST_ACTION="+filepath.Join(dir, "action"), "CAIRN_DOCKER_TRUST_SHARED_PATHS=1",
				"DOCKER_HOST=unix:///test.sock", "PATH="+dir+":"+os.Getenv("PATH"))
			out, err := child.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("child was not killed: %v %s", err, out)
			}
			_, actionErr := os.Stat(filepath.Join(dir, "action"))
			if (actionErr == nil) != (mode == "after") {
				t.Fatalf("fake action: %v", actionErr)
			}
			data := stopLedger(t, dir)
			if !bytes.Contains(data, []byte(`"state":"stop_requested"`)) {
				t.Fatalf("marker after crash: %s", data)
			}
		})
	}
}

func stopLedger(t *testing.T, dir string) []byte {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "state", "cairn-helper-intents", "*.stops"))
	if err != nil || len(files) != 1 {
		t.Fatalf("stop ledgers: %v %v", files, err)
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestStopLedgerLifecycle(t *testing.T) {
	for _, tc := range []struct {
		mode, stopErr, restartErr string
		stateA, stateB            string
		startA, startB            bool
	}{
		{mode: "success", startA: true, startB: true},
		{"partial-stop", "stop container", "manual recovery", "restarted", "stop_requested", true, false},
		{"partial-cancel", "context canceled", "", "", "", true, false},
		{"cancel-in-flight", "context canceled", "manual recovery", "restarted", "stop_requested", true, false},
		{"failed-restart", "", "restart container", "restart_requested", "restarted", true, true},
		{"restart-timeout", "", "deadline exceeded", "restart_requested", "stopped", true, false},
		{"helper-marker", "", "outstanding Docker helper", "stopped", "stopped", false, false},
		{"persist-failure", "persistence failed", "persistence failed", "stop_requested", "", false, false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			dir := t.TempDir()
			stateDir := filepath.Join(dir, "state")
			t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "1")
			t.Setenv("DOCKER_HOST", "unix:///test.sock")
			t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
			t.Setenv("TEST_MODE", tc.mode)
			t.Setenv("TEST_DIR", dir)
			a, b, c := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
			t.Setenv("ID_A", a)
			t.Setenv("ID_B", b)
			t.Setenv("ID_C", c)
			script := `#!/bin/sh
case "$3" in
 inspect)
   case "$8" in
     one|alias|"$ID_A") id=$ID_A ;;
     two|"$ID_B") id=$ID_B ;;
     three|"$ID_C") id=$ID_C ;;
     *) exit 2 ;;
   esac
   if [ "$id" = "$ID_C" ] || [ -e "$TEST_DIR/stopped-$id" ]; then
     echo "$id false false"
   else echo "$id true false"; fi ;;
 stop|start)
   pending=stop_requested
   if [ "$3" = start ]; then pending=restart_requested; fi
   grep -q "\"id\":\"$4\",\"state\":\"$pending\"" "$TEST_DIR"/state/cairn-helper-intents/*.stops || exit 90
   echo "$3 $4" >> "$TEST_DIR/log"
   case "$TEST_MODE:$3:$4" in
     "partial-stop:stop:$ID_B"|"failed-restart:start:$ID_A") exit 1 ;;
     "cancel-in-flight:stop:$ID_B") echo "stop in flight" >&2; exec sleep 30 ;;
     "restart-timeout:start:$ID_A") exec sleep 30 ;;
   esac
   case "$3" in
     stop) touch "$TEST_DIR/stopped-$4"; echo "stop confirmation" >&2 ;;
     start) rm "$TEST_DIR/stopped-$4" ;;
   esac ;;
 *) exit 2 ;;
esac
`
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			store, err := helperintent.Open(stateDir)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			stops := NewStops(store, testConfigID, "job")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var diagnostics io.Writer = io.Discard
			if tc.mode == "persist-failure" {
				diagnostics = writerFunc(func(p []byte) (int, error) { return len(p), store.Close() })
			}
			if tc.mode == "cancel-in-flight" {
				diagnostics = writerFunc(func(p []byte) (int, error) {
					if bytes.Contains(p, []byte("stop in flight")) {
						cancel()
					}
					return len(p), nil
				})
			}
			first := StopSpec{Containers: []string{"one", "alias", "three"}}
			second := StopSpec{Containers: []string{a, "two", "three"}}
			stopErr := stops.Stop(ctx, first, diagnostics)
			if stopErr == nil {
				if tc.mode == "partial-cancel" {
					cancel()
				}
				stopErr = stops.Stop(ctx, second, diagnostics)
			}
			assertError(t, stopErr, tc.stopErr)
			if tc.mode == "helper-marker" {
				if _, err := store.Begin(testConfigID, "job", "cairn-test"); err != nil {
					t.Fatal(err)
				}
			}
			restartCtx := context.WithoutCancel(ctx)
			if tc.mode == "restart-timeout" {
				var cancel context.CancelFunc
				restartCtx, cancel = context.WithTimeout(restartCtx, time.Second)
				defer cancel()
			}
			assertError(t, stops.Restart(restartCtx, io.Discard), tc.restartErr)
			log, err := os.ReadFile(filepath.Join(dir, "log"))
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range []struct {
				line string
				want bool
			}{{"stop " + a, true}, {"stop " + c, false}, {"start " + a, tc.startA}, {"start " + b, tc.startB}, {"start " + c, false}} {
				want := 0
				if entry.want {
					want = 1
				}
				if strings.Count(string(log), entry.line+"\n") != want {
					t.Fatalf("expected %d %q; got:\n%s", want, entry.line, log)
				}
			}
			reopened, err := helperintent.Open(stateDir)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			if guarded := errors.Is(reopened.CheckWorkflow(testConfigID, "job"), helperintent.ErrUncertain); guarded != (tc.restartErr != "") {
				t.Fatalf("workflow guarded = %t", guarded)
			}
			if tc.stateA != "" {
				data := stopLedger(t, dir)
				var ledger struct{ Targets []helperintent.Target }
				if err := json.Unmarshal(data, &ledger); err != nil {
					t.Fatal(err)
				}
				want := []helperintent.Target{{ID: a, State: tc.stateA}}
				if tc.stateB != "" {
					want = append(want, helperintent.Target{ID: b, State: tc.stateB})
				}
				if !slices.Equal(ledger.Targets, want) {
					t.Fatalf("unexpected ledger: %s", data)
				}
			}
		})
	}
}

type writerFunc func([]byte) (int, error)

func (w writerFunc) Write(p []byte) (int, error) { return w(p) }

func assertError(t *testing.T, err error, want string) {
	t.Helper()
	if (err != nil) != (want != "") || err != nil && !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v; want %q", err, want)
	}
}
