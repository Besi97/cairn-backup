package helperintent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func TestConcurrentBeginAllowsOnlyOneOwner(t *testing.T) {
	state := t.TempDir()
	first, err := Open(state)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := Open(state)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()

	id := strings.Repeat("a", 64)
	type attempt struct {
		intent *Intent
		err    error
	}
	start := make(chan struct{})
	results := make(chan attempt, 2)
	var ready sync.WaitGroup
	ready.Add(2)
	for _, store := range []*Store{first, second} {
		go func() {
			ready.Done()
			<-start
			intent, err := store.Begin(id, "nightly", "cairn-test")
			results <- attempt{intent, err}
		}()
	}
	ready.Wait()
	close(start)
	var winner *Intent
	var blocked int
	for range 2 {
		result := <-results
		switch {
		case result.err == nil:
			if winner != nil {
				t.Fatal("both callers acquired the same marker")
			}
			winner = result.intent
		case errors.Is(result.err, ErrUncertain):
			blocked++
		default:
			t.Fatalf("unexpected begin error: %v", result.err)
		}
	}
	if winner == nil || blocked != 1 {
		t.Fatalf("winner %v, blocked %d", winner, blocked)
	}
	if !errors.Is(second.CheckWorkflow(id, "nightly"), ErrUncertain) ||
		!errors.Is(second.CheckConfig(id), ErrUncertain) {
		t.Fatal("marker did not block workflow and agent checks")
	}
	if err := winner.Clear(); err != nil {
		t.Fatal(err)
	}
}

func TestMarkerChecksRemainScoped(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	firstID, secondID := strings.Repeat("a", 64), strings.Repeat("b", 64)
	marker, err := store.Begin(firstID, "nightly", "cairn-test")
	if err != nil {
		t.Fatal(err)
	}
	defer marker.Clear()

	if !errors.Is(store.CheckWorkflow(firstID, "nightly"), ErrUncertain) {
		t.Fatal("affected workflow was not blocked")
	}
	if err := store.CheckWorkflow(firstID, "weekly"); err != nil {
		t.Fatalf("unrelated workflow blocked: %v", err)
	}
	if err := store.CheckWorkflow(secondID, "nightly"); err != nil {
		t.Fatalf("unrelated configuration blocked: %v", err)
	}
	if !errors.Is(store.CheckConfig(firstID), ErrUncertain) {
		t.Fatal("affected configuration agent was not blocked")
	}
	if err := store.CheckConfig(secondID); err != nil {
		t.Fatalf("unrelated configuration agent blocked: %v", err)
	}
}

