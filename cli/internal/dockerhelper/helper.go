// Package dockerhelper executes one prepared Borg backup in a Docker container.
// Workflow integration and transport policy are deliberately separate.
package dockerhelper

import (
	"bytes"
	"context"
	"crypto/rand"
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
	"github.com/Besi97/cairn-backup/cli/internal/dockertarget"
	"github.com/Besi97/cairn-backup/cli/internal/helperintent"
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
}

type RemotePaths struct {
	IdentityFile, KnownHostsFile, PassphraseFile string
	KeysDir, SecurityDir, CacheDir               string
	UID, GID                                     int
}

// Spec contains only one selected backup. IntentStore must remain open until
// Run returns; its marker is persisted before Docker is contacted.
type Spec struct {
	Image, Volume, ConfigID, Workflow string
	StopContainers                    []string
	AutoStop                          bool
	// LocalRepository is mounted at its host path, preserving Borg's recorded
	// repository location and relocation checks.
	LocalRepository string
	Request         Request
	Mounts          []Mount
	Remote          *RemotePaths
	IntentStore     *helperintent.Store
	intent          *helperintent.Intent
	record          *helperintent.Record
}

var volumeName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

// Run creates a named container, attaches to it, and confirms removal before
// clearing the durable marker. Any ambiguous Docker error retains the marker.
func runHelper(ctx context.Context, spec Spec, diagnostics io.Writer) (borg.Result, error) {
	failure := borg.Result{Outcome: borg.Failure, ExitCode: -1}
	if spec.IntentStore == nil || spec.Image == "" || strings.HasPrefix(spec.Image, "-") ||
		!volumeName.MatchString(spec.Volume) || strings.ContainsAny(spec.Image, "\x00\n") {
		return failure, errors.New("invalid Docker helper specification")
	}
	if spec.Request.Dir != "/cairn-volume" || len(spec.Request.Args) == 0 || spec.Request.Args[0] != "create" {
		return failure, errors.New("invalid Docker helper backup")
	}
	if spec.Remote == nil && os.Getenv("CAIRN_DOCKER_TRUST_SHARED_PATHS") != "1" {
		return failure, errors.New("Docker helper requires CAIRN_DOCKER_TRUST_SHARED_PATHS=1 after verifying the daemon shares host paths")
	}
	for _, key := range []string{"BORG_PASSPHRASE_FD", "BORG_PASSCOMMAND", "BORG_RSH", "BORG_KEY_FILE", "BORG_BASE_DIR", "SSH_AUTH_SOCK"} {
		if _, present := os.LookupEnv(key); present {
			return failure, fmt.Errorf("Docker helper cannot inherit %s", key)
		}
	}
	uid, gid := os.Geteuid(), os.Getegid()
	if spec.Remote != nil {
		r := spec.Remote
		if !spec.Request.Access.SSH || spec.LocalRepository != "" || spec.Request.Access.Passphrase != nil || spec.Request.Access.PassphraseFile != "" || spec.Request.Access.IdentityFile != "" || r.UID < 0 || r.GID < 0 {
			return failure, errors.New("remote Docker helper requires an SSH repository and daemon-host credentials")
		}
		uid, gid = r.UID, r.GID
		for _, entry := range []struct {
			source, target string
			readOnly       bool
		}{
			{r.IdentityFile, "/cairn-credentials/identity", true},
			{r.KnownHostsFile, "/cairn-credentials/known_hosts", true},
			{r.PassphraseFile, "/cairn-credentials/passphrase", true},
			{"/etc/passwd", "/etc/passwd", true},
			{r.KeysDir, "/cairn-state/keys", true},
			{r.SecurityDir, "/cairn-state/security", false},
			{r.CacheDir, "/cairn-state/cache", false},
		} {
			if !filepath.IsAbs(entry.source) || strings.ContainsAny(entry.source, ",\x00\n\r") {
				return failure, errors.New("remote Docker helper requires absolute daemon-host paths")
			}
			spec.Mounts = append(spec.Mounts, Mount{Source: entry.source, Destination: entry.target, ReadOnly: entry.readOnly})
		}
		spec.Request.Access.IdentityFile = "/cairn-credentials/identity"
		spec.Request.Access.KnownHostsFile = "/cairn-credentials/known_hosts"
		spec.Request.Access.PassphraseFile = "/cairn-credentials/passphrase"
		spec.Request.Env = map[string]string{"USER": "cairn-uid-" + strconv.Itoa(uid), "BORG_KEYS_DIR": "/cairn-state/keys", "BORG_SECURITY_DIR": "/cairn-state/security", "BORG_CACHE_DIR": "/cairn-state/cache"}
	} else {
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
	}
	if spec.Remote == nil {
		if err := dockertarget.RequireUnix(ctx); err != nil {
			if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
				return borg.Result{Outcome: borg.Interrupted, ExitCode: -1}, err
			}
			return failure, err
		}
	}
	payload, err := json.Marshal(spec.Request)
	if err != nil || len(payload) > 1024*1024 {
		return failure, errors.New("invalid Docker helper request")
	}
	dockerCommand := func(args ...string) *exec.Cmd {
		return exec.Command("docker", dockertarget.Args(ctx, args...)...)
	}
	args := dockertarget.Args(ctx, "create", "--interactive", "--user", strconv.Itoa(uid)+":"+strconv.Itoa(gid))
	for _, mount := range spec.Mounts {
		if !strings.HasPrefix(mount.Source, "/") || !strings.HasPrefix(mount.Destination, "/") ||
			strings.ContainsAny(mount.Source+mount.Destination, ",\x00\n") {
			return failure, errors.New("invalid helper bind mount")
		}
		value := "type=bind,src=" + mount.Source + ",dst=" + mount.Destination
		if mount.ReadOnly {
			value += ",readonly"
		}
		args = append(args, "--mount", value)
	}
	name := ""
	intent := spec.intent
	if intent == nil {
		nameBytes := make([]byte, 16)
		if _, err := rand.Read(nameBytes); err != nil {
			return failure, err
		}
		name = "cairn-helper-" + hex.EncodeToString(nameBytes)
		intent, err = spec.IntentStore.Begin(spec.ConfigID, spec.Workflow, name)
		if err != nil {
			if errors.Is(err, helperintent.ErrUncertain) {
				return failure, errors.Join(err, borg.ErrProcessGroupNotStopped)
			}
			return failure, err
		}
		target := dockertarget.Selected(ctx)
		record := helperintent.Record{Version: 1, Helper: name, HelperState: "not_created", DockerContext: target.Context, DockerHostSHA256: target.HostHash}
		if err := intent.WriteRecord(record); err != nil {
			return failure, err
		}
		spec.record = &record
	} else {
		name = spec.record.Helper
	}
	clear := func() error {
		if spec.intent != nil {
			return nil // The caller owns the combined marker.
		}
		return intent.Clear()
	}
	// Docker's volume mount would silently create a missing named volume.
	inspect := dockerCommand("volume", "inspect", spec.Volume)
	inspect.Stdout, inspect.Stderr = io.Discard, io.Discard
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
	args = append(args, "--name", name, "--mount", "type=volume,src="+spec.Volume+",dst=/cairn-volume,readonly,volume-nocopy", spec.Image, "__docker-volume-helper")
	if spec.record != nil {
		spec.record.HelperState = "create_requested"
		if err := intent.WriteRecord(*spec.record); err != nil {
			return failure, err
		}
	}
	create := exec.Command("docker", args...)
	create.Stdout, create.Stderr = io.Discard, io.Discard
	if err := borg.RunOwnedProcess(ctx, create); err != nil {
		// Docker may have created the container even if the client lost contact.
		err = errors.Join(fmt.Errorf("create Docker helper (manual recovery required): %w", err), borg.ErrProcessGroupNotStopped, helperintent.ErrRecoveryRequired)
		if borg.IsCancellation(err) {
			return borg.Result{Outcome: borg.Interrupted, ExitCode: -1}, err
		}
		return failure, err
	}
	start := dockerCommand("start", "--attach", "--interactive", name)
	// Helper diagnostics use stdout. Docker CLI stderr can contain daemon-host
	// mount and credential paths and must not be forwarded.
	start.Stdin, start.Stdout, start.Stderr = bytes.NewReader(payload), diagnostics, io.Discard
	runErr := borg.RunOwnedProcess(ctx, start)
	interrupted := ctx.Err() != nil && borg.IsCancellation(runErr)
	// Removal has an independent deadline even after the workflow is cancelled.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	var status bytes.Buffer
	inspectState := dockerCommand("inspect", "--format", "{{.State.Status}} {{.State.ExitCode}}", name)
	inspectState.Stdout, inspectState.Stderr = &status, io.Discard
	statusErr := borg.RunOwnedProcess(cleanupCtx, inspectState)
	fields := strings.Fields(status.String())
	code := -1
	if statusErr == nil && len(fields) == 2 && fields[0] == "exited" {
		code, statusErr = strconv.Atoi(fields[1])
	} else if statusErr == nil {
		statusErr = errors.New("Docker helper did not report a completed state")
	}
	remove := dockerCommand("rm", "--force", name)
	remove.Stdout, remove.Stderr = io.Discard, io.Discard
	if err := borg.RunOwnedProcess(cleanupCtx, remove); err != nil {
		cleanupErr := errors.Join(fmt.Errorf("remove Docker helper (manual recovery required): %w", err), borg.ErrProcessGroupNotStopped, helperintent.ErrRecoveryRequired)
		result, primary := helperOutcome(code, statusErr, runErr, interrupted)
		return result, &helperCleanupFailure{primary: primary, cleanup: cleanupErr}
	}
	if spec.record != nil && spec.intent != nil {
		spec.record.HelperState = "removed"
		if err := intent.WriteRecord(*spec.record); err != nil {
			result, primary := helperOutcome(code, statusErr, runErr, interrupted)
			return result, &helperCleanupFailure{primary: primary, cleanup: errors.Join(err, borg.ErrProcessGroupNotStopped)}
		}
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
