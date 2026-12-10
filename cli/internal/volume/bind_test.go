package volume

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestPathOverlap(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"/data", "/data", true},
		{"/data/", "/data/child", true},
		{"/data/child", "/data", true},
		{"/", "/data", true},
		{"/data", "/database", false},
		{"/data/a", "/data/b", false},
		{"/data/a/..", "/data/b", true},
		{"data", "/data", false},
	} {
		if got := Overlap(tc.a, tc.b); got != tc.want {
			t.Errorf("Overlap(%q, %q) = %t, want %t", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestBindDirectory(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "data")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	file, link := filepath.Join(dir, "file"), filepath.Join(base, "alias")
	if err := os.WriteFile(file, []byte("payload"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	// Internal links are ordinary Borg content, not path components.
	if err := os.Symlink(file, filepath.Join(dir, "internal")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path string
		ok   bool
	}{
		{dir, true}, {dir + "/", true}, {"/", true},
		{file, false}, {link, false}, {link + "/../data", false},
		{filepath.Join(base, "missing"), false}, {"relative", false},
		{dir + ",bad", false}, {dir + "\n", false},
	} {
		if err := BindDirectory(tc.path); (err == nil) != tc.ok {
			t.Errorf("BindDirectory(%q) = %v, want valid %t", tc.path, err, tc.ok)
		}
	}
	if _, err := os.Stat(filepath.Join(base, "missing")); !os.IsNotExist(err) {
		t.Fatal("validation created a missing source")
	}
}

func TestDiscoverBindOverlap(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix:///test.sock")
	t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "1")
	base := t.TempDir()
	source := filepath.Join(base, "data")
	child := filepath.Join(source, "child")
	if err := os.MkdirAll(child, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(source, "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(source, alias); err != nil {
		t.Fatal(err)
	}
	unrelatedDir, unrelatedAlias := filepath.Join(base, "other"), filepath.Join(base, "other-alias")
	if err := os.Mkdir(unrelatedDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(unrelatedDir, unrelatedAlias); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path string
		mode bool
		want bool
		fail bool
	}{
		{source, true, true, false},
		{base, false, true, false},
		{child, false, true, false},
		{file, true, true, false},
		{source + "-unrelated/missing", true, false, false},
		{unrelatedAlias, true, false, false},
		{alias, true, false, true},
		{filepath.Join(alias, "child"), true, false, true},
		{filepath.Join(source, "missing"), true, false, true},
	} {
		t.Run(tc.path, func(t *testing.T) {
			calls := 0
			rows, err := discover(context.Background(), source, func(_ context.Context, cmd *exec.Cmd) error {
				calls++
				switch cmd.Args[3] {
				case "ps":
					if len(cmd.Args) != 6 {
						t.Fatalf("bind discovery must not filter exact source: %v", cmd.Args)
					}
					fmt.Fprintln(cmd.Stdout, "one")
				case "inspect":
					data := []any{map[string]any{
						"Id": "one", "Name": "/app", "State": map[string]any{"Status": "running"},
						"Mounts": []any{map[string]any{"Type": "bind", "Source": tc.path, "Destination": "/data", "RW": tc.mode}},
					}}
					return json.NewEncoder(cmd.Stdout).Encode(data)
				default:
					t.Fatalf("unexpected Docker command: %v", cmd.Args)
				}
				return nil
			})
			if (err != nil) != tc.fail || (len(rows) == 1) != tc.want || calls != 2 {
				t.Fatalf("rows=%+v error=%v calls=%d", rows, err, calls)
			}
			if tc.want && (rows[0].Mode == "read-write") != tc.mode {
				t.Fatalf("mount mode lost: %+v", rows)
			}
		})
	}
}

func TestBindDiscoveryTrustGuard(t *testing.T) {
	t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "")
	if _, err := Discover(context.Background(), t.TempDir()); err == nil {
		t.Fatal("bind discovery accepted unverified host paths")
	}
}
