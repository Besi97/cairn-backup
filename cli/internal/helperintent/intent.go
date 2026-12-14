// Package helperintent records Docker work that cannot inherit Cairn locks.
package helperintent

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// ErrUncertain means Docker work from another operation may be outstanding.
// Cairn never recovers a retained record automatically.
var ErrUncertain = errors.New("Docker intent already exists; manual recovery required")

// ErrRecoveryRequired marks an intent that may need operator recovery.
var ErrRecoveryRequired = errors.New("Docker intent may require manual recovery")

// ErrPersistence marks an update whose durable state could not be confirmed.
var ErrPersistence = errors.New("Docker intent persistence failed")

// InspectError reports that intent state could not be inspected safely.
type InspectError struct{ Err error }

func (e *InspectError) Error() string { return fmt.Sprintf("inspect helper intent: %v", e.Err) }
func (e *InspectError) Unwrap() error { return e.Err }

func stateAccessError(err error) error {
	// These errors identify an invalid path rather than inaccessible state.
	if errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.EINVAL) ||
		errors.Is(err, syscall.ENAMETOOLONG) || errors.Is(err, syscall.EEXIST) {
		return err
	}
	return &InspectError{Err: err}
}

// Store uses a persistent, private directory, never XDG_RUNTIME_DIR, which may
// disappear while a Docker container survives a reboot or a Cairn crash.
type Store struct{ dir *os.File }

// OpenDefault uses the persistent XDG state location.
func OpenDefault() (*Store, error) {
	state := os.Getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(state) {
		home := os.Getenv("HOME")
		if !filepath.IsAbs(home) {
			return nil, errors.New("cannot resolve helper state directory")
		}
		state = filepath.Join(home, ".local", "state")
	}
	return Open(state)
}

// OpenExisting does not create state for workflows that do not launch helpers.
// A nil store means no configured state location or no existing state tree.
// All cooperating processes must keep the same environment across restarts.
func OpenExisting() (*Store, error) {
	state := os.Getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(state) {
		home := os.Getenv("HOME")
		if !filepath.IsAbs(home) {
			return nil, nil
		}
		state = filepath.Join(home, ".local", "state")
	}
	return openExisting(state, os.Open)
}

func openExisting(state string, openState func(string) (*os.File, error)) (*Store, error) {
	base, err := openState(state)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, stateAccessError(err)
	}
	defer base.Close()
	parent, err := base.Stat()
	if err != nil {
		return nil, &InspectError{Err: err}
	}
	if !parent.IsDir() {
		return nil, syscall.ENOTDIR
	}
	fd, err := syscall.Openat(int(base.Fd()), "cairn-helper-intents", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if errors.Is(err, syscall.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, &InspectError{Err: err}
	}
	dir := os.NewFile(uintptr(fd), "cairn-helper-intents")
	info, err := base.Stat()
	if err != nil {
		dir.Close()
		return nil, &InspectError{Err: err}
	}
	if !info.IsDir() || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0022 != 0 {
		dir.Close()
		return nil, &InspectError{Err: errors.New("helper state parent must be user-owned and not group/world writable")}
	}
	info, err = dir.Stat()
	if err != nil {
		dir.Close()
		return nil, &InspectError{Err: err}
	}
	if !info.IsDir() || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || info.Sys().(*syscall.Stat_t).Mode&07777 != 0700 {
		dir.Close()
		return nil, &InspectError{Err: errors.New("helper intent directory must be user-owned with mode 0700")}
	}
	return &Store{dir: dir}, nil
}

// Open creates or opens a private directory under an absolute state directory.
func Open(state string) (*Store, error) {
	return open(state, os.MkdirAll, os.Open, (*os.File).Sync)
}

func open(state string, mkdirAll func(string, os.FileMode) error, openState func(string) (*os.File, error), syncDir func(*os.File) error) (*Store, error) {
	if !filepath.IsAbs(state) {
		return nil, errors.New("helper state directory must be absolute")
	}
	if err := mkdirAll(state, 0700); err != nil {
		return nil, stateAccessError(fmt.Errorf("create helper state parent: %w", err))
	}
	base, err := openState(state)
	if err != nil {
		return nil, stateAccessError(err)
	}
	defer base.Close()
	info, err := base.Stat()
	if err != nil {
		return nil, &InspectError{Err: err}
	}
	if !info.IsDir() || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0022 != 0 {
		return nil, &InspectError{Err: errors.New("helper state parent must be user-owned and not group/world writable")}
	}
	if err := syncStateAncestors(state, syncDir); err != nil {
		return nil, &InspectError{Err: err}
	}
	if err := syscall.Mkdirat(int(base.Fd()), "cairn-helper-intents", 0700); err != nil && !errors.Is(err, syscall.EEXIST) {
		return nil, stateAccessError(err)
	}
	fd, err := syscall.Openat(int(base.Fd()), "cairn-helper-intents", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, &InspectError{Err: err}
	}
	dir := os.NewFile(uintptr(fd), "cairn-helper-intents")
	info, err = dir.Stat()
	if err != nil {
		dir.Close()
		return nil, &InspectError{Err: err}
	}
	if !info.IsDir() || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || info.Sys().(*syscall.Stat_t).Mode&07777 != 0700 {
		dir.Close()
		return nil, &InspectError{Err: errors.New("helper intent directory must be user-owned with mode 0700")}
	}
	// Make creation of the directory durable before any helper is launched.
	if err := syncDir(base); err != nil {
		dir.Close()
		return nil, &InspectError{Err: err}
	}
	return &Store{dir: dir}, nil
}

