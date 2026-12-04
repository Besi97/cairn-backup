package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDockerVolumeWorkflowDispatch(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	t.Setenv("DOCKER_HOST", "unix:///test.sock")
	t.Setenv("PATH", base+":"+os.Getenv("PATH"))
	script := `#!/bin/sh
case "$3" in
  volume|create|rm) exit 0 ;;
  start) cat >/dev/null; exit 0 ;;
  inspect) echo "exited 0"; exit 0 ;;
esac
exit 2
`
	if err := os.WriteFile(filepath.Join(base, "docker"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(base, "repo"), 0700); err != nil {
		t.Fatal(err)
	}
	config := `version: 1
repositories:
  local: {location: ./repo}
workflows:
  backup:
    stages:
      - tasks:
          - {type: docker_volume_backup, repository: local, volume: app-data, image: cairn:test, archive_name: test}
`
	path := filepath.Join(base, "config.yaml")
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := Run(t.Context(), []string{"workflow", "run", "backup", "--config", path}, &stdout, &stderr, "test"); code != 0 {
		t.Fatalf("workflow exit %d: %s %s", code, &stdout, &stderr)
	}
}

// Set CAIRN_DOCKER_TEST_IMAGE to a locally built image of this checkout.
// The daemon and test process must share the host filesystem and Unix socket.
func TestDockerVolumeBackupRestore(t *testing.T) {
	image := os.Getenv("CAIRN_DOCKER_TEST_IMAGE")
	if image == "" {
		t.Skip("set CAIRN_DOCKER_TEST_IMAGE for the local Docker/Borg integration test")
	}
	host := os.Getenv("DOCKER_HOST")
	if host != "" && !strings.HasPrefix(host, "unix:///") {
		t.Skip("integration test requires a local Unix-socket daemon")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	docker := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	source, restored := "cairn-193-source-"+suffix, "cairn-193-restore-"+suffix
	docker("volume", "create", source)
	t.Cleanup(func() { exec.Command("docker", "volume", "rm", source).Run() })
	docker("volume", "create", restored)
	t.Cleanup(func() { exec.Command("docker", "volume", "rm", restored).Run() })
	docker("run", "--rm", "--mount", "type=volume,src="+source+",dst=/data", "alpine:3.22", "sh", "-c", "printf 'volume contents\\n' > /data/payload")
	docker("run", "--rm", "--mount", "type=volume,src="+restored+",dst=/data", "alpine:3.22", "chmod", "777", "/data")
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	repo := filepath.Join(base, "repo")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "passphrase"), []byte("test secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	uid := fmt.Sprintf("%d:%d", os.Geteuid(), os.Getegid())
	mount := "type=bind,src=" + repo + ",dst=/repo"
	docker("run", "--rm", "--user", uid, "--env", "HOME=/tmp", "--env", "BORG_PASSPHRASE=test secret", "--mount", mount, "--entrypoint", "borg", image, "init", "--encryption=repokey", "/repo")
	config := fmt.Sprintf("version: 1\nrepositories:\n  local: {location: ./repo, passphrase_file: ./passphrase}\nworkflows:\n  backup:\n    stages:\n      - tasks:\n          - {type: docker_volume_backup, repository: local, volume: %q, image: %q, archive_name: test}\n", source, image)
	path := filepath.Join(base, "config.yaml")
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	missing := strings.Replace(config, source, "cairn-193-missing-"+suffix, 1)
	if err := os.WriteFile(path, []byte(missing), 0600); err != nil {
		t.Fatal(err)
	}
	if code := Run(ctx, []string{"workflow", "run", "backup", "--config", path}, &stdout, &stderr, "test"); code == 0 {
		t.Fatal("missing volume unexpectedly succeeded")
	}
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run(ctx, []string{"workflow", "run", "backup", "--config", path}, &stdout, &stderr, "test"); code != 0 {
		t.Fatalf("workflow exit %d: %s %s", code, &stdout, &stderr)
	}
	docker("run", "--rm", "--user", uid, "--env", "HOME=/tmp", "--env", "BORG_PASSPHRASE=test secret", "--mount", mount, "--mount", "type=volume,src="+restored+",dst=/restore", "--workdir", "/restore", "--entrypoint", "borg", image, "extract", "/repo::test")
	got := docker("run", "--rm", "--mount", "type=volume,src="+restored+",dst=/data,readonly", "alpine:3.22", "cat", "/data/payload")
	if got != "volume contents\n" {
		t.Fatalf("restored: %q", got)
	}
}
