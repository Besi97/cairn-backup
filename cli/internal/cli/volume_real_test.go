package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestDockerVolumeConsumers(t *testing.T) {
	if os.Getenv("CAIRN_DOCKER_TEST_REQUIRED") != "1" {
		t.Skip("set CAIRN_DOCKER_TEST_REQUIRED=1 for local Docker integration")
	}
	if host := os.Getenv("DOCKER_HOST"); host != "" && !strings.HasPrefix(host, "unix:///") {
		t.Fatal("integration test requires a local Unix-socket daemon")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	docker := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	vol, writer, reader := "cairn-195-volume-"+suffix, "cairn-195-writer-"+suffix, "cairn-195-reader-"+suffix
	docker("volume", "create", vol)
	t.Cleanup(func() { exec.Command("docker", "volume", "rm", vol).Run() })
	t.Cleanup(func() { exec.Command("docker", "rm", "-f", writer, reader).Run() })
	docker("run", "-d", "--name", writer, "--mount", "type=volume,src="+vol+",dst=/write", "alpine:3.22", "sleep", "300")
	docker("run", "-d", "--name", reader, "--mount", "type=volume,src="+vol+",dst=/read,readonly", "alpine:3.22", "true")
	docker("wait", reader)
	var out, diagnostic bytes.Buffer
	if code := Run(ctx, []string{"volume", "consumers", vol}, &out, &diagnostic, "test"); code != 0 {
		t.Fatalf("exit %d: %s", code, &diagnostic)
	}
	for _, row := range []string{writer + "\trunning\tread-write\t/write", reader + "\texited\tread-only\t/read"} {
		if !strings.Contains(out.String(), row+"\n") {
			t.Fatalf("missing %q in %q", row, out.String())
		}
	}
	if strings.Count(out.String(), "\n") != 2 {
		t.Fatalf("unexpected consumers: %q", out.String())
	}
}
