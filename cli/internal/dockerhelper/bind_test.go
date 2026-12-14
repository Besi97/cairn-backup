package dockerhelper

import (
	"bytes"
	"context"
	"encoding/csv"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Besi97/cairn-backup/cli/internal/borg"
	"github.com/Besi97/cairn-backup/cli/internal/helperintent"
)

func TestBindValidationBeforeDocker(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "alias")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(dir, "docker-calls")
	t.Setenv("TEST_DOCKER_CALLS", calls)
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$TEST_DOCKER_CALLS\"\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("DOCKER_HOST", "unix:///test.sock")
	t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "1")
	store, err := helperintent.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, spec := range []Spec{
		{Volume: "data", BindSource: dir},
		{},
		{BindSource: filepath.Join(dir, "missing")},
		{BindSource: "relative"},
		{BindSource: link},
		{BindSource: file},
		{BindSource: dir + "\ninvalid"},
		{BindSource: dir + "\x00invalid"},
		{BindSource: dir + ",invalid"},
	} {
		spec.IntentStore, spec.Image = store, "image"
		spec.ConfigID, spec.Workflow = strings.Repeat("a", 64), "backup"
		spec.Request = Request{Args: []string{"create"}, Dir: "/cairn-volume"}
		var out bytes.Buffer
		result, err, cleanup := RunWithCleanup(context.Background(), spec, &out)
		if result.Outcome != borg.Failure || err == nil || cleanup != nil || out.Len() != 0 {
			t.Fatalf("invalid source: %+v %v %v %s", result, err, cleanup, &out)
		}
		stops := NewStops(store, spec.ConfigID, spec.Workflow)
		if err := stops.Stop(context.Background(), StopSpec{Volume: spec.Volume, BindSource: spec.BindSource}, &out); err == nil {
			t.Fatal("docker_stop accepted invalid source")
		}
		if _, err := os.Stat(calls); !os.IsNotExist(err) {
			t.Fatalf("Docker contacted before source validation: %v", err)
		}
	}
}

func TestBindMountArgument(t *testing.T) {
	for _, mount := range []Mount{
		{Source: `/srv/quo"ted`, Destination: `/cairn-volume`, ReadOnly: true},
		{Source: `/srv/repo`, Destination: `/srv/re"po`},
		{Source: `/srv/keys"`, Destination: `/state/keys`, ReadOnly: true},
		{Source: `/srv/source"`, Destination: `/cairn-volume`, ReadOnly: true, RecursiveReadOnly: true},
	} {
		arg, err := mount.Argument()
		if err != nil {
			t.Fatal(err)
		}
		fields, err := csv.NewReader(strings.NewReader(arg)).Read()
		if err != nil || len(fields) < 3 || fields[1] != "src="+mount.Source || fields[2] != "dst="+mount.Destination {
			t.Fatalf("mount CSV did not round trip: %q %v %v", arg, fields, err)
		}
		if strings.Contains(arg, "bind-recursive=readonly") != mount.RecursiveReadOnly ||
			strings.Contains(arg, "bind-propagation=rprivate") != mount.RecursiveReadOnly {
			t.Fatalf("wrong recursive read-only mount flags: %s", arg)
		}
	}
	for _, mount := range []Mount{
		{Source: "relative", Destination: "/data"},
		{Source: "/data", Destination: "relative"},
		{Source: "/a\x00b", Destination: "/data"},
		{Source: "/a\nb", Destination: "/data"},
		{Source: "/a", Destination: "/b\rc"},
		{Source: "/a,b", Destination: "/data"},
		{Source: "/a", Destination: "/data", RecursiveReadOnly: true},
	} {
		if _, err := mount.Argument(); err == nil {
			t.Fatalf("invalid mount accepted: %+v", mount)
		}
	}
}