func TestConcurrentSiblingIntentsSurviveIndependentCleanup(t *testing.T) {
	state := t.TempDir()
	s, err := Open(state)
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 64)
	var sibling, uncertain *Intent
	var siblingErr, uncertainErr error
	var group sync.WaitGroup
	group.Go(func() { sibling, siblingErr = s.Begin(id, "nightly", "cairn-sibling") })
	group.Go(func() { uncertain, uncertainErr = s.Begin(id, "nightly", "cairn-test") })
	group.Wait()
	if err := errors.Join(siblingErr, uncertainErr); err != nil {
		t.Fatal(err)
	}
	if err := sibling.Clear(); err != nil {
		t.Fatal(err)
	}
	// An incomplete record must still be found by name after sibling cleanup.
	markers := filepath.Join(state, "cairn-helper-intents")
	path := filepath.Join(markers, uncertain.name)
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(state)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !errors.Is(s.CheckWorkflow(id, "nightly"), ErrUncertain) ||
		!errors.Is(s.CheckConfig(id), ErrUncertain) {
		t.Fatal("reopened guards lost the uncertain helper")
	}
	files, err := os.ReadDir(markers)
	if err != nil || len(files) != 1 || files[0].Name() != uncertain.name {
		t.Fatalf("intent files: %v, %v", files, err)
	}
	// Simulate manual recovery.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(s.CheckWorkflow(id, "nightly"), s.CheckConfig(id)); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyMarkerAndExactMatching(t *testing.T) {
	state := t.TempDir()
	s, err := Open(state)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	id := strings.Repeat("a", 64)
	key, err := workflowKey(id, "job")
	if err != nil {
		t.Fatal(err)
	}
	prefix := id + "-" + key
	dir := filepath.Join(state, "cairn-helper-intents")
	for _, name := range []string{
		prefix + ".intent.bak",
		prefix + "-invalid.intent",
		prefix + "a.intent",
		prefix + "-" + strings.Repeat("a", 64) + "-extra.intent",
		"." + prefix + ".intent",
		".update-" + strings.Repeat("a", 32),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(s.CheckWorkflow(id, "job"), s.CheckConfig(id)); err != nil {
		t.Fatalf("unrelated entries matched: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, prefix+".intent"), []byte("legacy-helper\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(s.CheckWorkflow(id, "job"), ErrUncertain) ||
		!errors.Is(s.CheckConfig(id), ErrUncertain) {
		t.Fatal("legacy marker did not block workflow and agent checks")
	}
	if err := errors.Join(s.CheckWorkflow(id, "other"), s.CheckConfig(strings.Repeat("b", 64))); err != nil {
		t.Fatalf("legacy marker blocked unrelated work: %v", err)
	}
}

func TestInspectInvalidMarkerPreservesCause(t *testing.T) {
	state := t.TempDir()
	s, err := Open(state)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	id := strings.Repeat("a", 64)
	key, err := workflowKey(id, "job")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", filepath.Join(state, "cairn-helper-intents", id+"-"+key+".intent")); err != nil {
		t.Fatal(err)
	}
	err = s.CheckWorkflow(id, "job")
	var inspect *InspectError
	if !errors.As(err, &inspect) || !errors.Is(err, syscall.ELOOP) {
		t.Fatalf("inspect error lost cause: %v", err)
	}
	if err := s.CheckWorkflow("invalid", "job"); errors.As(err, &inspect) {
		t.Fatalf("invalid identity classified as inspect failure: %v", err)
	}
}

func TestStateAccessIOFailureIsUncertain(t *testing.T) {
	state := t.TempDir()
	ioFailure := func(string) (*os.File, error) {
		return nil, &os.PathError{Op: "open", Path: "private-path", Err: syscall.EIO}
	}
	for _, tc := range []struct {
		name string
		run  func() (*Store, error)
	}{
		{"open existing", func() (*Store, error) { return openExisting(state, ioFailure) }},
		{"open default parent", func() (*Store, error) { return open(state, os.MkdirAll, ioFailure, (*os.File).Sync) }},
		{"prepare default parent", func() (*Store, error) {
			return open(state, func(string, os.FileMode) error { return syscall.EIO }, os.Open, (*os.File).Sync)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := tc.run()
			if store != nil {
				store.Close()
				t.Fatal("opened store after I/O failure")
			}
			var inspect *InspectError
			if !errors.As(err, &inspect) || !errors.Is(err, syscall.EIO) {
				t.Fatalf("I/O error lost classification or cause: %v", err)
			}
		})
	}
	for _, cause := range []error{syscall.ENOTDIR, syscall.EINVAL, syscall.ENAMETOOLONG, syscall.EEXIST} {
		err := stateAccessError(cause)
		var inspect *InspectError
		if errors.As(err, &inspect) || !errors.Is(err, cause) {
			t.Fatalf("invalid path classified as uncertain: %v", err)
		}
	}
}

func TestOpenSyncsFreshStateThroughSymlink(t *testing.T) {
	target, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(target, "new")
	state := filepath.Join(link, "new", "state")
	synced := make(map[string]bool)
	store, err := open(state, os.MkdirAll, os.Open, func(dir *os.File) error {
		synced[dir.Name()] = true
		return dir.Sync()
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, path := range []string{state, parent, target} {
		if !synced[path] {
			t.Errorf("did not sync %q", path)
		}
	}
}

func TestOpenCannotBypassAncestorSyncOnRetry(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(base, "new")
	state := filepath.Join(parent, "state")
	for range 2 {
		store, err := open(state, os.MkdirAll, os.Open, func(dir *os.File) error {
			if dir.Name() == parent {
				return syscall.EIO
			}
			return dir.Sync()
		})
		if store != nil {
			store.Close()
			t.Fatal("opened store before confirming ancestor sync")
		}
		var inspect *InspectError
		if !errors.As(err, &inspect) || !errors.Is(err, syscall.EIO) {
			t.Fatalf("ancestor sync failure lost: %v", err)
		}
		if _, err := os.Stat(state); err != nil {
			t.Fatalf("state should be visible even though its sync failed: %v", err)
		}
	}
}

func TestOpenWithUnreadableAncestor(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can open search-only directories")
	}
	for _, tc := range []struct {
		name string
		mode os.FileMode
		want error
	}{
		{"search only", 0100, nil},
		{"writable but unreadable", 0300, syscall.EACCES},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			state := filepath.Join(parent, "state")
			if err := os.Mkdir(state, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(parent, tc.mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(parent, 0700) })
			store, err := Open(state)
			if store != nil {
				store.Close()
			}
			if !errors.Is(err, tc.want) || (store == nil) != (tc.want != nil) {
				t.Fatalf("store=%v error=%v; want error %v", store, err, tc.want)
			}
		})
	}
}

