// Package config loads optional configuration without executing Borg or opening
// repository credentials. Only commands needing configuration should call Load.
package config

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"

	"github.com/Besi97/cairn-backup/cli/internal/metrics"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
	"go.yaml.in/yaml/v4"
)

// Config contains a validated version 1 configuration and its selected location.
// Path and Directory deliberately retain the selected symlink's directory;
// canonical workflow-lock identity is a separate execution concern.
type Config struct {
	Version      int                   `json:"version"`
	Repositories map[string]Repository `json:"repositories"`
	Workflows    map[string]Workflow   `json:"workflows"`
	Metrics      *Metrics              `json:"metrics"`
	Path         string                `json:"-"`
	Directory    string                `json:"-"`
	display      *yaml.Node
}

type Metrics struct {
	Listen string `json:"listen"`
}

type Repository struct {
	Location       string        `json:"location"`
	Passphrase     *string       `json:"passphrase"`
	PassphraseFile string        `json:"passphrase_file"`
	IdentityFile   string        `json:"identity_file"`
	DockerRemote   *DockerRemote `json:"docker_remote"`
}

// DockerRemote paths are interpreted only on the selected Docker daemon host.
type DockerRemote struct {
	IdentityFile   string `json:"identity_file"`
	KnownHostsFile string `json:"known_hosts_file"`
	PassphraseFile string `json:"passphrase_file"`
	KeysDir        string `json:"keys_dir"`
	SecurityDir    string `json:"security_dir"`
	CacheDir       string `json:"cache_dir"`
	UID            int    `json:"uid"`
	GID            int    `json:"gid"`
}

type Workflow struct {
	Cron      string  `json:"cron"`
	Timezone  string  `json:"timezone"`
	Stages    []Stage `json:"stages"`
	OnFailure []Task  `json:"on_failure"`
	Finally   []Task  `json:"finally"`
}

type Stage struct {
	Tasks []Task `json:"tasks"`
}

// Task is a schema-validated discriminated union. Only fields belonging to Type
// can be populated. Sources, exclusions, and archive templates remain literal.
type Task struct {
	Container      string          `json:"container"`
	Type           string          `json:"type"`
	Program        string          `json:"program"`
	Shell          string          `json:"shell"`
	Command        string          `json:"command"`
	Args           []string        `json:"args"`
	TimeoutSeconds int             `json:"timeout_seconds"`
	Repository     string          `json:"repository"`
	Volume         string          `json:"volume"`
	StopContainers []string        `json:"stop_containers"`
	AutoStop       bool            `json:"auto_stop"`
	Image          string          `json:"image"`
	ArchivePrefix  string          `json:"archive_prefix"`
	ArchiveName    string          `json:"archive_name"`
	SourceRoot     string          `json:"source_root"`
	Sources        []string        `json:"sources"`
	Exclude        []string        `json:"exclude"`
	LockWait       *int            `json:"lock_wait"`
	VerifyData     bool            `json:"verify_data"`
	KeepWithin     string          `json:"keep_within"`
	KeepSecondly   int             `json:"keep_secondly"`
	KeepMinutely   int             `json:"keep_minutely"`
	KeepHourly     int             `json:"keep_hourly"`
	KeepDaily      int             `json:"keep_daily"`
	KeepWeekly     int             `json:"keep_weekly"`
	KeepMonthly    int             `json:"keep_monthly"`
	KeepYearly     int             `json:"keep_yearly"`
	Paths          []string        `json:"paths"`
	WholeArchive   bool            `json:"whole_archive"`
	Checks         []RecoveryCheck `json:"checks"`
	Sample         *RecoverySample `json:"sample"`
}

type RecoveryCheck struct {
	Kind   string `json:"kind"`
	Path   string `json:"path"`
	Type   string `json:"type"`
	Size   int64  `json:"size"`
	Bytes  string `json:"bytes"`
	Count  int64  `json:"count"`
	SHA256 string `json:"sha256"`
}

type RecoverySample struct {
	LiveRoot string `json:"live_root"`
	Limit    int    `json:"limit"`
}

// Options makes discovery independent of process-global state in tests.
// Explicit distinguishes an omitted path from --config "".
type Options struct {
	Path       string
	Explicit   bool
	Directory  string
	Home       string
	XDGHome    string
	SystemPath string
}

// Load selects exactly one file and validates it in full.
func Load(options Options) (*Config, error) {
	if !filepath.IsAbs(options.Directory) {
		return nil, fmt.Errorf("configuration invocation directory must be absolute")
	}
	path, data, err := discover(options)
	if err != nil {
		return nil, err
	}
	doc, value, err := decode(path, data)
	if err != nil {
		return nil, err
	}
	if err := validate(path, doc, value); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("%s: cannot represent configuration", path)
	}
	var result Config
	if err := json.Unmarshal(encoded, &result); err != nil {
		// Never surface encoding/json errors: they may include secret values.
		return nil, fmt.Errorf("%s: numeric value outside supported integer range", path)
	}
	if result.Metrics != nil {
		host, port, err := net.SplitHostPort(result.Metrics.Listen)
		n, portErr := strconv.Atoi(port)
		if err != nil || net.ParseIP(host) == nil || portErr != nil || n < 1 || n > 65535 {
			return nil, diagnostic(path, doc, []string{"metrics", "listen"}, "must be an explicit IP address and port")
		}
		names := make([]string, 0, len(result.Workflows))
		for name := range result.Workflows {
			names = append(names, name)
		}
		if _, err := metrics.New("validation", names); err != nil {
			return nil, diagnostic(path, doc, []string{"workflows"}, "metrics supports at most 256 workflow names of at most 256 UTF-8 bytes")
		}
	}
	result.Path, result.Directory = path, filepath.Dir(path)
	if err := result.resolve(options.Home, doc); err != nil {
		return nil, err
	}
	result.display = displaySnapshot(doc, value)
	return &result, nil
}

// Environment returns discovery settings for a CLI invocation. Home is resolved
// lazily in effect: its absence matters only when a selected path needs it.
func Environment() (Options, error) {
	dir, err := os.Getwd()
	if err != nil {
		return Options{}, fmt.Errorf("resolve configuration invocation directory: %w", err)
	}
	home, _ := os.UserHomeDir()
	return Options{Directory: dir, Home: home, XDGHome: os.Getenv("XDG_CONFIG_HOME")}, nil
}

// DefaultCommandTimeoutSeconds is the timeout for commands without an override.
const DefaultCommandTimeoutSeconds = 300

func defaultLockWait(task *Task) {
	if task.LockWait == nil {
		value := borg.DefaultLockWait
		task.LockWait = &value
	}
}
