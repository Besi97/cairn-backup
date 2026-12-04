// Package helperintent records container work that cannot inherit Cairn locks.
// It is not yet connected to workflow execution.
package helperintent

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// ErrUncertain means a previous helper may still exist. An operator must
// verify and remove it before removing the intent; it is never auto-recovered.
var ErrUncertain = errors.New("helper intent already exists; manual recovery required")

// Store uses a persistent, private directory, never XDG_RUNTIME_DIR, which may
// disappear while a Docker container survives a reboot or a Cairn crash.
type Store struct{ dir *os.File }

// Open creates or opens a private directory under an absolute state directory.
func Open(state string) (*Store, error) {
	if !filepath.IsAbs(state) {
		return nil, errors.New("helper state directory must be absolute")
	}
	if err := os.MkdirAll(state, 0700); err != nil {
		return nil, fmt.Errorf("create helper state parent: %w", err)
	}
	base, err := os.Open(state)
	if err != nil {
		return nil, err
	}
	defer base.Close()
	info, err := base.Stat()
	if err != nil || !info.IsDir() || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0022 != 0 {
		return nil, errors.New("helper state parent must be user-owned and not group/world writable")
	}
	if err := syscall.Mkdirat(int(base.Fd()), "cairn-helper-intents", 0700); err != nil && !errors.Is(err, syscall.EEXIST) {
		return nil, err
	}
	fd, err := syscall.Openat(int(base.Fd()), "cairn-helper-intents", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	dir := os.NewFile(uintptr(fd), "cairn-helper-intents")
	info, err = dir.Stat()
	if err != nil || !info.IsDir() || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || info.Sys().(*syscall.Stat_t).Mode&07777 != 0700 {
		dir.Close()
		return nil, errors.New("helper intent directory must be user-owned with mode 0700")
	}
	// Make creation of the directory durable before any helper is launched.
	if err := base.Sync(); err != nil {
		dir.Close()
		return nil, err
	}
	return &Store{dir: dir}, nil
}

func (s *Store) Close() error { return s.dir.Close() }

// Begin must be called while the workflow lock is held and before starting a
// helper. configID must be the canonical config digest; helper is a generated,
// non-secret Docker container name. The returned intent must only be cleared
// after Docker confirms that the helper no longer exists.
func (s *Store) Begin(configID, workflow, helper string) (*Intent, error) {
	if len(configID) != 64 || workflow == "" || helper == "" || len(helper) > 128 {
		return nil, errors.New("missing helper intent identity")
	}
	if _, err := hex.DecodeString(configID); err != nil {
		return nil, errors.New("invalid config digest")
	}
	for _, c := range helper {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return nil, errors.New("invalid helper name")
		}
	}
	if !((helper[0] >= 'a' && helper[0] <= 'z') || (helper[0] >= '0' && helper[0] <= '9')) {
		return nil, errors.New("invalid helper name")
	}
	key := sha256.Sum256([]byte(configID + "\x00" + workflow))
	name := hex.EncodeToString(key[:]) + ".intent"
	fd, err := syscall.Openat(int(s.dir.Fd()), name, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0600)
	if errors.Is(err, syscall.EEXIST) {
		return nil, ErrUncertain
	}
	if err != nil {
		return nil, fmt.Errorf("create helper intent: %w", err)
	}
	file := os.NewFile(uintptr(fd), name)
	_, writeErr := fmt.Fprintln(file, helper)
	syncErr := file.Sync()
	closeErr := file.Close()
	dirErr := s.dir.Sync()
	if err := errors.Join(writeErr, syncErr, closeErr, dirErr); err != nil {
		// Preserve even an incomplete marker: uncertainty must fail closed.
		return nil, fmt.Errorf("persist helper intent (manual recovery required): %w", err)
	}
	return &Intent{store: s, name: name}, nil
}

// Intent represents a persisted marker, not proof that a helper has stopped.
type Intent struct {
	store *Store
	name  string
}

// Clear is only safe after confirmed helper removal, while the workflow lock
// remains held. A failed clear must be treated as requiring manual recovery.
func (i *Intent) Clear() error {
	if err := syscall.Unlinkat(int(i.store.dir.Fd()), i.name); err != nil {
		return fmt.Errorf("remove helper intent: %w", err)
	}
	if err := i.store.dir.Sync(); err != nil {
		return fmt.Errorf("sync helper intent removal: %w", err)
	}
	return nil
}
