package workflow

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Besi97/cairn-backup/cli/internal/config"
)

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
