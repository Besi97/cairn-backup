package volume

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDiscoverSharedVolume(t *testing.T) {
	dir := t.TempDir()
	script := `#!/bin/sh
case "$3" in
volume) exit 0 ;;
ps) printf 'one\ntwo\n' ;;
inspect)
 [ "$6" = one ] && [ "$7" = two ] || exit 1
 printf '%s' '[{"Id":"one","Name":"/writer","State":{"Status":"running"},"Mounts":[{"Type":"volume","Name":"shared","Destination":"/data","RW":true},{"Type":"volume","Name":"other","Destination":"/other","RW":true}]},{"Id":"two","Name":"/reader","State":{"Status":"exited"},"Mounts":[{"Type":"volume","Name":"shared","Destination":"/data","RW":false}]}]' ;;
*) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("DOCKER_HOST", "unix:///test.sock")
	rows, err := Discover(context.Background(), "shared")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Name != "reader" || rows[0].State != "exited" || rows[0].Mode != "read-only" || rows[1].Name != "writer" || rows[1].State != "running" || rows[1].Mode != "read-write" {
		t.Fatalf("unexpected consumers: %+v", rows)
	}
}

func TestDiscoverCancellation(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\nexec sleep 30\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("DOCKER_HOST", "unix:///test.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := Discover(ctx, "shared")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("discovery did not stop on cancellation: %v", err)
	}
}

func TestDiscoverCanceled(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\n: > \"$READY\"\nexec sleep 30\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("DOCKER_HOST", "unix:///test.sock")
	ready := filepath.Join(dir, "ready")
	t.Setenv("READY", ready)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := Discover(ctx, "shared"); done <- err }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Docker command did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected canceled error, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Docker command did not stop")
	}
}
func TestDiscoverBatches(t *testing.T) {
	dir := t.TempDir()
	script := `#!/bin/sh
case "$3" in
volume) exit 0 ;;
ps) i=1; while [ "$i" -le 129 ]; do echo "$i"; i=$((i+1)); done ;;
inspect)
 shift 5
 echo x >> "$CALLS"
 printf '['
 sep=''
 for id in "$@"; do
   printf '%s{"Id":"%s","Name":"/c%s","State":{"Status":"running"},"Mounts":[{"Type":"volume","Name":"shared","Destination":"/data","RW":true}]}' "$sep" "$id" "$id"
   sep=,
 done
 printf ']' ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("DOCKER_HOST", "unix:///test.sock")
	t.Setenv("CALLS", filepath.Join(dir, "calls"))
	rows, err := Discover(context.Background(), "shared")
	if err != nil || len(rows) != 129 {
		t.Fatalf("rows=%d err=%v", len(rows), err)
	}
	calls, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil || string(calls) != "x\nx\n" {
		t.Fatalf("inspect calls=%q err=%v", calls, err)
	}
}

func TestDiscoverRejectsRemoteAndInvalidName(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://example:2375")
	if _, err := Discover(context.Background(), "shared"); err == nil || !strings.Contains(err.Error(), "Unix socket") {
		t.Fatalf("remote host: %v", err)
	}
	if _, err := Discover(context.Background(), "-bad"); err == nil {
		t.Fatal("expected invalid volume name")
	}
}
