package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// docker cp stages the prepared file through the client, so the test also
// works when the Docker daemon cannot see the test runner's filesystem.
func TestRealBorgDockerPreparation(t *testing.T) {
	if os.Getenv("CAIRN_TEST_DOCKER") != "1" {
		t.Skip("set CAIRN_TEST_DOCKER=1 to exercise Docker preparation")
	}
	binary := realBorgEnvironment(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	start := exec.CommandContext(ctx, "docker", "run", "-d", "--rm", "alpine:3.22", "sleep", "180")
	idBytes, err := start.Output()
	if err != nil {
		t.Fatalf("start container: %v", err)
	}
	id := strings.TrimSpace(string(idBytes))
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", id).Run() })
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	borgOutput(t, ctx, binary, "", "init", "--encryption=none", repo)
	const contents = "prepared data: spaces and $(literal)\n"
	config := fmt.Sprintf(`version: 1
repositories:
  local: {location: %q}
workflows:
  prepare:
    stages:
      - tasks:
          - {type: docker_exec, container: %q, program: /bin/sh, args: ["-c", "printf '%%s' \"$1\" > /tmp/payload", "sh", %q]}
      - tasks:
          - {type: command, program: docker, args: [cp, %q, %q]}
      - tasks:
          - {type: backup, repository: local, archive_name: prepared, source_root: %q, sources: [payload]}
`, repo, id, contents, id+":/tmp/payload", filepath.Join(dir, "payload"), dir)
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := Run(ctx, []string{"workflow", "run", "prepare", "--config", path}, &stdout, &stderr, "test"); code != 0 {
		t.Fatalf("code=%d stdout=%s stderr=%s", code, &stdout, &stderr)
	}
	// Extract directly from the archive, after removing the staged original.
	if err := os.Remove(filepath.Join(dir, "payload")); err != nil {
		t.Fatal(err)
	}
	restored := borgOutput(t, ctx, binary, "", "extract", "--stdout", repo+"::prepared", "payload")
	if string(restored) != contents {
		t.Fatalf("restored %q, want %q", restored, contents)
	}
	for _, tc := range []struct {
		name, command string
	}{
		{"failure", `program: /bin/false`},
		{"timeout", `program: /bin/sleep, args: ["10"], timeout_seconds: 1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := fmt.Sprintf(`version: 1
repositories:
  local: {location: %q}
workflows:
  prepare:
    stages:
      - tasks: [{type: docker_exec, container: %q, %s}]
      - tasks: [{type: backup, repository: local, archive_name: %q, source_root: %q, sources: [config.yaml]}]
`, repo, id, tc.command, tc.name, dir)
			if err := os.WriteFile(path, []byte(text), 0600); err != nil {
				t.Fatal(err)
			}
			var out, diagnostics bytes.Buffer
			if code := Run(ctx, []string{"workflow", "run", "prepare", "--config", path}, &out, &diagnostics, "test"); code != 2 {
				t.Fatalf("code=%d stdout=%s stderr=%s", code, &out, &diagnostics)
			}
			if tc.name == "timeout" && !strings.Contains(diagnostics.String(), "may still be running") {
				t.Fatalf("missing timeout warning: %s", &diagnostics)
			}
			assertArchiveNames(t, repositoryArchives(t, ctx, binary, repo, ""), "prepared")
		})
	}
}
