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
 case "$6" in
 one) printf '%s' '[{"Name":"/writer","State":{"Status":"running"},"Mounts":[{"Type":"volume","Name":"shared","Destination":"/data","RW":true}]}]' ;;
 two) printf '%s' '[{"Name":"/reader","State":{"Status":"exited"},"Mounts":[{"Type":"volume","Name":"shared","Destination":"/data","RW":false}]}]' ;;
 esac ;;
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
