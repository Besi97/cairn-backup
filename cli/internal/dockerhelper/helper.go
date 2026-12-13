// Package dockerhelper executes one prepared Borg backup in a Docker container.
// Workflow integration and transport policy are deliberately separate.
package dockerhelper

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
	"github.com/Besi97/cairn-backup/cli/internal/helperintent"
	"github.com/Besi97/cairn-backup/cli/internal/volume"
)

// Request is the private stdin protocol between the host and Cairn image.
// It contains exactly one prepared backup and may contain a secret.
type Request struct {
	Args   []string
	Dir    string
	Access borg.AccessOptions
	Env    map[string]string
}

// RunInside runs a single request. Nothing from the host environment or another
// workflow is decoded. Diagnostics are streamed separately from the protocol.
func RunInside(ctx context.Context, input io.Reader, diagnostics io.Writer) int {
	var request Request
	decoder := json.NewDecoder(io.LimitReader(input, 1024*1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || len(request.Args) == 0 || request.Args[0] != "create" || request.Dir != "/cairn-volume" {
		fmt.Fprintln(diagnostics, "invalid helper backup request")
		return 2
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		fmt.Fprintln(diagnostics, "invalid helper backup request")
		return 2
	}
	result, err := (borg.Runner{}).Run(ctx, borg.Request{
		Args: request.Args, Dir: request.Dir, Access: request.Access, Env: request.Env, Diagnostics: diagnostics,
	})
	if err != nil {
		fmt.Fprintln(diagnostics, "helper backup failed:", err)
	}
	switch result.Outcome {
	case borg.Success:
		return 0
	case borg.Warning:
		return 1
	default:
		return 2
	}
}

// Mount is a bind mount prepared by the caller. Destination must be an
// absolute container path, source an absolute path on the local Docker host.
type Mount struct {
	Source, Destination string
	ReadOnly            bool
	RecursiveReadOnly   bool
}

// Argument encodes whole CSV fields, including their keys. Shell quoting is
// neither needed nor sufficient for Docker's --mount parser.
func (m Mount) Argument() (string, error) {
	if !filepath.IsAbs(m.Source) || !filepath.IsAbs(m.Destination) ||
		strings.ContainsAny(m.Source+m.Destination, ",\x00\r\n") {
		return "", errors.New("invalid helper bind mount")
	}
	fields := []string{"type=bind", "src=" + m.Source, "dst=" + m.Destination}
	if m.ReadOnly {
		fields = append(fields, "readonly")
	}
	if m.RecursiveReadOnly {
		if !m.ReadOnly {
			return "", errors.New("recursive read-only requires a read-only bind mount")
		}
		fields = append(fields, "bind-recursive=readonly", "bind-propagation=rprivate")
	}
	var out bytes.Buffer
	writer := csv.NewWriter(&out)
	if err := writer.Write(fields); err != nil {
		return "", err
	}
	writer.Flush()
	if err := writer.Error(); err != nil {
		return "", err
	}
	return strings.TrimSuffix(out.String(), "\n"), nil
}

// Spec contains only one selected backup. IntentStore must remain open until
// Run returns; its marker is persisted before Docker is contacted.
type Spec struct {
	Image, Volume, ConfigID, Workflow string
	BindSource                        string
	// LocalRepository is mounted at its host path, preserving Borg's recorded
	// repository location and relocation checks.
	LocalRepository string
	Request         Request
	Mounts          []Mount
	IntentStore     *helperintent.Store
}

var volumeName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

type helperCleanupFailure struct {
	primary error
	cleanup error
}

func (e *helperCleanupFailure) Error() string { return e.cleanup.Error() }

func Run(ctx context.Context, spec Spec, diagnostics io.Writer) (borg.Result, error) {
	result, err, cleanup := RunWithCleanup(ctx, spec, diagnostics)
	if result.Outcome == borg.Interrupted && cleanup != nil {
		cleanup = &borg.SecondaryError{Err: cleanup}
	}
	return result, errors.Join(err, cleanup)
}

// RunWithCleanup reports helper cleanup separately from the backup outcome.
func RunWithCleanup(ctx context.Context, spec Spec, diagnostics io.Writer) (borg.Result, error, error) {
	if err := spec.validateSource(); err != nil {
		return borg.Result{Outcome: borg.Failure, ExitCode: -1}, err, nil
	}
	if spec.BindSource != "" {
		if err := checkRecursiveReadOnly(ctx); err != nil {
			outcome := borg.Failure
			if borg.IsCancellation(err) {
				outcome = borg.Interrupted
			}
			return borg.Result{Outcome: outcome, ExitCode: -1}, err, nil
		}
	}
	result, err := runHelper(ctx, spec, diagnostics)
	var cleanup *helperCleanupFailure
	if errors.As(err, &cleanup) {
		return result, cleanup.primary, cleanup.cleanup
	}
	return result, err, nil
}

// Source identifies the selected mount for discovery and display.
func (s Spec) Source() string {
	if s.BindSource != "" {
		return s.BindSource
	}
	return s.Volume
}

func (s Spec) validateSource() error {
	if (s.Volume == "") == (s.BindSource == "") {
		return errors.New("provide exactly one volume or bind_source")
	}
	if s.BindSource != "" {
		return volume.BindDirectory(s.BindSource)
	}
	if !volumeName.MatchString(s.Volume) {
		return errors.New("invalid Docker volume name")
	}
	return nil
}

// Run creates a named container, attaches to it, and confirms removal before
// clearing the durable marker. Any ambiguous Docker error retains the marker.
func runHelper(ctx context.Context, spec Spec, diagnostics io.Writer) (borg.Result, error) {
	failure := borg.Result{Outcome: borg.Failure, ExitCode: -1}
	if spec.IntentStore == nil || spec.Image == "" || strings.HasPrefix(spec.Image, "-") ||
		strings.ContainsAny(spec.Image, "\x00\n") {
		return failure, errors.New("invalid Docker helper specification")
	}
	if spec.BindSource != "" {
		spec.Mounts = append(spec.Mounts, Mount{Source: spec.BindSource, Destination: "/cairn-volume", ReadOnly: true})
	}
	if spec.Request.Dir != "/cairn-volume" || len(spec.Request.Args) == 0 || spec.Request.Args[0] != "create" {
		return failure, errors.New("invalid Docker helper backup")
	}
	if os.Getenv("CAIRN_DOCKER_TRUST_SHARED_PATHS") != "1" {
		return failure, errors.New("Docker helper requires CAIRN_DOCKER_TRUST_SHARED_PATHS=1 after verifying the daemon shares host paths")
	}
	for _, key := range []string{"BORG_PASSPHRASE_FD", "BORG_PASSCOMMAND", "BORG_RSH", "BORG_KEY_FILE", "BORG_BASE_DIR", "SSH_AUTH_SOCK"} {
		if _, present := os.LookupEnv(key); present {
			return failure, fmt.Errorf("Docker helper cannot inherit %s", key)
		}
	}
	if value, present := os.LookupEnv("BORG_PASSPHRASE"); present && spec.Request.Access.Passphrase == nil && spec.Request.Access.PassphraseFile == "" {
		spec.Request.Access.Passphrase = &value
	}
	if spec.Request.Access.SSH {
		if spec.Request.Access.IdentityFile == "" {
			return failure, errors.New("Docker helper SSH requires an explicit identity_file")
		}
		home, err := os.UserHomeDir()
		if err != nil || !filepath.IsAbs(home) {
			return failure, errors.New("cannot resolve SSH known-hosts file")
		}
		for _, entry := range []struct{ source, target string }{
			{spec.Request.Access.IdentityFile, "/cairn-credentials/identity"},
			{filepath.Join(home, ".ssh", "known_hosts"), "/cairn-credentials/known_hosts"},
			{"/etc/passwd", "/etc/passwd"},
		} {
			path, err := filepath.EvalSymlinks(entry.source)
			if err != nil {
				return failure, fmt.Errorf("resolve SSH access file: %w", err)
			}
			info, err := os.Stat(path)
			if err != nil || !info.Mode().IsRegular() {
				return failure, errors.New("SSH access file must be regular")
			}
			spec.Mounts = append(spec.Mounts, Mount{Source: path, Destination: entry.target, ReadOnly: true})
		}
		spec.Request.Access.IdentityFile = "/cairn-credentials/identity"
		spec.Request.Access.KnownHostsFile = "/cairn-credentials/known_hosts"
	} else if spec.Request.Access.IdentityFile != "" {
		return failure, errors.New("identity file requires SSH support")
	}
	if spec.Request.Access.Passphrase != nil && spec.Request.Access.PassphraseFile != "" {
		return failure, errors.New("passphrase and passphrase file are mutually exclusive")
	}
	if spec.LocalRepository != "" {
		if !filepath.IsAbs(spec.LocalRepository) {
			return failure, errors.New("local repository must be absolute")
		}
		resolved, err := filepath.EvalSymlinks(spec.LocalRepository)
		if err != nil {
			return failure, fmt.Errorf("resolve local repository: %w", err)
		}
		info, err := os.Stat(resolved)
		if err != nil || !info.IsDir() {
			return failure, errors.New("local repository must be a directory")
		}
		for _, mount := range spec.Mounts {
			if mount.Destination == spec.LocalRepository || strings.HasPrefix(mount.Destination, spec.LocalRepository+"/") {
				return failure, errors.New("reserved helper repository mount")
			}
		}
		spec.Mounts = append(append([]Mount(nil), spec.Mounts...), Mount{
			Source: resolved, Destination: spec.LocalRepository,
		})
	}
	if path := spec.Request.Access.PassphraseFile; path != "" {
		if !filepath.IsAbs(path) {
			return failure, errors.New("passphrase file must be absolute")
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			return failure, fmt.Errorf("resolve passphrase file: %w", err)
		}
		info, err := os.Stat(resolved)
		if err != nil || !info.Mode().IsRegular() {
			return failure, errors.New("passphrase file must be a regular file")
		}
		spec.Mounts = append(append([]Mount(nil), spec.Mounts...), Mount{
			Source: resolved, Destination: "/cairn-credentials/passphrase", ReadOnly: true,
		})
		spec.Request.Access.PassphraseFile = "/cairn-credentials/passphrase"
	}
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return failure, errors.New("cannot resolve Borg client state")
	}
	configHome := os.Getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(configHome) {
		configHome = filepath.Join(home, ".config")
	}
	cacheHome := os.Getenv("XDG_CACHE_HOME")
	if !filepath.IsAbs(cacheHome) {
		cacheHome = filepath.Join(home, ".cache")
	}
	// Borg records a username using Python's getpass.getuser. The host UID may
	// not exist in the image's passwd database, even for a local repository.
	spec.Request.Env = map[string]string{"USER": "cairn-uid-" + strconv.Itoa(os.Geteuid())}
	for _, entry := range []struct{ key, fallback, target string }{
		{"BORG_KEYS_DIR", filepath.Join(configHome, "borg", "keys"), "/cairn-state/keys"},
		{"BORG_SECURITY_DIR", filepath.Join(configHome, "borg", "security"), "/cairn-state/security"},
		{"BORG_CACHE_DIR", filepath.Join(cacheHome, "borg"), "/cairn-state/cache"},
	} {
		path := os.Getenv(entry.key)
		if path == "" {
			path = entry.fallback
		}
		if !filepath.IsAbs(path) {
			return failure, fmt.Errorf("%s must be absolute", entry.key)
		}
		if err := os.MkdirAll(path, 0700); err != nil {
			return failure, fmt.Errorf("prepare Borg client state: %w", err)
		}
		path, err = filepath.EvalSymlinks(path)
		if err != nil {
			return failure, err
		}
		spec.Mounts = append(spec.Mounts, Mount{Source: path, Destination: entry.target, ReadOnly: entry.key == "BORG_KEYS_DIR"})
		spec.Request.Env[entry.key] = entry.target
	}
	host := os.Getenv("DOCKER_HOST")
	if host == "" {
		host = "unix:///var/run/docker.sock"
	}
	if !strings.HasPrefix(host, "unix:///") {
		return failure, errors.New("Docker helper requires a local Unix socket")
	}
	payload, err := json.Marshal(spec.Request)
	if err != nil || len(payload) > 1024*1024 {
		return failure, errors.New("invalid Docker helper request")
	}
	args := []string{"--host", host, "create", "--interactive", "--user",
		strconv.Itoa(os.Geteuid()) + ":" + strconv.Itoa(os.Getegid())}
	for _, mount := range spec.Mounts {
		if spec.BindSource != "" && mount.ReadOnly {
			mount.RecursiveReadOnly = true
		}
		value, err := mount.Argument()
		if err != nil {
			return failure, err
		}
		args = append(args, "--mount", value)
	}
	nameBytes := make([]byte, 16)
	if _, err := rand.Read(nameBytes); err != nil {
		return failure, err
	}
	name := "cairn-helper-" + hex.EncodeToString(nameBytes)
	intent, err := spec.IntentStore.Begin(spec.ConfigID, spec.Workflow, name)
	if err != nil {
		if errors.Is(err, helperintent.ErrUncertain) {
			return failure, errors.Join(err, borg.ErrProcessGroupNotStopped)
		}
		return failure, err
	}
	clear := func() error {
		err := intent.Clear()
		// A failed unlink leaves a marker for the restart guard to find.
		// A failed sync after unlink may hide the outstanding record.
		if errors.Is(err, helperintent.ErrPersistence) {
			err = errors.Join(err, borg.ErrProcessGroupNotStopped)
		}
		return err
	}
	// Bind mounts use --mount, which rejects missing daemon-side sources.
	// Docker's volume mount would silently create a missing named volume.
	if spec.Volume != "" {
		inspect := exec.Command("docker", "--host", host, "volume", "inspect", spec.Volume)
		inspect.Stdout, inspect.Stderr = io.Discard, diagnostics
		if err := borg.RunOwnedProcess(ctx, inspect); err != nil {
			clearErr := clear()
			if borg.IsCancellation(err) {
				if clearErr != nil {
					clearErr = &borg.SecondaryError{Err: clearErr}
				}
				return borg.Result{Outcome: borg.Interrupted, ExitCode: -1}, errors.Join(err, clearErr)
			}
			return failure, errors.Join(fmt.Errorf("inspect Docker volume: %w", err), clearErr)
		}
		args = append(args, "--mount", "type=volume,src="+spec.Volume+",dst=/cairn-volume,readonly,volume-nocopy")
	}
	args = append(args, "--name", name, spec.Image, "__docker-volume-helper")
	create := exec.Command("docker", args...)
	create.Stdout, create.Stderr = io.Discard, diagnostics
	if err := borg.RunOwnedProcess(ctx, create); err != nil {
		result := failure
		if borg.IsCancellation(err) {
			result.Outcome = borg.Interrupted
		}
		if create.Process != nil {
			// Docker may have created the container even if the client lost contact.
			return result, errors.Join(fmt.Errorf("create Docker helper (manual recovery required): %w", err), borg.ErrProcessGroupNotStopped, helperintent.ErrRecoveryRequired)
		}
		primary := fmt.Errorf("create Docker helper: %w", err)
		if err := clear(); err != nil {
			return result, &helperCleanupFailure{primary: primary, cleanup: err}
		}
		return result, primary
	}
	start := exec.Command("docker", "--host", host, "start", "--attach", "--interactive", name)
	start.Stdin, start.Stdout, start.Stderr = bytes.NewReader(payload), diagnostics, diagnostics
	runErr := borg.RunOwnedProcess(ctx, start)
	interrupted := ctx.Err() != nil && borg.IsCancellation(runErr)
	// Removal has an independent deadline even after the workflow is cancelled.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	var status bytes.Buffer
	inspectState := exec.Command("docker", "--host", host, "inspect", "--format", "{{.State.Status}} {{.State.ExitCode}}", name)
	inspectState.Stdout, inspectState.Stderr = &status, diagnostics
	statusErr := borg.RunOwnedProcess(cleanupCtx, inspectState)
	fields := strings.Fields(status.String())
	code := -1
	if statusErr == nil && len(fields) == 2 && fields[0] == "exited" {
		code, statusErr = strconv.Atoi(fields[1])
	} else if statusErr == nil {
		statusErr = errors.New("Docker helper did not report a completed state")
	}
	remove := exec.Command("docker", "--host", host, "rm", "--force", name)
	remove.Stdout, remove.Stderr = io.Discard, diagnostics
	if err := borg.RunOwnedProcess(cleanupCtx, remove); err != nil {
		cleanupErr := errors.Join(fmt.Errorf("remove Docker helper (manual recovery required): %w", err), borg.ErrProcessGroupNotStopped, helperintent.ErrRecoveryRequired)
		result, primary := helperOutcome(code, statusErr, runErr, interrupted)
		return result, &helperCleanupFailure{primary: primary, cleanup: cleanupErr}
	}
	if err := clear(); err != nil {
		result, primary := helperOutcome(code, statusErr, runErr, interrupted)
		return result, &helperCleanupFailure{primary: primary, cleanup: err}
	}
	return helperOutcome(code, statusErr, runErr, interrupted)
}

func helperOutcome(code int, statusErr, runErr error, interrupted bool) (borg.Result, error) {
	failure := borg.Result{Outcome: borg.Failure, ExitCode: -1}
	if interrupted {
		return borg.Result{Outcome: borg.Interrupted, ExitCode: -1}, runErr
	}
	if errors.Is(runErr, borg.ErrProcessGroupNotStopped) {
		return failure, runErr
	}
	if statusErr != nil {
		return failure, fmt.Errorf("inspect Docker helper result: %w", statusErr)
	}
	switch code {
	case 0:
		if runErr == nil {
			return borg.Result{Outcome: borg.Success, ExitCode: 0}, nil
		}
	case 1:
		if warningExit(runErr) {
			return borg.Result{Outcome: borg.Warning, ExitCode: 1}, nil
		}
	}
	return borg.Result{Outcome: borg.Failure, ExitCode: code}, fmt.Errorf("Docker helper failed with exit code %d: %v", code, runErr)
}

// A lifecycle wrapper or joined error must never be reduced to a warning.
func warningExit(err error) bool {
	if err == nil {
		return true
	}
	exit, ok := err.(*exec.ExitError)
	return ok && exit.ExitCode() == 1
}
