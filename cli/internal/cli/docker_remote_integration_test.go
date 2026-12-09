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

// The daemon-host files are provisioned independently of Cairn's configuration,
// but are also visible to the client on this single-runner fixture.
func TestRemoteDockerRealBackupRestore(t *testing.T) {
	base, repo, image := os.Getenv("CAIRN_REMOTE_FIXTURE"), os.Getenv("CAIRN_REMOTE_REPOSITORY"), os.Getenv("CAIRN_DOCKER_TEST_IMAGE")
	if base == "" || repo == "" || image == "" {
		if os.Getenv("CAIRN_REMOTE_REQUIRED") == "1" {
			t.Fatal("remote Docker fixture, repository and image are required")
		}
		t.Skip("remote Docker fixture not configured")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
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
	source, restored, app := "cairn-remote-source-"+suffix, "cairn-remote-restore-"+suffix, "cairn-remote-app-"+suffix
	docker("volume", "create", source)
	t.Cleanup(func() { exec.Command("docker", "volume", "rm", source).Run() })
	docker("volume", "create", restored)
	t.Cleanup(func() { exec.Command("docker", "volume", "rm", restored).Run() })
	docker("run", "--rm", "--mount", "type=volume,src="+source+",dst=/data", "alpine:3.22", "sh", "-c", "printf 'remote payload\\n' > /data/payload")
	docker("run", "-d", "--name", app, "--mount", "type=volume,src="+source+",dst=/data", "alpine:3.22", "sleep", "3600")
	t.Cleanup(func() { exec.Command("docker", "rm", "-f", app).Run() })
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "client-state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "client-config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "client-cache"))
	t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "")
	config := fmt.Sprintf(`version: 1
repositories:
  remote:
    location: %q
    docker_remote: {identity_file: %q, known_hosts_file: %q, passphrase_file: %q, keys_dir: %q, security_dir: %q, cache_dir: %q, uid: %d, gid: %d}
workflows:
  backup:
    stages:
      - tasks: [{type: docker_exec, container: %q, program: /bin/true}]
      - tasks: [{type: docker_volume_backup, repository: remote, volume: %q, image: %q, archive_name: test, auto_stop: true}]
`, repo, filepath.Join(base, "borg-client"), filepath.Join(base, "borg-known"), filepath.Join(base, "passphrase"),
		filepath.Join(base, "keys"), filepath.Join(base, "security"), filepath.Join(base, "cache"), os.Getuid(), os.Getgid(), app, source, image)
	path := filepath.Join(base, "config.yaml")
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	var out, diagnostics bytes.Buffer
	if code := Run(ctx, []string{"volume", "consumers", source}, &out, &diagnostics, "test"); code != 0 || !strings.Contains(out.String(), app) {
		t.Fatalf("discovery code=%d stdout=%s stderr=%s", code, &out, &diagnostics)
	}
	out.Reset()
	diagnostics.Reset()
	if code := Run(ctx, []string{"workflow", "run", "backup", "--config", path}, &out, &diagnostics, "test"); code != 0 {
		t.Fatalf("backup code=%d stdout=%s stderr=%s", code, &out, &diagnostics)
	}
	if state := strings.TrimSpace(docker("inspect", "--format", "{{.State.Running}}", app)); state != "true" {
		t.Fatalf("consumer not restarted: %s", state)
	}
	// Restore using a separate client in a fresh volume, over the same SSH Borg
	// endpoint. Root preserves the archived volume root's ownership.
	rsh := "ssh -i /fixture/borg-client -o IdentitiesOnly=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile=/fixture/borg-known"
	docker("run", "--rm", "--user", "0:0", "--env", "HOME=/tmp", "--env", "BORG_PASSPHRASE=integration-only passphrase", "--env", "BORG_RSH="+rsh,
		"--mount", "type=bind,src="+filepath.Join(base, "borg-client")+",dst=/fixture/borg-client,readonly",
		"--mount", "type=bind,src="+filepath.Join(base, "borg-known")+",dst=/fixture/borg-known,readonly",
		"--mount", "type=volume,src="+restored+",dst=/restore",
		"--workdir", "/restore", "--entrypoint", "borg", image, "extract", repo+"::test")
	if got := docker("run", "--rm", "--mount", "type=volume,src="+restored+",dst=/data,readonly", "alpine:3.22", "cat", "/data/payload"); got != "remote payload\n" {
		t.Fatalf("restored contents: %q", got)
	}
	if got := docker("run", "--rm", "--mount", "type=volume,src="+restored+",dst=/data,readonly", "alpine:3.22", "find", "/data", "-mindepth", "1"); got != "/data/payload\n" {
		t.Fatalf("restored paths: %q", got)
	}
	bad := strings.Replace(config, filepath.Join(base, "borg-known"), filepath.Join(base, "borg-wrong"), 1)
	bad = strings.Replace(bad, "archive_name: test", "archive_name: mismatch", 1)
	if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	diagnostics.Reset()
	if code := Run(ctx, []string{"workflow", "run", "backup", "--config", path}, &out, &diagnostics, "test"); code == 0 {
		t.Fatal("backup accepted the wrong Borg host key")
	}
	if !strings.Contains(strings.ToLower(diagnostics.String()), "host key") {
		t.Fatalf("mismatch failed for an unexpected reason: %s", &diagnostics)
	}
}
