package cli

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Besi97/cairn-backup/cli/internal/cancellation"
)

func serviceExampleFixture(t *testing.T, dir string) (string, string) {
	t.Helper()
	bin := filepath.Join(dir, "bin")
	for _, name := range []string{"bin", "data", "staging"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	script := "#!/bin/sh\nprintf '%s\\n' \"$1\" >> \"$SERVICE_CALLS\"\n"
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(dir, "service-calls")
	t.Setenv("SERVICE_CALLS", calls)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH")+":/usr/bin:/bin")
	examples, err := filepath.Abs("../../../docs/examples")
	if err != nil {
		t.Fatal(err)
	}
	config, err := os.ReadFile(filepath.Join(examples, "service-preparation.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.NewReplacer(
		"/usr/local/libexec/cairn/prepare-service.sh", filepath.Join(examples, "prepare-service.sh"),
		"/srv/example/data", filepath.Join(dir, "data"),
		"/srv/cairn/staging", filepath.Join(dir, "staging"),
		"/srv/borg/repository", filepath.Join(dir, "repo"),
	).Replace(string(config))
	return writeWorkflowConfig(t, text), calls
}

func TestRealBorgServicePreparationExample(t *testing.T) {
	binary := realBorgEnvironment(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	dir := t.TempDir()
	config, calls := serviceExampleFixture(t, dir)
	want := map[string]string{"./record": "backup data\n", "./second": "another record\x00"}
	for path, contents := range want {
		if err := os.WriteFile(filepath.Join(dir, "data", path), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	repo := filepath.Join(dir, "repo")
	borgOutput(t, ctx, binary, "", "init", "--encryption=none", repo)
	var stdout, stderr bytes.Buffer
	if code := Run(ctx, []string{"workflow", "run", "service-data", "--config", config}, &stdout, &stderr, "test"); code != 0 {
		t.Fatalf("code=%d stdout=%s stderr=%s", code, &stdout, &stderr)
	}
	if got, err := os.ReadFile(calls); err != nil || string(got) != "is-active\nstop\nstart\n" {
		t.Fatalf("service calls=%q err=%v", got, err)
	}
	archives := repositoryArchives(t, ctx, binary, repo, "")
	if len(archives) != 1 {
		t.Fatalf("archives=%v", archives)
	}
	var archive string
	for name := range archives {
		archive = name
	}
	if !strings.HasPrefix(archive, "service-data-") {
		t.Fatalf("unexpected archive name %q", archive)
	}
	// Restore the staged tar from the actual Borg archive, not the staging file.
	path := strings.TrimPrefix(filepath.Join(dir, "staging", "service-data.tar"), "/")
	restored := borgOutput(t, ctx, binary, "", "extract", "--stdout", repo+"::"+archive, path)
	reader := tar.NewReader(bytes.NewReader(restored))
	got := map[string]string{}
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Name == "./" && header.Typeflag == tar.TypeDir {
			continue
		}
		if header.Typeflag != tar.TypeReg {
			t.Fatalf("unexpected tar entry: %+v", header)
		}
		if _, exists := got[header.Name]; exists {
			t.Fatalf("duplicate tar entry %q", header.Name)
		}
		data, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		got[header.Name] = string(data)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("restored contents=%q, want %q", got, want)
	}
}

func TestServicePreparationCancellationDuringCopy(t *testing.T) {
	fakeBorgEnvironment(t)
	dir := t.TempDir()
	config, calls := serviceExampleFixture(t, dir)
	ready := filepath.Join(dir, "copy-ready")
	t.Setenv("COPY_READY", ready)
	borgCalls := filepath.Join(dir, "borg-calls")
	t.Setenv("FAKE_CALLS", borgCalls)
	// The fake copy signals readiness only after the helper has stopped the service.
	copy := "#!/bin/sh\nprintf ready > \"$COPY_READY\"\nexec /bin/sleep 60\n"
	if err := os.WriteFile(filepath.Join(dir, "bin", "tar"), []byte(copy), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- Run(ctx, []string{"workflow", "run", "service-data", "--config", config}, &stdout, &stderr, "test")
	}()
	awaitFile(t, ready)
	if got, err := os.ReadFile(calls); err != nil || string(got) != "is-active\nstop\n" {
		t.Fatalf("before cancellation service calls=%q err=%v", got, err)
	}
	cancel(cancellation.Signal(syscall.SIGTERM))
	select {
	case code := <-done:
		if code != 143 {
			t.Fatalf("code=%d stdout=%s stderr=%s", code, &stdout, &stderr)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("workflow cancellation hung")
	}
	if got, err := os.ReadFile(calls); err != nil || string(got) != "is-active\nstop\nstart\n" {
		t.Fatalf("service calls=%q err=%v", got, err)
	}
	if _, err := os.Stat(borgCalls); !os.IsNotExist(err) {
		t.Fatalf("backup calls present or stat failed: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "staging"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("staging entries=%v err=%v", entries, err)
	}
}
