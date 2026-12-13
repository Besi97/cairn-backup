// Package workflow prepares and executes configured workflows without a scheduler
// or command parsing. The standalone operation packages remain config-independent.
package workflow

import (
	"encoding/hex"
	"fmt"
	"io/fs"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/Besi97/cairn-backup/cli/internal/backup"
	"github.com/Besi97/cairn-backup/cli/internal/borg"
	"github.com/Besi97/cairn-backup/cli/internal/buildinfo"
	"github.com/Besi97/cairn-backup/cli/internal/check"
	"github.com/Besi97/cairn-backup/cli/internal/compact"
	"github.com/Besi97/cairn-backup/cli/internal/config"
	"github.com/Besi97/cairn-backup/cli/internal/dockerhelper"
	"github.com/Besi97/cairn-backup/cli/internal/prune"
	"github.com/Besi97/cairn-backup/cli/internal/recovery/assertions"
	"github.com/Besi97/cairn-backup/cli/internal/recovery/drill"
	"github.com/Besi97/cairn-backup/cli/internal/recovery/selection"
)

// Plan contains prepared operations, not open files or running subprocesses.
// Treat it as sensitive: its requests may contain inline credentials.
type Plan struct {
	Name      string
	Stages    [][]Task
	OnFailure []Task
	Finally   []Task
}

type Task struct {
	Type         string
	Repository   string
	Scope        string
	Request      borg.Request
	Drill        *drill.Options
	Command      *Command
	Docker       *dockerhelper.Spec
	Destinations []BackupDestination
}

type BackupDestination struct {
	Repository string
	Request    borg.Request
}

// TaskAttribution supplies the names needed to report a task without preparing it.
func TaskAttribution(task config.Task) Task {
	prepared := Task{Type: task.Type, Repository: task.Repository}
	for _, name := range task.Repositories {
		prepared.Destinations = append(prepared.Destinations, BackupDestination{Repository: name})
	}
	return prepared
}

type Command struct {
	Program   string
	Args      []string
	Dir       string
	Timeout   time.Duration
	Container string
}

// Prepare adapts a fully loaded configuration to the same primitives used by
// standalone commands. A single supplied time makes archive naming deterministic.
// It does not execute Borg, check path existence, or open credentials.
func Prepare(selected *config.Config, name string, now time.Time) (Plan, error) {
	definition, ok := selected.Workflows[name]
	if !ok {
		return Plan{}, fmt.Errorf("unknown workflow %q", name)
	}
	plan := Plan{Name: name}
	for i, task := range definition.OnFailure {
		prepared, err := prepareCommand(task, selected.Directory)
		if err != nil {
			return Plan{}, fmt.Errorf("on_failure task %d: %w", i+1, err)
		}
		plan.OnFailure = append(plan.OnFailure, prepared)
	}
	for i, task := range definition.Finally {
		prepared, err := prepareCommand(task, selected.Directory)
		if err != nil {
			return Plan{}, fmt.Errorf("finally task %d: %w", i+1, err)
		}
		plan.Finally = append(plan.Finally, prepared)
	}
	for i, stage := range definition.Stages {
		tasks := make([]Task, 0, len(stage.Tasks))
		for j, task := range stage.Tasks {
			if task.Type == "command" || task.Type == "shell" || task.Type == "docker_exec" {
				prepared, err := prepareCommand(task, selected.Directory)
				if err != nil {
					return Plan{}, fmt.Errorf("stage %d task %d: %w", i+1, j+1, err)
				}
				tasks = append(tasks, prepared)
				continue
			}
			prepared, err := prepareTaskRepositories(task, selected, now)
			if err != nil {
				if err == errHelperImageVersion || err == errUnknownRepository {
					return Plan{}, fmt.Errorf("stage %d task %d: %w", i+1, j+1, err)
				}
				// Preparation errors must not quote configured values.
				return Plan{}, fmt.Errorf("stage %d task %d: cannot prepare %s task", i+1, j+1, task.Type)
			}
			tasks = append(tasks, prepared)
		}
		plan.Stages = append(plan.Stages, tasks)
	}
	return plan, nil
}

var errUnknownRepository = fmt.Errorf("unknown repository")

