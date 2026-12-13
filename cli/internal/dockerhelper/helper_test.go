package dockerhelper

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
	"github.com/Besi97/cairn-backup/cli/internal/helperintent"
)

type readyWriter struct {
	once  sync.Once
	ready chan struct{}
}

func (w *readyWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("helper-started")) {
		w.once.Do(func() { close(w.ready) })
	}
	return len(p), nil
}

func TestInspectCancellationIntentClear(t *testing.T) {
	for _, failClear := range []bool{false, true} {
		t.Run(fmt.Sprintf("clear_failure_%t", failClear), func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
			t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
			t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "1")
			t.Setenv("DOCKER_HOST", "unix:///test.sock")
			t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
			t.Setenv("TEST_STATE", filepath.Join(dir, "state", "cairn-helper-intents"))
			t.Setenv("TEST_FAIL_CLEAR", strconv.FormatBool(failClear))
			script := `#!/bin/sh
if [ "$3" != volume ]; then exit 2; fi
if [ "$TEST_FAIL_CLEAR" = true ]; then
  for marker in "$TEST_STATE"/*.intent; do
    rm "$marker" && mkdir "$marker" && touch "$marker/keep" || exit 3
  done
fi
printf 'helper-started\n' >&2
exec sleep 30
`
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			store, err := helperintent.Open(filepath.Join(dir, "state"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			id := strings.Repeat("a", 64)
			spec := Spec{Image: "image", Volume: "data", ConfigID: id, Workflow: "job", IntentStore: store,
				Request: Request{Args: []string{"create"}, Dir: "/cairn-volume"}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			output := &readyWriter{ready: make(chan struct{})}
			type response struct {
				result borg.Result
				err    error
			}
			done := make(chan response, 1)
			go func() {
				result, err := Run(ctx, spec, output)
				done <- response{result, err}
			}()
			select {
			case <-output.ready:
				cancel()
			case <-time.After(10 * time.Second):
				t.Fatal("volume inspection did not start")
			}
			select {
			case got := <-done:
				var secondary *borg.SecondaryError
				if got.result.Outcome != borg.Interrupted || !errors.Is(got.err, context.Canceled) {
					t.Fatalf("cancellation lost: %+v %v", got.result, got.err)
				}
				if errors.As(got.err, &secondary) != failClear {
					t.Fatalf("unexpected secondary diagnostic: %v", got.err)
				}
				if failClear && !strings.Contains(secondary.Error(), "remove helper intent") {
					t.Fatalf("missing intent diagnostic: %v", got.err)
				}
				if gotBlocked := errors.Is(store.CheckConfig(id), helperintent.ErrUncertain); gotBlocked != failClear {
					t.Fatalf("intent blocking = %t, want %t", gotBlocked, failClear)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("helper did not finish")
			}
		})
	}
}

func TestStartCleanupFailurePreservesCancellation(t *testing.T) {
	for _, tc := range []struct {
		name, cleanup string
		cancel        bool
	}{
		{"canceled removal", "remove", true},
		{"canceled intent clear", "clear", true},
		{"failed removal", "remove", false},
		{"failed intent clear", "clear", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
			t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
			t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "1")
			t.Setenv("DOCKER_HOST", "unix:///test.sock")
			t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
			t.Setenv("TEST_CLEANUP", tc.cleanup)
			t.Setenv("TEST_STATE", filepath.Join(dir, "state", "cairn-helper-intents"))
			if tc.cancel {
				t.Setenv("TEST_WAIT", "1")
			} else {
				t.Setenv("TEST_WAIT", "0")
			}
			script := `#!/bin/sh
case "$3" in
  volume|create) exit 0 ;;
  start)
    if [ "$TEST_WAIT" = 1 ]; then
      printf 'helper-started\n' >&2
      exec sleep 30
    fi
    exit 2 ;;
  inspect) echo "exited 2"; exit 0 ;;
  rm)
    if [ "$TEST_CLEANUP" = remove ]; then exit 1; fi
    for marker in "$TEST_STATE"/*.intent; do
      rm "$marker" || exit 3
      mkdir "$marker" || exit 3
      touch "$marker/keep" || exit 3
    done
    exit 0 ;;
esac
exit 2
`
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			store, err := helperintent.Open(filepath.Join(dir, "state"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			id := strings.Repeat("a", 64)
			spec := Spec{Image: "image", Volume: "data", ConfigID: id, Workflow: "job", IntentStore: store,
				Request: Request{Args: []string{"create"}, Dir: "/cairn-volume"}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			output := &readyWriter{ready: make(chan struct{})}
			type response struct {
				result borg.Result
				err    error
			}
			done := make(chan response, 1)
			go func() {
				result, err := Run(ctx, spec, output)
				done <- response{result, err}
			}()
			if tc.cancel {
				select {
				case <-output.ready:
					cancel()
				case <-time.After(10 * time.Second):
					t.Fatal("docker start did not begin")
				}
			}
			var got response
			select {
			case got = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("helper did not finish")
			}
			want := borg.Failure
			if tc.cancel {
				want = borg.Interrupted
			}
			if got.result.Outcome != want || got.err == nil {
				t.Fatalf("outcome %+v, error %v", got.result, got.err)
			}
			var secondary *borg.SecondaryError
			if tc.cancel && (!errors.Is(got.err, context.Canceled) || !errors.As(got.err, &secondary)) {
				t.Fatalf("missing cancellation or cleanup diagnostic: %v", got.err)
			}
			if !tc.cancel && errors.As(got.err, &secondary) {
				t.Fatalf("ordinary failure marked secondary: %v", got.err)
			}
			if gotUnsafe := errors.Is(got.err, borg.ErrProcessGroupNotStopped); gotUnsafe != (tc.cleanup == "remove") {
				t.Fatalf("unsafe cleanup sentinel = %v: %v", gotUnsafe, got.err)
			}
			wantDiagnostic := "remove Docker helper"
			if tc.cleanup == "clear" {
				wantDiagnostic = "remove helper intent"
			}
			if !strings.Contains(got.err.Error(), wantDiagnostic) {
				t.Fatalf("missing cleanup diagnostic: %v", got.err)
			}
			if !errors.Is(store.CheckConfig(id), helperintent.ErrUncertain) {
				t.Fatal("failed cleanup must retain a blocking intent")
			}
		})
	}
}

func TestLifecycleAndUncertainCleanup(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "1")
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	log := filepath.Join(dir, "log")
	script := `#!/bin/sh
echo "$*" >> "$TEST_LOG"
case "$3" in
  volume) if [ "$TEST_BLOCK" = volume ]; then sleep 30; fi; exit 0 ;;
  create) if [ "$TEST_BLOCK" = create ]; then sleep 30; fi; exit "${TEST_CREATE:-0}" ;;
  start) cat > "$TEST_INPUT"; exit "${TEST_START:-0}" ;;
  inspect) echo "exited ${TEST_EXIT:-0}"; exit "${TEST_INSPECT:-0}" ;;
  rm) exit "${TEST_RM:-0}" ;;
esac
exit 2
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("DOCKER_HOST", "unix:///test.sock")
	t.Setenv("TEST_LOG", log)
	t.Setenv("TEST_INPUT", filepath.Join(dir, "input"))
	store, err := helperintent.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	id := strings.Repeat("a", 64)
	secret := "private passphrase"
	spec := Spec{Image: "cairn:test", Volume: "volume-test", ConfigID: id, Workflow: "job", IntentStore: store,
		LocalRepository: dir,
		Request:         Request{Args: []string{"create", "--", dir + "::test", "."}, Dir: "/cairn-volume", Access: borg.AccessOptions{Passphrase: &secret}}}
	result, err := Run(context.Background(), spec, &bytes.Buffer{})
	if err != nil || result.Outcome != borg.Success {
		t.Fatalf("run: %+v %v", result, err)
	}
	data, _ := os.ReadFile(log)
	if !strings.Contains(string(data), "cairn:test __docker-volume-helper") {
		t.Fatalf("helper image or entrypoint missing: %s", data)
	}
	if strings.Contains(string(data), secret) || !strings.Contains(string(data), "dst=/cairn-volume,readonly,volume-nocopy") {
		t.Fatalf("unsafe docker arguments: %s", data)
	}
	if !strings.Contains(string(data), "dst="+dir) {
		t.Fatalf("missing repository mount: %s", data)
	}
	if !strings.Contains(string(data), "dst=/cairn-state/keys,readonly") {
		t.Fatal("Borg keys must be read-only")
	}
	input, _ := os.ReadFile(filepath.Join(dir, "input"))
	if !bytes.Contains(input, []byte(secret)) {
		t.Fatal("helper did not receive selected request via stdin")
	}
	if !bytes.Contains(input, []byte(`"USER":"cairn-uid-`)) {
		t.Fatal("helper must supply a Borg username for host UIDs absent from the image")
	}
	if err := store.CheckConfig(id); err != nil {
		t.Fatalf("intent left after confirmed cleanup: %v", err)
	}
	passfile := filepath.Join(dir, "passphrase")
	if err := os.WriteFile(passfile, []byte(secret), 0600); err != nil {
		t.Fatal(err)
	}
	spec.Request.Access = borg.AccessOptions{PassphraseFile: passfile}
	result, err = Run(context.Background(), spec, &bytes.Buffer{})
	if err != nil || result.Outcome != borg.Success {
		t.Fatalf("passphrase file: %+v %v", result, err)
	}
	data, _ = os.ReadFile(log)
	if !strings.Contains(string(data), "dst=/cairn-credentials/passphrase,readonly") {
		t.Fatalf("passphrase must be mounted read-only: %s", data)
	}
	input, _ = os.ReadFile(filepath.Join(dir, "input"))
	if bytes.Contains(input, []byte(passfile)) || !bytes.Contains(input, []byte("/cairn-credentials/passphrase")) {
		t.Fatalf("incorrect helper credential path: %s", input)
	}
	t.Setenv("TEST_START", "1")
	t.Setenv("TEST_EXIT", "1")
	result, err = Run(context.Background(), spec, &bytes.Buffer{})
	if err != nil || result.Outcome != borg.Warning {
		t.Fatalf("warning: %+v %v", result, err)
	}
	t.Setenv("TEST_START", "0")
	t.Setenv("TEST_EXIT", "0")
	t.Setenv("TEST_INSPECT", "1")
	result, err = Run(context.Background(), spec, &bytes.Buffer{})
	if err == nil || result.Outcome != borg.Failure {
		t.Fatalf("unconfirmed result: %+v %v", result, err)
	}
	if err := store.CheckConfig(id); err != nil {
		t.Fatalf("confirmed removal should clear intent: %v", err)
	}
	t.Setenv("TEST_INSPECT", "0")
	sshDir := filepath.Join(dir, ".ssh")
	if err := os.Mkdir(sshDir, 0700); err != nil {
		t.Fatal(err)
	}
	identity := filepath.Join(sshDir, "identity")
	for _, path := range []string{identity, filepath.Join(sshDir, "known_hosts")} {
		if err := os.WriteFile(path, []byte("test"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	spec.Request.Access = borg.AccessOptions{SSH: true, IdentityFile: identity, PassphraseFile: passfile}
	result, err = Run(context.Background(), spec, &bytes.Buffer{})
	if err != nil || result.Outcome != borg.Success {
		t.Fatalf("SSH request: %+v %v", result, err)
	}
	input, _ = os.ReadFile(filepath.Join(dir, "input"))
	if !bytes.Contains(input, []byte("/cairn-credentials/known_hosts")) || !bytes.Contains(input, []byte("/cairn-credentials/identity")) {
		t.Fatalf("SSH access was not mapped: %s", input)
	}
	t.Setenv("TEST_RM", "1")
	_, err = Run(context.Background(), spec, &bytes.Buffer{})
	if err == nil || !errors.Is(err, borg.ErrProcessGroupNotStopped) {
		t.Fatalf("expected cleanup failure: %v", err)
	}
	if !errors.Is(store.CheckConfig(id), helperintent.ErrUncertain) {
		t.Fatal("cleanup failure must retain intent")
	}
}

func TestAmbiguousCreateAndCancellation(t *testing.T) {
	for _, tc := range []struct {
		name, block                           string
		createFailure, interrupted, uncertain bool
	}{
		{"create failure", "", true, false, true},
		{"inspect canceled", "volume", false, true, false},
		{"create canceled", "create", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
			t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
			t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "1")
			t.Setenv("DOCKER_HOST", "unix:///test.sock")
			t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
			t.Setenv("TEST_BLOCK", tc.block)
			if tc.createFailure {
				t.Setenv("TEST_CREATE", "1")
			}
			script := `#!/bin/sh
case "$3" in
 volume|create)
   if [ "$TEST_BLOCK" = "$3" ]; then
     printf 'helper-started\n' >&2
     exec sleep 30
   fi
   if [ "$3" = create ]; then exit "${TEST_CREATE:-0}"; fi ;;
esac
`
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			store, err := helperintent.Open(filepath.Join(dir, "state"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			id := strings.Repeat("a", 64)
			spec := Spec{Image: "image", Volume: "a", ConfigID: id, Workflow: "job", IntentStore: store,
				Request: Request{Args: []string{"create"}, Dir: "/cairn-volume"}}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			output := &readyWriter{ready: make(chan struct{})}
			if tc.block != "" {
				go func() {
					select {
					case <-output.ready:
						cancel()
					case <-ctx.Done():
					}
				}()
			}
			result, err := Run(ctx, spec, output)
			if tc.block != "" {
				select {
				case <-output.ready:
				default:
					t.Fatal("Docker command never started")
				}
			}
			if err == nil || (result.Outcome == borg.Interrupted) != tc.interrupted {
				t.Fatalf("result %+v: %v", result, err)
			}
			if tc.uncertain && !errors.Is(err, borg.ErrProcessGroupNotStopped) {
				t.Fatalf("cleanup not blocked: %v", err)
			}
			if got := errors.Is(store.CheckConfig(id), helperintent.ErrUncertain); got != tc.uncertain {
				t.Fatalf("marker uncertainty: %v", got)
			}
		})
	}
}

func TestCreateNeverStartedClearsIntent(t *testing.T) {
	for _, preCanceled := range []bool{false, true} {
		t.Run(fmt.Sprintf("canceled=%t", preCanceled), func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
			t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
			t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "1")
			t.Setenv("DOCKER_HOST", "unix:///test.sock")
			t.Setenv("PATH", dir) // Docker cannot start.
			store, err := helperintent.Open(filepath.Join(dir, "state"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			id := strings.Repeat("a", 64)
			spec := Spec{Image: "image", BindSource: dir, ConfigID: id, Workflow: "job", IntentStore: store,
				Request: Request{Args: []string{"create"}, Dir: "/cairn-volume"}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			wantOutcome, wantErr := borg.Failure, error(exec.ErrNotFound)
			if preCanceled {
				cancel()
				wantOutcome, wantErr = borg.Interrupted, context.Canceled
			}
			// Test the create boundary directly, after bind capability checks.
			result, err := runHelper(ctx, spec, io.Discard)
			if result.Outcome != wantOutcome || !errors.Is(err, wantErr) ||
				errors.Is(err, helperintent.ErrRecoveryRequired) || errors.Is(err, borg.ErrProcessGroupNotStopped) {
				t.Fatalf("unexpected result %+v: %v", result, err)
			}
			if err := store.CheckWorkflow(id, "job"); err != nil {
				t.Fatalf("retained intent for a helper that never started: %v", err)
			}
		})
	}
}

func TestWarningRequiresPlainExit(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exit 1")
	err := cmd.Run()
	if !warningExit(err) || warningExit(errors.Join(err, errors.New("lifecycle failure"))) {
		t.Fatal("wrapped lifecycle error must not be a warning")
	}
}

func TestRequireDaemonTrust(t *testing.T) {
	t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "")
	spec := Spec{Image: "image", Volume: "a", IntentStore: &helperintent.Store{},
		Request: Request{Args: []string{"create"}, Dir: "/cairn-volume"}}
	_, err := Run(context.Background(), spec, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "TRUST_SHARED_PATHS") {
		t.Fatalf("trust: %v", err)
	}
}

func TestRejectHostCredentialMechanisms(t *testing.T) {
	t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "1")
	t.Setenv("BORG_PASSPHRASE_FD", "3")
	spec := Spec{Image: "cairn:test", Volume: "volume-test", IntentStore: &helperintent.Store{},
		Request: Request{Args: []string{"create"}, Dir: "/cairn-volume"}}
	_, err := Run(context.Background(), spec, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "BORG_PASSPHRASE_FD") {
		t.Fatalf("descriptor should be rejected: %v", err)
	}
}

func TestRunInsideRejectsOtherOperations(t *testing.T) {
	for _, input := range []string{
		`{"Args":["delete"],"Dir":"/cairn-volume"}`,
		`{"Args":["create"],"Dir":"/wrong"}`,
		`{"Args":["create"],"Dir":"/cairn-volume"} {}`,
	} {
		if code := RunInside(context.Background(), strings.NewReader(input), &bytes.Buffer{}); code != 2 {
			t.Fatalf("accepted %q", input)
		}
	}
}