func syncStateAncestors(state string, syncDir func(*os.File) error) error {
	resolved, err := filepath.EvalSymlinks(state)
	if err != nil {
		return fmt.Errorf("resolve helper state directory: %w", err)
	}
	// A path that already exists may have just been created by another opener
	// that has not synced it yet. Sync each parent Cairn could have written.
	for child := resolved; child != "/"; {
		parent := filepath.Dir(child)
		child = parent
		err := unix.Faccessat(unix.AT_FDCWD, parent, unix.W_OK, unix.AT_EACCESS)
		if errors.Is(err, unix.EACCES) || errors.Is(err, unix.EROFS) {
			continue // No Cairn-created entry here; allow search-only ancestors.
		}
		if err != nil {
			return fmt.Errorf("check writable helper state ancestor %q: %w", parent, err)
		}
		dir, err := os.Open(parent)
		if err != nil {
			return fmt.Errorf("open writable helper state ancestor for sync: %w", err)
		}
		err = syncDir(dir)
		dir.Close()
		if err != nil {
			return fmt.Errorf("sync helper state ancestor %q: %w", parent, err)
		}
	}
	return nil
}

func (s *Store) Close() error { return s.dir.Close() }

func isDigest(value string) bool {
	if len(value) != 2*sha256.Size {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func workflowKey(configID, workflow string) (string, error) {
	if !isDigest(configID) {
		return "", errors.New("invalid config digest")
	}
	if workflow == "" {
		return "", errors.New("missing helper intent identity")
	}
	key := sha256.Sum256([]byte(configID + "\x00" + workflow))
	return hex.EncodeToString(key[:]), nil
}

// CheckWorkflow must run under the workflow lock, even when the current plan
// no longer contains a helper task.
func (s *Store) CheckWorkflow(configID, workflow string) error {
	key, err := workflowKey(configID, workflow)
	if err != nil {
		return err
	}
	return s.check(configID, key, true)
}

// CheckHelpers checks only helper markers, including legacy combined markers.
// Use after all workflow tasks have returned, before restarting stopped targets.
func (s *Store) CheckHelpers(configID, workflow string) error {
	key, err := workflowKey(configID, workflow)
	if err != nil {
		return err
	}
	return s.check(configID, key, false)
}

// CheckConfig fails closed if any Docker record for this configuration remains.
// Call while holding the agent lock, before dispatching work.
func (s *Store) CheckConfig(configID string) error {
	if !isDigest(configID) {
		return errors.New("invalid config digest")
	}
	return s.check(configID, "", true)
}

func (s *Store) check(configID, key string, includeStops bool) error {
	// Open a fresh directory descriptor; ReadDir advances a file offset.
	fd, err := syscall.Openat(int(s.dir.Fd()), ".", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return &InspectError{Err: err}
	}
	dir := os.NewFile(uintptr(fd), "helper-intents")
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return &InspectError{Err: err}
	}
	for _, name := range names {
		stem, ok := strings.CutSuffix(name, ".intent")
		isStop := false
		if !ok && includeStops {
			stem, isStop = strings.CutSuffix(name, ".stops")
			ok = isStop
		}
		if !ok {
			continue
		}
		markerKey, ok := strings.CutPrefix(stem, configID+"-")
		if !ok {
			continue
		}
		workflow, helper, perHelper := strings.Cut(markerKey, "-")
		if !isDigest(workflow) || key != "" && key != workflow || perHelper && (isStop || !isDigest(helper)) {
			continue
		}
		// Legacy markers have no helper digest. Both forms block even if
		// their contents are empty or incomplete.
		marker, err := syscall.Openat(fd, name, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
		if err != nil && !errors.Is(err, syscall.ENOENT) {
			return &InspectError{Err: err}
		}
		if err == nil {
			syscall.Close(marker)
		}
		return ErrUncertain
	}
	return nil
}

// Begin reserves one helper exclusively, even when siblings begin concurrently.
// The caller must hold the workflow lock and have run CheckWorkflow before
// dispatching any tasks. helper is a generated, non-secret container name.
// Persist before issuing Docker work and clear only after confirming cleanup.
func (s *Store) Begin(configID, workflow, helper string) (*Intent, error) {
	if helper == "" || len(helper) > 128 {
		return nil, errors.New("missing helper intent identity")
	}
	key, err := workflowKey(configID, workflow)
	if err != nil {
		return nil, err
	}
	for _, c := range helper {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return nil, errors.New("invalid helper name")
		}
	}
	if !((helper[0] >= 'a' && helper[0] <= 'z') || (helper[0] >= '0' && helper[0] <= '9')) {
		return nil, errors.New("invalid helper name")
	}
	digest := sha256.Sum256([]byte(helper))
	name := configID + "-" + key + "-" + hex.EncodeToString(digest[:]) + ".intent"
	return s.begin(name, []byte(helper))
}

// BeginStops reserves a ledger for this run, before its first stop request.
// It never opens or overwrites a previous run's ledger.
func (s *Store) BeginStops(configID, workflow string, targets []Target) (*Intent, error) {
	key, err := workflowKey(configID, workflow)
	if err != nil {
		return nil, err
	}
	data, err := stopRecord(targets)
	if err != nil {
		return nil, err
	}
	return s.begin(configID+"-"+key+".stops", data)
}

func (s *Store) begin(name string, data []byte) (*Intent, error) {
	fd, err := syscall.Openat(int(s.dir.Fd()), name, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0600)
	if errors.Is(err, syscall.EEXIST) {
		return nil, ErrUncertain
	}
	if err != nil {
		return nil, fmt.Errorf("create Docker intent: %w", err)
	}
	file := os.NewFile(uintptr(fd), name)
	if err := persist(file, s.dir, data); err != nil {
		return nil, err
	}
	return &Intent{store: s, name: name}, nil
}

func persist(file, dir *os.File, data []byte) error {
	_, writeErr := file.Write(append(data, '\n'))
	syncErr := file.Sync()
	closeErr := file.Close()
	dirErr := dir.Sync()
	if err := errors.Join(writeErr, syncErr, closeErr, dirErr); err != nil {
		// Preserve even an incomplete marker: uncertainty must fail closed.
		return errors.Join(ErrRecoveryRequired, ErrPersistence, fmt.Errorf("persist Docker intent: %w", err))
	}
	return nil
}

// Intent represents a persisted marker, not proof that a helper has stopped.
type Intent struct {
	store *Store
	name  string
}

type Target struct {
	ID    string `json:"id"`
	State string `json:"state"`
}

func stopRecord(targets []Target) ([]byte, error) {
	return json.Marshal(struct {
		Version int      `json:"version"`
		Targets []Target `json:"targets"`
	}{1, targets})
}

// WriteStops replaces the ledger atomically and durably. If interrupted, the
// old or new marker remains; neither is interpreted as an instruction to replay.
func (i *Intent) WriteStops(targets []Target) error {
	data, err := stopRecord(targets)
	if err != nil {
		return err
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	temp := ".update-" + hex.EncodeToString(random[:])
	fd, err := syscall.Openat(int(i.store.dir.Fd()), temp, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return errors.Join(ErrPersistence, ErrRecoveryRequired, err)
	}
	defer syscall.Unlinkat(int(i.store.dir.Fd()), temp)
	file := os.NewFile(uintptr(fd), temp)
	_, writeErr := file.Write(append(data, '\n'))
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return errors.Join(ErrPersistence, ErrRecoveryRequired, err)
	}
	if err := syscall.Renameat(int(i.store.dir.Fd()), temp, int(i.store.dir.Fd()), i.name); err != nil {
		return errors.Join(ErrPersistence, ErrRecoveryRequired, err)
	}
	if err := i.store.dir.Sync(); err != nil {
		return errors.Join(ErrPersistence, ErrRecoveryRequired, err)
	}
	return nil
}

// Clear requires confirmed cleanup while the workflow lock remains held.
func (i *Intent) Clear() error {
	if err := syscall.Unlinkat(int(i.store.dir.Fd()), i.name); err != nil {
		return errors.Join(ErrRecoveryRequired, fmt.Errorf("remove Docker intent: %w", err))
	}
	if err := i.store.dir.Sync(); err != nil {
		return errors.Join(ErrPersistence, ErrRecoveryRequired, fmt.Errorf("sync Docker intent removal: %w", err))
	}
	return nil
}