func prepareTaskRepositories(task config.Task, selected *config.Config, now time.Time) (Task, error) {
	prepared := TaskAttribution(task)
	if task.Repositories == nil {
		repository, ok := selected.Repositories[task.Repository]
		if !ok {
			return Task{}, errUnknownRepository
		}
		return prepareTask(task, repository, selected.Directory, now)
	}
	for i, name := range task.Repositories {
		repository, ok := selected.Repositories[name]
		if !ok {
			return Task{}, errUnknownRepository
		}
		request, err := prepareBackup(task, repository, selected.Directory, now)
		if err != nil {
			return Task{}, err
		}
		prepared.Scope = "archive template: " + request.Archive
		prepared.Destinations[i].Request = request.Request
	}
	return prepared, nil
}

func prepareBackup(task config.Task, repository config.Repository, directory string, now time.Time) (backup.Prepared, error) {
	prepared, err := backup.Prepare(backup.Options{
		Repository: repository.Location, ArchivePrefix: task.ArchivePrefix,
		ArchiveName: task.ArchiveName, SourceRoot: task.SourceRoot,
		Sources: task.Sources, Excludes: task.Exclude, LockWait: task.LockWait,
		PassphraseFile: repository.PassphraseFile, IdentityFile: repository.IdentityFile,
	}, directory, now)
	prepared.Request.Access.Passphrase = repository.Passphrase
	return prepared, err
}

var releaseVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+([.-][A-Za-z0-9.]+)?$`)
var errHelperImageVersion = fmt.Errorf("cannot select a Docker helper image for this Cairn version; set image to a trusted, compatible Cairn image")

func helperImage(override, version string) (string, error) {
	if override != "" {
		return override, nil
	}
	// Release tags include a leading v and are limited to 106 characters.
	if len(version)+1 > 106 || !releaseVersion.MatchString(version) {
		return "", errHelperImageVersion
	}
	return "ghcr.io/besi97/cairn-backup:v" + version, nil
}

func prepareCommand(task config.Task, directory string) (Task, error) {
	timeout := task.TimeoutSeconds
	if timeout == 0 {
		timeout = config.DefaultCommandTimeoutSeconds
	}
	if timeout < 0 || int64(timeout) > int64(math.MaxInt64)/int64(time.Second) {
		return Task{}, fmt.Errorf("invalid command timeout")
	}
	program, args, scope := task.Program, append([]string(nil), task.Args...), "trusted executable command"
	if task.Type == "shell" {
		program, args, scope = task.Shell, []string{"-c", task.Command}, "trusted shell command"
	}
	if task.Type == "docker_exec" {
		program, args, scope = "docker", append([]string{"exec", task.Container, task.Program}, task.Args...), "trusted Docker container exec"
	}
	return Task{Type: task.Type, Scope: scope, Command: &Command{
		Program: program, Args: args, Dir: directory, Timeout: time.Duration(timeout) * time.Second, Container: task.Container,
	}}, nil
}

func prepareTask(task config.Task, repository config.Repository, directory string, now time.Time) (Task, error) {
	result := Task{Type: task.Type, Repository: task.Repository}
	switch task.Type {
	case "docker_volume_backup":
		image, err := helperImage(task.Image, buildinfo.Version)
		if err != nil {
			return Task{}, err
		}
		repo, err := borg.PrepareRepository(borg.RepositoryOptions{Repository: repository.Location, IdentityFile: repository.IdentityFile}, directory)
		if err != nil {
			return Task{}, err
		}
		location := repo.Location
		local := ""
		if !repo.Access.SSH {
			local = strings.TrimPrefix(location, "file://")
		}
		prepared, err := backup.Prepare(backup.Options{
			Repository: location, ArchivePrefix: task.ArchivePrefix, ArchiveName: task.ArchiveName,
			SourceRoot: "/cairn-volume", Sources: []string{"."}, Excludes: task.Exclude, LockWait: task.LockWait,
			PassphraseFile: repository.PassphraseFile, IdentityFile: repository.IdentityFile,
		}, directory, now)
		if err != nil {
			return Task{}, err
		}
		prepared.Request.Access.Passphrase = repository.Passphrase
		result.Docker = &dockerhelper.Spec{Image: image, Volume: task.Volume, BindSource: task.BindSource, LocalRepository: local, StopContainers: append([]string(nil), task.StopContainers...), AutoStop: task.AutoStop,
			Request: dockerhelper.Request{Args: prepared.Request.Args, Dir: "/cairn-volume", Access: prepared.Request.Access}}
		result.Scope = "archive template: " + prepared.Archive + "; live Docker volume (not a snapshot)"
		if task.BindSource != "" {
			result.Scope = "archive template: " + prepared.Archive + "; live bind source (not a snapshot)"
		}
	case "recovery_check":
		repo, err := borg.PrepareRepository(borg.RepositoryOptions{Repository: repository.Location, PassphraseFile: repository.PassphraseFile, IdentityFile: repository.IdentityFile}, directory)
		if err != nil {
			return Task{}, err
		}
		repo.Access.Passphrase = repository.Passphrase
		options := &drill.Options{Repository: repo, Dir: directory, LockWait: task.LockWait, Selector: selection.Selector{Exact: task.ArchiveName, LatestPrefix: task.ArchivePrefix}, Paths: append([]string(nil), task.Paths...), WholeArchive: task.WholeArchive}
		for _, c := range task.Checks {
			check := assertions.Check{Kind: assertions.Kind(c.Kind), Path: c.Path, Size: c.Size, Bytes: []byte(c.Bytes), Count: c.Count}
			switch c.Type {
			case "directory":
				check.Type = fs.ModeDir
			case "symlink":
				check.Type = fs.ModeSymlink
			case "fifo":
				check.Type = fs.ModeNamedPipe
			case "socket":
				check.Type = fs.ModeSocket
			case "block_device":
				check.Type = fs.ModeDevice
			case "char_device":
				check.Type = fs.ModeDevice | fs.ModeCharDevice
			}
			if c.Kind == "file_sha256" {
				digest, err := hex.DecodeString(c.SHA256)
				if err != nil || len(digest) != len(check.Digest) {
					return Task{}, fmt.Errorf("invalid digest")
				}
				copy(check.Digest[:], digest)
			}
			options.Checks = append(options.Checks, check)
		}
		if task.Sample != nil {
			options.Sample = &drill.SampleOptions{LiveRoot: task.Sample.LiveRoot, Limit: task.Sample.Limit}
		}
		result.Drill, result.Scope = options, "recovery drill"
	case "backup":
		prepared, err := prepareBackup(task, repository, directory, now)
		if err != nil {
			return Task{}, err
		}
		result.Request, result.Scope = prepared.Request, "archive template: "+prepared.Archive
		return result, nil
	case "prune":
		prepared, err := prune.Prepare(prune.Options{
			Repository: repository.Location, ArchivePrefix: task.ArchivePrefix,
			LockWait: task.LockWait, PassphraseFile: repository.PassphraseFile,
			IdentityFile: repository.IdentityFile,
			Retention: prune.Retention{
				Within: task.KeepWithin, Secondly: task.KeepSecondly, Minutely: task.KeepMinutely,
				Hourly: task.KeepHourly, Daily: task.KeepDaily, Weekly: task.KeepWeekly,
				Monthly: task.KeepMonthly, Yearly: task.KeepYearly,
			},
		}, directory)
		if err != nil {
			return Task{}, err
		}
		result.Request, result.Scope = prepared.Request, "archive selector: "+prepared.Selector
	case "compact":
		request, err := compact.Prepare(compact.Options{
			Repository: repository.Location, IdentityFile: repository.IdentityFile,
			LockWait: task.LockWait,
		}, directory)
		if err != nil {
			return Task{}, err
		}
		result.Request, result.Scope = request, "whole repository; reclaiming eligible space"
	case "check":
		request, err := check.Prepare(check.Options{
			Repository: repository.Location, PassphraseFile: repository.PassphraseFile,
			IdentityFile: repository.IdentityFile, LockWait: task.LockWait,
			VerifyData: task.VerifyData,
		}, directory)
		if err != nil {
			return Task{}, err
		}
		result.Request = request
		result.Scope = "whole repository consistency and all archive metadata; file contents are NOT cryptographically verified; no repair"
		if task.VerifyData {
			result.Scope = "whole repository consistency, all archive metadata, and cryptographic file-content verification; may take a long time and transfer substantial remote data; no repair"
		}
		result.Scope += "; Borg warnings can indicate corruption or skipped checks; inspect its diagnostics."
	default:
		return Task{}, fmt.Errorf("unsupported task type")
	}
	if task.Type != "compact" && task.Type != "recovery_check" {
		result.Request.Access.Passphrase = repository.Passphrase
	}
	return result, nil
}
