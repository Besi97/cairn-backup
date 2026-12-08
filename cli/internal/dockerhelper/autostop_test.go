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
	"github.com/Besi97/cairn-backup/cli/internal/volume"
)

func TestAutoStopDiscovery(t *testing.T) {
	for _, mode := range []string{"success", "discovery-fail", "cancel"} {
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
 ps) echo "$ID_A $ID_B $ID_C" ;;
 inspect)
   if [ "$4" = "--type" ]; then
     printf '[{"Id":"%s","Name":"/a","State":{"Status":"running","Running":true},"Mounts":[{"Type":"volume","Name":"data","Destination":"/a","RW":true},{"Type":"volume","Name":"data","Destination":"/again","RW":false}]},{"Id":"%s","Name":"/b","State":{"Status":"paused","Running":true},"Mounts":[{"Type":"volume","Name":"data","Destination":"/b","RW":false}]},{"Id":"%s","Name":"/c","State":{"Status":"exited","Running":false},"Mounts":[{"Type":"volume","Name":"data","Destination":"/c","RW":true}]}]' "$ID_A" "$ID_B" "$ID_C"
   elif [ "$4" = "--format" ] && [ "$6" = "$ID_A" -o "$6" = "$ID_B" ]; then
     echo "$6 true"
   else echo "exited 0"; fi ;;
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
			var got []volume.Consumer
			ctx = WithTargetsObserver(ctx, func(_ string, rows []volume.Consumer) { got = rows })
			if mode == "cancel" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			result, primary, cleanup := RunWithCleanup(ctx, spec, &bytes.Buffer{})
			if mode != "success" {
				if primary == nil || cleanup != nil {
					t.Fatalf("result %+v: %v %v", result, primary, cleanup)
				}
				if mode == "cancel" && (result.Outcome != borg.Interrupted || !errors.Is(primary, context.Canceled)) {
					t.Fatalf("cancellation: %+v %v", result, primary)
				}
				if errors.Is(store.CheckConfig(spec.ConfigID), helperintent.ErrUncertain) {
					t.Fatal("discovery created marker")
				}
				return
			}
			if primary != nil || cleanup != nil || result.Outcome != borg.Success {
				t.Fatalf("result %+v: %v %v", result, primary, cleanup)
			}
			if len(got) != 2 || got[0].ID != a || got[1].ID != b || got[1].Mode != "read-only" {
				t.Fatalf("targets: %+v", got)
			}
			log, err := os.ReadFile(filepath.Join(dir, "log"))
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{a, b} {
				if strings.Count(string(log), " stop "+id) != 1 || strings.Count(string(log), " start "+id) != 1 {
					t.Fatalf("incorrect lifecycle: %s", log)
				}
			}
			if strings.Contains(string(log), " stop "+c) || strings.Contains(string(log), " start "+c) {
				t.Fatalf("stopped consumer changed: %s", log)
			}
		})
	}
}
