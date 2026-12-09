package configschema

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Besi97/cairn-backup/cli/internal/config"
)

func TestDockerVolumeAutoStopSchemaAndRuntime(t *testing.T) {
	schema := loadSchema(t)
	for _, tc := range []struct {
		name, task string
		valid      bool
		autoStop   bool
	}{
		{"omitted defaults off", `{type: docker_volume_backup, repository: local, volume: data, archive_name: daily}`, true, false},
		{"enabled", `{type: docker_volume_backup, repository: local, volume: data, archive_name: daily, auto_stop: true}`, true, true},
		{"explicitly disabled", `{type: docker_volume_backup, repository: local, volume: data, archive_name: daily, auto_stop: false}`, true, false},
		{"omitted with empty list", `{type: docker_volume_backup, repository: local, volume: data, archive_name: daily, stop_containers: []}`, true, false},
		{"omitted with list", `{type: docker_volume_backup, repository: local, volume: data, archive_name: daily, stop_containers: [app, worker]}`, true, false},
		{"false with empty list", `{type: docker_volume_backup, repository: local, volume: data, archive_name: daily, auto_stop: false, stop_containers: []}`, true, false},
		{"false with list", `{type: docker_volume_backup, repository: local, volume: data, archive_name: daily, auto_stop: false, stop_containers: [app]}`, true, false},
		{"true with empty list", `{type: docker_volume_backup, repository: local, volume: data, archive_name: daily, auto_stop: true, stop_containers: []}`, false, false},
		{"true with list", `{type: docker_volume_backup, repository: local, volume: data, archive_name: daily, auto_stop: true, stop_containers: [app]}`, false, false},
		{"true with null list", `{type: docker_volume_backup, repository: local, volume: data, archive_name: daily, auto_stop: true, stop_containers: null}`, false, false},
		{"false with null list", `{type: docker_volume_backup, repository: local, volume: data, archive_name: daily, auto_stop: false, stop_containers: null}`, false, false},
		{"false with invalid list", `{type: docker_volume_backup, repository: local, volume: data, archive_name: daily, auto_stop: false, stop_containers: [app, app]}`, false, false},
		{"string", `{type: docker_volume_backup, repository: local, volume: data, archive_name: daily, auto_stop: "true"}`, false, false},
		{"number", `{type: docker_volume_backup, repository: local, volume: data, archive_name: daily, auto_stop: 1}`, false, false},
		{"null", `{type: docker_volume_backup, repository: local, volume: data, archive_name: daily, auto_stop: null}`, false, false},
		{"array", `{type: docker_volume_backup, repository: local, volume: data, archive_name: daily, auto_stop: []}`, false, false},
		{"object", `{type: docker_volume_backup, repository: local, volume: data, archive_name: daily, auto_stop: {}}`, false, false},
		{"other valid fields", `{type: docker_volume_backup, repository: local, volume: app-data, image: "cairn:test", archive_prefix: daily, exclude: ["*.tmp"], lock_wait: 0, auto_stop: true}`, true, true},
		{"other fields with explicit list", `{type: docker_volume_backup, repository: local, volume: app-data, image: "cairn:test", archive_name: daily, exclude: [], lock_wait: 60, auto_stop: false, stop_containers: [app]}`, true, false},
		{"both archive selectors", `{type: docker_volume_backup, repository: local, volume: data, archive_name: daily, archive_prefix: daily, auto_stop: true}`, false, false},
		{"invalid unrelated field", `{type: docker_volume_backup, repository: local, volume: data, archive_name: daily, exclude: "*.tmp", auto_stop: true}`, false, false},
		{"wrong task type", `{type: compact, repository: local, auto_stop: true}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := taskDocument(t, tc.task)
			schemaErr := schema.Validate(doc)
			if (schemaErr == nil) != tc.valid {
				t.Fatalf("published schema error = %v, want valid %v", schemaErr, tc.valid)
			}

			// The same JSON-compatible document exercises the embedded runtime
			// schema and loader; these fixtures avoid runtime-only semantics.
			data, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			path := filepath.Join(dir, "config.json")
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			selected, runtimeErr := config.Load(config.Options{Path: path, Explicit: true, Directory: dir, Home: dir})
			if (runtimeErr == nil) != tc.valid {
				t.Fatalf("runtime error = %v, want valid %v (schema error: %v)", runtimeErr, tc.valid, schemaErr)
			}
			if tc.valid {
				got := selected.Workflows["manual"].Stages[0].Tasks[0].AutoStop
				if got != tc.autoStop {
					t.Fatalf("runtime auto_stop = %v, want %v", got, tc.autoStop)
				}
			}
		})
	}
}
