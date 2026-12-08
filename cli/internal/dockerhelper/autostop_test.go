package dockerhelper

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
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
   if [ "$4" = "--type" ]; then
     if [ "$TEST_MODE" = only-paused ]; then
       printf '[{"Id":"%s","Name":"/b","State":{"Status":"paused","Running":true,"Paused":true},"Mounts":[{"Type":"volume","Name":"data","Destination":"/b","RW":false}]}]' "$ID_B"
     else
     printf '[{"Id":"%s","Name":"/a","State":{"Status":"running","Running":true},"Mounts":[{"Type":"volume","Name":"data","Destination":"/a","RW":true},{"Type":"volume","Name":"data","Destination":"/again","RW":false}]},{"Id":"%s","Name":"/b","State":{"Status":"paused","Running":true},"Mounts":[{"Type":"volume","Name":"data","Destination":"/b","RW":false}]},{"Id":"%s","Name":"/c","State":{"Status":"exited","Running":false},"Mounts":[{"Type":"volume","Name":"data","Destination":"/c","RW":true}]}]' "$ID_A" "$ID_B" "$ID_C"
     fi
   elif [ "$5" = '{{.State.Running}} {{.State.Paused}}' ]; then
     case "$TEST_MODE" in
       race-paused) echo "true true" ;;
       race-stopped) echo "false false" ;;
       recheck-fail) exit 1 ;;
       *) echo "true false" ;;
     esac
   elif [ "$4" = "--format" ] && [ "$6" = "$ID_A" -o "$6" = "$ID_B" ]; then
     echo "$6 true"
   else echo "exited 0"; fi ;;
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
			spec := Spec{Image: "cairn:test", Volume: "data", ConfigID: strings.Repeat("d", 64), Workflow: "job", IntentStore: store, AutoStop: true, Request: Request{Args: []string{"create"}, Dir: "/cairn-volume"}}
			ctx := context.Background()
			var events []AutoStopEvent
			ctx = WithTargetsObserver(ctx, func(event AutoStopEvent) { events = append(events, event) })
			if mode == "cancel" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			var diagnostics bytes.Buffer
			result, primary, cleanup := RunWithCleanup(ctx, spec, &diagnostics)
			if mode == "cancel" || mode == "discovery-fail" || mode == "recheck-fail" || mode == "stop-fail" {
				if primary == nil || (cleanup != nil && mode != "stop-fail") {
					t.Fatalf("result %+v: %v %v", result, primary, cleanup)
				}
				if mode == "cancel" && (result.Outcome != borg.Interrupted || !errors.Is(primary, context.Canceled)) {
					t.Fatalf("cancellation: %+v %v", result, primary)
				}
				if mode != "stop-fail" && errors.Is(store.CheckConfig(spec.ConfigID), helperintent.ErrUncertain) {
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
			if primary != nil || cleanup != nil || result.Outcome != borg.Success {
				t.Fatalf("result %+v: %v %v", result, primary, cleanup)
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
