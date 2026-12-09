package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVolumeConsumersCommand(t *testing.T) {
	dir := t.TempDir()
	script := `#!/bin/sh
case "$3" in
volume) exit 0 ;;
ps) printf 'one\ntwo\n' ;;
inspect)
 [ "$6" = one ] && [ "$7" = two ] || exit 1
 printf '%s' '[{"Name":"/writer","State":{"Status":"running"},"Mounts":[{"Type":"volume","Name":"shared","Destination":"/data","RW":true}]},{"Name":"/reader","State":{"Status":"exited"},"Mounts":[{"Type":"volume","Name":"shared","Destination":"/data","RW":false}]}]' ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("DOCKER_HOST", "unix:///test.sock")
	var out, diagnostic bytes.Buffer
	code := Run(context.Background(), []string{"volume", "consumers", "shared"}, &out, &diagnostic, "test")
	if code != 0 || !strings.Contains(out.String(), "reader\texited\tread-only\t/data") || !strings.Contains(out.String(), "writer\trunning\tread-write\t/data") {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, out.String(), diagnostic.String())
	}
}

func TestBindConsumersCommand(t *testing.T) {
	dir := t.TempDir()
	script := `#!/bin/sh
case "$3" in
ps) printf 'one\n' ;;
inspect) printf '%s' "[{\"Name\":\"/reader\",\"State\":{\"Status\":\"running\"},\"Mounts\":[{\"Type\":\"bind\",\"Source\":\"$TEST_SOURCE\",\"Destination\":\"/data\",\"RW\":false}]}]" ;;
*) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("DOCKER_HOST", "unix:///test.sock")
	t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "1")
	t.Setenv("TEST_SOURCE", dir)
	var out, diagnostic bytes.Buffer
	code := Run(context.Background(), []string{"volume", "consumers", "--bind-source", dir}, &out, &diagnostic, "test")
	if code != 0 || !strings.Contains(out.String(), "reader\trunning\tread-only\t/data") {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, &out, &diagnostic)
	}
	for _, args := range [][]string{
		{"shared", "--bind-source", dir}, {"--bind-source", ""}, {"--bind-source", "relative"}, {dir}, {},
	} {
		out.Reset()
		diagnostic.Reset()
		if code := Run(context.Background(), append([]string{"volume", "consumers"}, args...), &out, &diagnostic, "test"); code == 0 {
			t.Fatalf("invalid selectors accepted: %v", args)
		}
	}
}

func TestVolumeConsumersDockerError(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\nprintf 'permission denied secret-token\\033[31m\\n' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("DOCKER_HOST", "unix:///test.sock")
	var out, diagnostic bytes.Buffer
	code := Run(context.Background(), []string{"volume", "consumers", "shared"}, &out, &diagnostic, "test")
	if code != exitFailure || !strings.Contains(diagnostic.String(), "inspect Docker volume: failed; check Docker access") || strings.Contains(diagnostic.String(), "secret-token") || strings.Contains(diagnostic.String(), "\x1b") {
		t.Fatalf("code=%d stderr=%q", code, diagnostic.String())
	}
}
