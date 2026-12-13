package dockerhelper

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Besi97/cairn-backup/cli/internal/helperintent"
)

func TestAutoStopDiscovery(t *testing.T) {
	for _, mode := range []string{"success", "only-paused", "discovery-fail", "cancel", "race-paused", "race-stopped", "recheck-fail", "stop-fail"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
			t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
			t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "1")
			t.Setenv("DOCKER_HOST", "unix:///test.sock")
			t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
			t.Setenv("TEST_LOG", filepath.Join(dir, "log"))
			t.Setenv("TEST_MODE", mode)
			a, b, c := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
			t.Setenv("ID_A", a)
			t.Setenv("ID_B", b)
			t.Setenv("ID_C", c)
			script := `#!/bin/sh
echo "$*" >> "$TEST_LOG"
case "$3" in
 volume) [ "$TEST_MODE" = discovery-fail ] && exit 1 ;;
 ps) if [ "$TEST_MODE" = only-paused ]; then echo "$ID_B"; else echo "$ID_A $ID_B $ID_C"; fi ;;
 inspect)
   if [ "$6" != "--format" ]; then
     if [ "$TEST_MODE" = only-paused ]; then
       printf '[{"Id":"%s","Name":"/b","State":{"Status":"paused","Running":true,"Paused":true},"Mounts":[{"Type":"volume","Name":"data","Destination":"/b","RW":false}]}]' "$ID_B"
     else
     printf '[{"Id":"%s","Name":"/a","State":{"Status":"running","Running":true},"Mounts":[{"Type":"volume","Name":"data","Destination":"/a","RW":true},{"Type":"volume","Name":"data","Destination":"/again","RW":false}]},{"Id":"%s","Name":"/b","State":{"Status":"paused","Running":true},"Mounts":[{"Type":"volume","Name":"data","Destination":"/b","RW":false}]},{"Id":"%s","Name":"/c","State":{"Status":"exited","Running":false},"Mounts":[{"Type":"volume","Name":"data","Destination":"/c","RW":true}]}]' "$ID_A" "$ID_B" "$ID_C"
     fi
   else
     case "$TEST_MODE" in
       race-paused) echo "$8 true true" ;;
       race-stopped) echo "$8 false false" ;;
       recheck-fail) exit 1 ;;
       *) echo "$8 true false" ;;
     esac
   fi ;;
 stop) [ "$TEST_MODE" = stop-fail ] && exit 1 ;;
 start) [ "$4" = "--attach" ] && cat >/dev/null ;;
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
			stops := NewStops(store, id, "job")
			ctx := context.Background()
			var events []AutoStopEvent
			ctx = WithTargetsObserver(ctx, func(event AutoStopEvent) { events = append(events, event) })
			if mode == "cancel" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			var diagnostics bytes.Buffer
			primary := stops.Stop(ctx, StopSpec{Volume: "data"}, &diagnostics)
			cleanup := stops.Restart(context.WithoutCancel(ctx), &diagnostics)
			if mode == "cancel" || mode == "discovery-fail" || mode == "recheck-fail" || mode == "stop-fail" {
				if primary == nil || (cleanup != nil && mode != "stop-fail") {
					t.Fatalf("stop: %v; restart: %v", primary, cleanup)
				}
				if mode == "cancel" && !errors.Is(primary, context.Canceled) {
					t.Fatalf("cancellation: %v", primary)
				}
				if mode != "stop-fail" && errors.Is(store.CheckConfig(id), helperintent.ErrUncertain) {
					t.Fatal("discovery created marker")
				}
				for _, event := range events {
					if event.Kind == "stopped" {
						t.Fatal("reported unconfirmed stop")
					}
				}
				if mode == "discovery-fail" || mode == "cancel" || mode == "recheck-fail" {
					log, _ := os.ReadFile(filepath.Join(dir, "log"))
					if strings.Contains(string(log), " stop ") || strings.Contains(string(log), " start ") || strings.Contains(string(log), " create ") {
						t.Fatalf("failure changed containers: %s", log)
					}
				}
				return
			}
			if primary != nil || cleanup != nil {
				t.Fatalf("stop: %v; restart: %v", primary, cleanup)
			}
			expectedCandidates := 1
			if mode == "only-paused" {
				expectedCandidates = 0
			}
			if len(events) < 2 || events[0].Kind != "candidates" || len(events[0].Consumers) != expectedCandidates ||
				events[1].Kind != "paused" || len(events[1].Consumers) != 1 || events[1].Consumers[0].ID != b {
				t.Fatalf("events: %+v", events)
			}
			if expectedCandidates == 1 && events[0].Consumers[0].ID != a {
				t.Fatalf("candidates: %+v", events)
			}
			if !strings.Contains(diagnostics.String(), "skipped paused container b") {
				t.Fatalf("paused not reported: %s", &diagnostics)
			}
			log, err := os.ReadFile(filepath.Join(dir, "log"))
			if err != nil {
				t.Fatal(err)
			}
			want := 0
			if mode == "success" {
				want = 1
			}
			if strings.Count(string(log), " stop "+a) != want || strings.Count(string(log), " start "+a) != want {
				t.Fatalf("incorrect lifecycle: %s", log)
			}
			for _, id := range []string{b, c} {
				if strings.Contains(string(log), " stop "+id) || strings.Contains(string(log), " start "+id) {
					t.Fatalf("paused or stopped consumer changed: %s", log)
				}
			}
			if mode == "success" && (len(events) != 3 || events[2].Kind != "stopped" || events[2].Consumers[0].ID != a) {
				t.Fatalf("confirmed stop: %+v", events)
			}
			if mode == "race-paused" && (len(events) != 3 || events[2].Kind != "paused" || events[2].Consumers[0].ID != a) {
				t.Fatalf("paused race: %+v", events)
			}
			if mode == "race-stopped" && len(events) != 2 {
				t.Fatalf("false action reported: %+v", events)
			}
		})
	}
}

// Model an independent stop after Cairn's last inspection. Docker's stop CLI
// can then return success for the already-stopped container. This tests Cairn's
// policy, not any particular daemon's timing or response format.
func TestExternalStopAfterInspection(t *testing.T) {
	for _, auto := range []bool{false, true} {
		name := "explicit"
		if auto {
			name = "auto"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
			t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
			t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "1")
			t.Setenv("DOCKER_HOST", "unix:///test.sock")
			t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
			t.Setenv("TEST_STATE", filepath.Join(dir, "container-state"))
			t.Setenv("TEST_LOG", filepath.Join(dir, "log"))
			id := strings.Repeat("a", 64)
			t.Setenv("ID_A", id)
			if err := os.WriteFile(filepath.Join(dir, "container-state"), []byte("running\n"), 0600); err != nil {
				t.Fatal(err)
			}
			script := `#!/bin/sh
case "$3" in
 volume|create|rm) : ;;
 ps) echo "$ID_A" ;;
 inspect)
   if [ "$6" != "--format" ]; then
     printf '[{"Id":"%s","Name":"/app","State":{"Status":"running","Running":true},"Mounts":[{"Type":"volume","Name":"data","Destination":"/data","RW":true}]}]' "$ID_A"
   else echo "$ID_A true false"; fi ;;
 stop)
   # Simulate the independent actor winning immediately before Docker handles
   # Cairn's stop request, which then succeeds without changing the state.
   echo stopped > "$TEST_STATE"
   echo "external stop; Docker stop succeeded" >> "$TEST_LOG" ;;
 start)
   if [ "$4" = "--attach" ]; then cat >/dev/null
   else
     [ "$(cat "$TEST_STATE")" = stopped ] || exit 1
     echo "Cairn restart" >> "$TEST_LOG"
     echo running > "$TEST_STATE"
   fi ;;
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
			stops := NewStops(store, strings.Repeat("d", 64), "job")
			spec := StopSpec{Volume: "data"}
			if !auto {
				spec = StopSpec{Containers: []string{"app"}}
			}
			var events []AutoStopEvent
			ctx := WithTargetsObserver(context.Background(), func(event AutoStopEvent) { events = append(events, event) })
			if err := stops.Stop(ctx, spec, &bytes.Buffer{}); err != nil {
				t.Fatal(err)
			}
			if err := stops.Restart(ctx, &bytes.Buffer{}); err != nil {
				t.Fatal(err)
			}
			log, err := os.ReadFile(filepath.Join(dir, "log"))
			if err != nil || string(log) != "external stop; Docker stop succeeded\nCairn restart\n" {
				t.Fatalf("unexpected lifecycle: %q %v", log, err)
			}
			state, err := os.ReadFile(filepath.Join(dir, "container-state"))
			if err != nil || string(state) != "running\n" {
				t.Fatalf("final state: %q %v", state, err)
			}
			if auto && (len(events) != 2 || events[1].Kind != "stopped" || events[1].Consumers[0].ID != id) {
				t.Fatalf("successful request event: %+v", events)
			}
			if !auto && len(events) != 0 {
				t.Fatalf("unexpected auto-stop events: %+v", events)
			}
		})
	}
}