func TestPersistenceFailureClassification(t *testing.T) {
	file, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	err = persist(file, dir, []byte("cairn-test"))
	if !errors.Is(err, ErrPersistence) || !errors.Is(err, ErrRecoveryRequired) || !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("persistence error lost classification or cause: %v", err)
	}
}

func TestFailedRecordUpdateRetainsPreviousMarker(t *testing.T) {
	state := t.TempDir()
	store, err := Open(state)
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 64)
	targets := []Target{{ID: strings.Repeat("b", 64), State: "stop_requested"}}
	intent, err := store.BeginStops(id, "job", targets)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.BeginStops(id, "job", nil); !errors.Is(err, ErrUncertain) {
		t.Fatalf("existing ledger overwritten: %v", err)
	}
	if err := store.CheckHelpers(id, "job"); err != nil {
		t.Fatalf("stop ledger treated as a helper: %v", err)
	}
	if !errors.Is(store.CheckConfig(id), ErrUncertain) {
		t.Fatal("agent guard missed stop ledger")
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	targets[0].State = "stopped"
	if err := intent.WriteStops(targets); !errors.Is(err, ErrPersistence) || !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("update error: %v", err)
	}
	reopened, err := Open(state)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if !errors.Is(reopened.CheckWorkflow(id, "job"), ErrUncertain) {
		t.Fatal("failed update lost guard")
	}
	files, err := filepath.Glob(filepath.Join(state, "cairn-helper-intents", "*.stops"))
	if err != nil || len(files) != 1 {
		t.Fatalf("markers %v: %v", files, err)
	}
	data, err := os.ReadFile(files[0])
	if err != nil || !strings.Contains(string(data), `"state":"stop_requested"`) {
		t.Fatalf("previous state lost: %s %v", data, err)
	}
}

func TestRelativeStateUsesAbsoluteHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", "relative-state")
	store, err := OpenDefault()
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 64)
	if _, err := store.Begin(id, "job", "cairn-test"); err != nil {
		t.Fatal(err)
	}
	store.Close()
	if _, err := os.Stat(filepath.Join(home, ".local", "state", "cairn-helper-intents")); err != nil {
		t.Fatal(err)
	}
	existing, err := OpenExisting()
	if err != nil || existing == nil {
		t.Fatalf("open existing: %v", err)
	}
	defer existing.Close()
	if !errors.Is(existing.CheckWorkflow(id, "job"), ErrUncertain) {
		t.Fatal("relative state did not find home marker")
	}
}

func TestRejectUnsafeInputsAndDirectory(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, helper := range []string{"", "../bad", "bad\nname", "-bad", strings.Repeat("a", 129)} {
		if _, err := s.Begin(strings.Repeat("a", 64), "job", helper); err == nil {
			t.Fatalf("accepted helper %q", helper)
		}
	}
	if _, err := s.Begin("invalid", "job", "helper"); err == nil {
		t.Fatal("accepted invalid identity")
	}
	state := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(state, "cairn-helper-intents")); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(state); err == nil {
		t.Fatal("accepted symlinked intent directory")
	}
}

func TestOpenExistingDoesNotCreateState(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "missing")
	t.Setenv("XDG_STATE_HOME", state)
	store, err := OpenExisting()
	if err != nil || store != nil {
		t.Fatalf("absent state: %v %v", store, err)
	}
	if _, err := os.Stat(state); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state created: %v", err)
	}
	created, err := OpenDefault()
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 64)
	if _, err := created.Begin(id, "job", "cairn-test"); err != nil {
		t.Fatal(err)
	}
	created.Close()
	existing, err := OpenExisting()
	if err != nil || existing == nil {
		t.Fatalf("existing: %v", err)
	}
	defer existing.Close()
	if !errors.Is(existing.CheckWorkflow(id, "job"), ErrUncertain) {
		t.Fatal("lost prior marker")
	}
}

func TestOpenExistingChecksParentOnlyWhenIntentDirectoryExists(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	if err := os.Chmod(state, 0777); err != nil {
		t.Fatal(err)
	}
	store, err := OpenExisting()
	if err != nil || store != nil {
		t.Fatalf("no intent directory: %v %v", store, err)
	}
	if err := os.Mkdir(filepath.Join(state, "cairn-helper-intents"), 0700); err != nil {
		t.Fatal(err)
	}
	if store, err := OpenExisting(); err == nil {
		store.Close()
		t.Fatal("accepted unsafe parent with an intent directory")
	}
}
