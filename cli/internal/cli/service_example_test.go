package cli

import (
	"archive/tar"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestServicePreparationExample(t *testing.T) {
	for _, tc := range []struct {
		name, state, source, borgExit, calls string
		code                                 int
		backup                               bool
	}{
		{"success", "active", "data", "0", "is-active\nstop\nstart\n", 0, true},
		{"backup failure", "active", "data", "2", "is-active\nstop\nstart\n", 2, true},
		{"copy failure", "active", "missing", "0", "is-active\nstop\nstart\n", 2, false},
		{"inactive", "inactive", "data", "0", "is-active\n", 2, false},
		{"stop failure", "stop-fails", "data", "0", "is-active\nstop\n", 2, false},
		{"restart failure", "start-fails", "data", "0", "is-active\nstop\nstart\n", 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeBorgEnvironment(t)
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			if err := os.Mkdir(bin, 0700); err != nil {
				t.Fatal(err)
			}
			systemctl := `#!/bin/sh
printf '%s\n' "$1" >> "$SERVICE_CALLS"
case "$1:$SERVICE_STATE" in
  is-active:inactive|stop:stop-fails|start:start-fails) exit 1 ;;
esac
`
			if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(systemctl), 0700); err != nil {
				t.Fatal(err)
			}
			borg := `#!/bin/sh
if [ "$1" = create ] && ! grep -qx start "$SERVICE_CALLS"; then
  echo "backup started before service restart" >&2
  exit 99
fi
exec "$REAL_FAKE_BORG" "$@"
`
			if err := os.WriteFile(filepath.Join(bin, "borg"), []byte(borg), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("REAL_FAKE_BORG", fakeBorg)
			t.Setenv("PATH", bin+":"+filepath.Dir(fakeBorg)+":/usr/bin:/bin")
			calls := filepath.Join(dir, "service-calls")
			borgCalls := filepath.Join(dir, "borg-calls")
			t.Setenv("SERVICE_CALLS", calls)
			t.Setenv("SERVICE_STATE", tc.state)
			t.Setenv("FAKE_CALLS", borgCalls)
			t.Setenv("FAKE_EXIT", tc.borgExit)
			for _, name := range []string{"data", "staging"} {
				if err := os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(dir, "data", "record"), []byte("backup data"), 0600); err != nil {
				t.Fatal(err)
			}
			examples, err := filepath.Abs("../../../docs/examples")
			if err != nil {
				t.Fatal(err)
			}
			config, err := os.ReadFile(filepath.Join(examples, "service-preparation.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			text := strings.NewReplacer(
				"/usr/local/libexec/cairn/prepare-service.sh", filepath.Join(examples, "prepare-service.sh"),
				"/srv/example/data", filepath.Join(dir, tc.source),
				"/srv/cairn/staging", filepath.Join(dir, "staging"),
				"/srv/borg/repository", filepath.Join(dir, "repo"),
			).Replace(string(config))
			path := writeWorkflowConfig(t, text)
			cmd := exec.Command(cairnBinary, "workflow", "run", "service-data", "--config", path)
			out, err := cmd.CombinedOutput()
			code := 0
			if err != nil {
				if exit, ok := err.(*exec.ExitError); ok {
					code = exit.ExitCode()
				} else {
					t.Fatal(err)
				}
			}
			if code != tc.code {
				t.Fatalf("code=%d output=%s", code, out)
			}
			got, err := os.ReadFile(calls)
			if err != nil || string(got) != tc.calls {
				t.Fatalf("service calls=%q err=%v", got, err)
			}
			_, err = os.Stat(borgCalls)
			if (err == nil) != tc.backup {
				t.Fatalf("backup calls present=%v, err=%v output=%s", err == nil, err, out)
			}
			if tc.backup {
				data, err := os.ReadFile(filepath.Join(dir, "staging", "service-data.tar"))
				if err != nil {
					t.Fatal(err)
				}
				r := tar.NewReader(bytes.NewReader(data))
				found := false
				for {
					h, err := r.Next()
					if err != nil {
						break
					}
					if h.Name == "./record" {
						found = true
					}
				}
				if !found {
					t.Fatal("staged archive does not contain record")
				}
			}
		})
	}
}
