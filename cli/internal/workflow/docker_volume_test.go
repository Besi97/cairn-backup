package workflow

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Besi97/cairn-backup/cli/internal/buildinfo"
	"github.com/Besi97/cairn-backup/cli/internal/config"
)

func TestHelperImage(t *testing.T) {
	digest := "example.com/cairn@sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		version, override, want string
		fail                    bool
	}{
		{"0.6.0", "", "ghcr.io/besi97/cairn-backup:v0.6.0", false},
		{"1.2.3-rc.1", "", "ghcr.io/besi97/cairn-backup:v1.2.3-rc.1", false},
		{"dev", digest, digest, false},
		{"0.6.0", "custom:tag", "custom:tag", false},
		{"dev", "", "", true},
		{"", "", "", true},
		{"v0.6.0", "", "", true},
		{"1.2.3+build", "", "", true},
		{strings.Repeat("1", 107) + ".0.0", "", "", true},
	} {
		got, err := helperImage(tc.override, tc.version)
		if got != tc.want || (err != nil) != tc.fail {
			t.Errorf("helperImage(%q, %q) = %q, %v", tc.override, tc.version, got, err)
		}
	}
}

func TestDockerVolumeImageSchemaAndPreparation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	old := buildinfo.Version
	t.Cleanup(func() { buildinfo.Version = old })
	template := `version: 1
repositories:
  local: {location: ./repo}
workflows:
  job:
    stages:
      - tasks:
          - {type: docker_volume_backup, repository: local, volume: data, archive_name: daily%s}
`
	for _, tc := range []struct {
		field, version, want    string
		loadError, prepareError bool
	}{
		{"", "0.6.0", "ghcr.io/besi97/cairn-backup:v0.6.0", false, false},
		{"", "dev", "", false, true},
		{", image: custom:test", "dev", "custom:test", false, false},
		{", image: ''", "0.6.0", "", true, false},
	} {
		if err := os.WriteFile(path, []byte(fmt.Sprintf(template, tc.field)), 0600); err != nil {
			t.Fatal(err)
		}
		selected, err := config.Load(config.Options{Path: path, Explicit: true, Directory: dir, Home: dir})
		if tc.loadError {
			if err == nil {
				t.Fatal("empty image accepted")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		buildinfo.Version = tc.version
		plan, err := Prepare(selected, "job", time.Now())
		if tc.prepareError {
			if err == nil || !strings.Contains(err.Error(), "set image") {
				t.Fatalf("missing actionable error: %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if got := plan.Stages[0][0].Docker.Image; got != tc.want {
			t.Fatalf("image = %q, want %q", got, tc.want)
		}
	}
}

func TestPrepareDockerVolumeBackup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	text := `version: 1
repositories:
  local: {location: ./repo, passphrase_file: ./pass}
workflows:
  job:
    stages:
      - tasks:
          - {type: docker_volume_backup, repository: local, volume: app-data, image: cairn:test, archive_name: daily, exclude: ['*.tmp']}
`
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	selected, err := config.Load(config.Options{Path: path, Explicit: true, Directory: dir, Home: dir})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := Prepare(selected, "job", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	task := plan.Stages[0][0]
	if task.Docker == nil || task.Docker.LocalRepository != filepath.Join(dir, "repo") ||
		task.Docker.Request.Access.PassphraseFile != filepath.Join(dir, "pass") ||
		!strings.Contains(strings.Join(task.Docker.Request.Args, " "), filepath.Join(dir, "repo")+"::daily") {
		t.Fatalf("unexpected helper request: %+v", task.Docker)
	}
}

func TestRejectConcurrentDockerTasks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	text := `version: 1
repositories:
  local: {location: ./repo}
workflows:
  job:
    stages:
      - tasks:
          - {type: docker_volume_backup, repository: local, volume: a, image: cairn:test, archive_name: one}
          - {type: docker_volume_backup, repository: local, volume: b, image: cairn:test, archive_name: two}
`
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := config.Load(config.Options{Path: path, Explicit: true, Directory: dir, Home: dir})
	if err == nil || !strings.Contains(err.Error(), "only one Docker volume backup") {
		t.Fatalf("concurrent helpers: %v", err)
	}
}
