package dockerhelper

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
	"github.com/Besi97/cairn-backup/cli/internal/helperintent"
)

func supportedDockerVersion() dockerVersion {
	var v dockerVersion
	v.Client.Version, v.Client.APIVersion = "26.1.5", "1.45"
	v.Server.Version, v.Server.APIVersion = "29.10.1", "1.57"
	v.Server.OS, v.Server.KernelVersion = "linux", "6.12.118+deb13-amd64"
	return v
}

func TestRecursiveRequirements(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*dockerVersion)
		want bool
	}{
		{"supported", func(v *dockerVersion) {}, true},
		{"minimum", func(v *dockerVersion) {
			v.Client.Version, v.Client.APIVersion = "25.0.0", "1.44"
			v.Server.Version, v.Server.APIVersion = "25.0.0", "1.44"
			v.Server.KernelVersion = "5.12.0"
		}, true},
		{"old CLI", func(v *dockerVersion) { v.Client.Version = "24.0.9" }, false},
		{"old engine", func(v *dockerVersion) { v.Server.Version = "24.0.9" }, false},
		{"old client API override", func(v *dockerVersion) { v.Client.APIVersion = "1.43" }, false},
		{"old server API", func(v *dockerVersion) { v.Server.APIVersion = "1.43" }, false},
		{"old daemon kernel", func(v *dockerVersion) { v.Server.KernelVersion = "5.11.99" }, false},
		{"unknown daemon kernel", func(v *dockerVersion) { v.Server.KernelVersion = "" }, false},
		{"non Linux daemon", func(v *dockerVersion) { v.Server.OS = "windows" }, false},
		{"unknown engine", func(v *dockerVersion) { v.Server.Version = "unknown" }, false},
		{"unknown client API", func(v *dockerVersion) { v.Client.APIVersion = "" }, false},
		{"unparseable daemon kernel", func(v *dockerVersion) { v.Server.KernelVersion = "unknown" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := supportedDockerVersion()
			tc.edit(&v)
			if v.recursiveReadOnly() != tc.want {
				t.Fatalf("requirements accepted=%t, want %t", v.recursiveReadOnly(), tc.want)
			}
			if tc.want {
				return
			}
			dir := t.TempDir()
			data, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("TEST_VERSION", string(data))
			t.Setenv("TEST_CALLS", filepath.Join(dir, "calls"))
			t.Setenv("PATH", dir)
			t.Setenv("DOCKER_HOST", "unix:///selected-daemon.sock")
			t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "1")
			script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$TEST_CALLS\"\n[ \"$1\" = --host ] && [ \"$2\" = unix:///selected-daemon.sock ] && [ \"$3\" = version ] || exit 1\nprintf '%s' \"$TEST_VERSION\"\n"
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			store, err := helperintent.Open(filepath.Join(dir, "state"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			for _, auto := range []bool{false, true} {
				spec := Spec{BindSource: dir, Image: "image", IntentStore: store, AutoStop: auto}
				if !auto {
					spec.StopContainers = []string{"app"}
				}
				var diagnostics bytes.Buffer
				result, err, cleanup := RunWithCleanup(context.Background(), spec, &diagnostics)
				if result.Outcome != borg.Failure || err == nil || !strings.Contains(err.Error(), recursiveRequirements) || cleanup != nil {
					t.Fatalf("unsupported bind run: %+v %v %v", result, err, cleanup)
				}
			}
			calls, err := os.ReadFile(filepath.Join(dir, "calls"))
			if err != nil || strings.Count(string(calls), "\n") != 2 || strings.Contains(string(calls), "stop") || strings.Contains(string(calls), "inspect") {
				t.Fatalf("unsupported preflight contacted Docker beyond version: %s %v", calls, err)
			}
		})
	}
}

func TestRecursivePreflight(t *testing.T) {
	data, err := json.Marshal(supportedDockerVersion())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, output, exit string
		wantError          bool
	}{
		{"supported selected daemon", string(data), "0", false},
		{"malformed response", "{", "0", true},
		{"missing server", `{"Client":{"Version":"26.1.5","ApiVersion":"1.45"}}`, "0", true},
		{"daemon unavailable", "", "1", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", dir)
			t.Setenv("DOCKER_HOST", "unix:///selected-daemon.sock")
			t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "1")
			t.Setenv("TEST_VERSION", tc.output)
			t.Setenv("TEST_EXIT", tc.exit)
			// A successful response must come from the explicitly selected
			// daemon, regardless of this process's own kernel or Docker context.
			script := "#!/bin/sh\n[ \"$1\" = --host ] && [ \"$2\" = unix:///selected-daemon.sock ] && [ \"$3\" = version ] || exit 1\nprintf '%s' \"$TEST_VERSION\"\nexit \"$TEST_EXIT\"\n"
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			if err := checkRecursiveReadOnly(context.Background()); (err != nil) != tc.wantError {
				t.Fatalf("preflight = %v, want error %t", err, tc.wantError)
			}
		})
	}
}
