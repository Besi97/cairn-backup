// Package configschema tests the published configuration contract independently
// and checks selected cases against the runtime loader, without Borg access.
package configschema

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Besi97/cairn-backup/cli/internal/config"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

func TestBackupRepositorySelectors(t *testing.T) {
	schema := loadSchema(t)
	const backup = "type: backup, archive_prefix: docs, sources: [.]"
	for _, tc := range []struct {
		name, fields string
		want         []string
		diagnostic   string
		runtimeOnly  bool
	}{
		{name: "legacy", fields: backup + ", repository: local", want: []string{"local"}},
		{name: "one destination", fields: backup + ", repositories: [local]", want: []string{"local"}},
		{name: "preserve order", fields: backup + ", repositories: [offsite, local]", want: []string{"offsite", "local"}},
		{name: "both", fields: backup + ", repository: local, repositories: [local]", diagnostic: "exactly one repository or repositories"},
		{name: "neither", fields: backup, diagnostic: "exactly one repository or repositories"},
		{name: "empty", fields: backup + ", repositories: []", diagnostic: "at least one item"},
		{name: "duplicate", fields: backup + ", repositories: [local, offsite, local]", diagnostic: "duplicate items"},
		{name: "null", fields: backup + ", repositories: null", diagnostic: "incorrect value type"},
		{name: "scalar", fields: backup + ", repositories: local", diagnostic: "incorrect value type"},
		{name: "empty item", fields: backup + `, repositories: [""]`, diagnostic: "must not be empty"},
		{name: "unknown", fields: backup + ", repositories: [local, not-defined]", diagnostic: "/repositories/1: references an undefined repository", runtimeOnly: true},
		{name: "check", fields: "type: check, repository: local, repositories: [local]", diagnostic: "operation-inappropriate"},
		{name: "prune", fields: "type: prune, repository: local, repositories: [local], archive_prefix: docs, keep_daily: 2", diagnostic: "operation-inappropriate"},
		{name: "compact", fields: "type: compact, repository: local, repositories: [local]", diagnostic: "operation-inappropriate"},
		{name: "docker", fields: "type: docker_volume_backup, repository: local, repositories: [local], volume: data, archive_name: docs", diagnostic: "operation-inappropriate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := taskDocument(t, "{"+tc.fields+"}")
			doc["repositories"].(map[string]any)["offsite"] = map[string]any{"location": "./other"}
			if err := schema.Validate(doc); (err == nil) != (tc.diagnostic == "" || tc.runtimeOnly) {
				t.Fatalf("schema validation = %v", err)
			}
			data, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			path := filepath.Join(dir, "config.json")
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			selected, err := config.Load(config.Options{Path: path, Explicit: true, Directory: dir, Home: dir})
			if tc.diagnostic != "" {
				if err == nil || !strings.Contains(err.Error(), tc.diagnostic) || strings.Contains(err.Error(), "not-defined") {
					t.Fatalf("runtime validation = %v, want %q", err, tc.diagnostic)
				}
			} else if err != nil {
				t.Fatal(err)
			} else if task := selected.Workflows["manual"].Stages[0].Tasks[0]; !slices.Equal(task.RepositoryNames(), tc.want) {
				t.Fatalf("repositories = %v, want %v", task.RepositoryNames(), tc.want)
			}
		})
	}
}

func TestExample(t *testing.T) {
	schema := loadSchema(t)
	data, err := os.ReadFile("../../examples/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(yamlValue(t, string(data))); err != nil {
		t.Fatal(err)
	}
}

func TestValidTasks(t *testing.T) {
	schema := loadSchema(t)
	for _, task := range []string{
		`{type: backup, repository: local, archive_prefix: documents, sources: [.]}`,
		`{type: backup, repository: local, archive_name: "{hostname}-before-upgrade", sources: [., /srv, ../other, "-source"]}`,
		`{type: backup, repository: local, archive_prefix: documents, source_root: "~/Documents", sources: [.], exclude: ["*.tmp", "re:cache", ""], lock_wait: 0}`,
		`{type: backup, repository: local, archive_prefix: documents, sources: [.], exclude: []}`,
		`{type: prune, repository: local, archive_prefix: documents, keep_daily: 7}`,
		`{type: prune, repository: local, archive_prefix: "{hostname}-*", keep_within: 2d, keep_daily: 0, keep_weekly: 4, lock_wait: 60}`,
		`{type: compact, repository: local}`,
		`{type: compact, repository: local, lock_wait: 0}`,
		`{type: check, repository: local}`,
		`{type: check, repository: local, verify_data: false}`,
		`{type: check, repository: local, verify_data: true, lock_wait: 0}`,
		`{type: recovery_check, repository: local, archive_name: a, whole_archive: true, checks: [{kind: file_size, path: x, size: 0}]}`,
		`{type: recovery_check, repository: local, archive_prefix: a, paths: [x], sample: {live_root: ., limit: 10000}}`,
		`{type: command, program: /bin/true}`,
		`{type: docker_exec, container: db, program: /bin/true}`,
		`{type: shell, shell: /bin/sh, command: "true"}`,
	} {
		t.Run(task, func(t *testing.T) {
			if err := schema.Validate(taskDocument(t, task)); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, rule := range []string{"secondly", "minutely", "hourly", "daily", "weekly", "monthly", "yearly"} {
		for _, count := range []int{-1, 1, 7} {
			task := fmt.Sprintf("{type: prune, repository: local, archive_prefix: documents, keep_%s: %d}", rule, count)
			t.Run(task, func(t *testing.T) {
				if err := schema.Validate(taskDocument(t, task)); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
	for _, interval := range []string{"1H", "7d", "4w", "12m", "2y", "+01d", "0002d", "999999999999999999999999999y"} {
		task := fmt.Sprintf("{type: prune, repository: local, archive_prefix: documents, keep_within: %q}", interval)
		t.Run(task, func(t *testing.T) {
			if err := schema.Validate(taskDocument(t, task)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestInvalidTasks(t *testing.T) {
	schema := loadSchema(t)
	for _, task := range []string{
		`null`,
		`[]`,
		`{}`,
		`{repository: local}`,
		`{type: unknown, repository: local}`,
		`{type: recovery_check, repository: local, archive_name: a, whole_archive: true}`,
		`{type: recovery_check, repository: local, archive_name: a, archive_prefix: b, whole_archive: true, sample: {live_root: ., limit: 1}}`,
		`{type: recovery_check, repository: local, archive_name: a, paths: [x], whole_archive: true, sample: {live_root: ., limit: 1}}`,
		`{type: recovery_check, repository: local, archive_name: a, whole_archive: true, checks: [{kind: file_sha256, path: x, sha256: nope}]}`,
		`{type: recovery_check, repository: local, archive_name: a, whole_archive: true, sample: {live_root: ., limit: 0}}`,
		`{type: compact}`,
		`{type: compact, repository: ""}`,
		`{type: compact, repository: null}`,
		`{type: compact, repository: 1}`,
		`{type: compact, repository: local, name: maintenance}`,
		`{type: compact, repository: local, archive_prefix: documents}`,
		`{type: compact, repository: local, keep_daily: 1}`,
		`{type: compact, repository: local, sources: [.]}`,
		`{type: compact, repository: local, threshold: 0}`,
		`{type: check}`,
		`{type: check, repository: ""}`,
		`{type: check, repository: local, verify_data: "true"}`,
		`{type: check, repository: local, verify_data: 1}`,
		`{type: check, repository: local, verify_data: null}`,
		`{type: check, repository: local, repair: true}`,
		`{type: check, repository: local, repair: false}`,
		`{type: check, repository: local, repository_only: true}`,
		`{type: check, repository: local, archives_only: true}`,
		`{type: check, repository: local, max_duration: 60}`,
		`{type: check, repository: local, archive_prefix: docs}`,
		`{type: check, repository: local, archive_name: snapshot}`,
		`{type: check, repository: local, first: 1}`,
		`{type: check, repository: local, last: 1}`,
		`{type: check, repository: local, prefix: docs}`,
		`{type: check, repository: local, glob_archives: "*"}`,
		`{type: check, repository: local, sources: [.]}`,
		`{type: check, repository: local, keep_daily: 1}`,
		`{type: backup, repository: local, archive_prefix: documents, sources: [.], verify_data: false}`,
		`{type: prune, repository: local, archive_prefix: documents, keep_daily: 7, verify_data: true}`,
		`{type: compact, repository: local, verify_data: true}`,
		`{type: backup, repository: local, archive_prefix: documents, sources: [.], keep_daily: 1}`,
		`{type: backup, repository: local, archive_prefix: documents, sources: [.], backup: {}}`,
		`{type: backup, repository: local, sources: [.]}`,
		`{type: backup, repository: local, archive_prefix: a, archive_name: b, sources: [.]}`,
		`{type: backup, repository: local, archive_prefix: "", sources: [.]}`,
		`{type: backup, repository: local, archive_name: "", sources: [.]}`,
		`{type: backup, repository: local, archive_prefix: documents}`,
		`{type: backup, repository: local, archive_prefix: documents, sources: []}`,
		`{type: backup, repository: local, archive_prefix: documents, sources: [""]}`,
		`{type: backup, repository: local, archive_prefix: documents, sources: [null]}`,
		`{type: backup, repository: local, archive_prefix: documents, sources: "."}`,
		`{type: backup, repository: local, archive_prefix: documents, sources: [.], source_root: ""}`,
		`{type: backup, repository: local, archive_prefix: documents, sources: [.], source_root: ~}`,
		`{type: backup, repository: local, archive_prefix: documents, sources: [.], exclude: "*.tmp"}`,
		`{type: backup, repository: local, archive_prefix: documents, sources: [.], exclude: [null]}`,
		`{type: prune, repository: local, keep_daily: 7}`,
		`{type: prune, repository: local, archive_prefix: "", keep_daily: 7}`,
		`{type: prune, repository: local, archive_prefix: documents}`,
		`{type: prune, repository: local, archive_prefix: documents, keep_daily: 0, keep_weekly: 0}`,
		`{type: prune, repository: local, archive_prefix: documents, keep_daily: "7"}`,
		`{type: prune, repository: local, archive_prefix: documents, keep_daily: 1.5}`,
		`{type: prune, repository: local, archive_prefix: documents, keep_daily: null}`,
		`{type: prune, repository: local, archive_prefix: documents, keep_daily: true}`,
		`{type: prune, repository: local, archive_prefix: documents, keep_daily: 7, sources: [.]}`,
		`{type: prune, repository: local, archive_prefix: documents, keep_daily: 7, archive_name: exact}`,
		`{type: prune, repository: local, archive_prefix: documents, keep_daily: 7, retention: {}}`,
		`{type: prune, repository: local, archive_prefix: documents, keep_quarterly: 1}`,
		`{type: docker_exec, program: /bin/true}`,
		`{type: docker_exec, container: db, program: ""}`,
		`{type: docker_exec, container: db, program: null}`,
		`{type: docker_exec, container: db, program: /bin/true, shell: /bin/sh}`,
		`{type: shell, shell: /bin/sh, command: "true", args: []}`,
		`{type: command, program: ""}`,
		`{type: command, program: 123}`,
		`{type: command, program: /bin/true, container: db}`,
	} {
		t.Run(task, func(t *testing.T) {
			if err := schema.Validate(taskDocument(t, task)); err == nil {
				t.Fatal("schema accepted invalid task")
			}
		})
	}
	for _, rule := range []string{"secondly", "minutely", "hourly", "daily", "weekly", "monthly", "yearly"} {
		task := fmt.Sprintf("{type: prune, repository: local, archive_prefix: documents, keep_%s: 0}", rule)
		t.Run(task, func(t *testing.T) {
			if err := schema.Validate(taskDocument(t, task)); err == nil {
				t.Fatal("schema accepted zero-only policy")
			}
		})
	}
	for _, interval := range []string{"", "0d", "+000H", "-1d", "1h", "1.5d", "1", "2D", " 1d", "1d\n", "1d\r\n"} {
		task := fmt.Sprintf("{type: prune, repository: local, archive_prefix: documents, keep_within: %q}", interval)
		t.Run(task, func(t *testing.T) {
			if err := schema.Validate(taskDocument(t, task)); err == nil {
				t.Fatal("schema accepted invalid interval")
			}
		})
	}
}

func TestTaskCommonFields(t *testing.T) {
	schema := loadSchema(t)
	for _, task := range []string{
		`{type: backup, repository: local, archive_prefix: documents, sources: [.]}`,
		`{type: prune, repository: local, archive_prefix: documents, keep_daily: 7}`,
		`{type: compact, repository: local}`,
		`{type: check, repository: local}`,
	} {
		for _, extra := range []string{
			`lock_wait: -1`, `lock_wait: 1.5`, `lock_wait: "60"`, `lock_wait: null`,
			`dry_run: true`, `dry_run: false`, `unknown: true`,
			`passphrase: secret`, `passphrase_file: ./secret`,
			`identity_file: ./identity`, `location: ./repo`,
		} {
			t.Run(task+" "+extra, func(t *testing.T) {
				value := yamlValue(t, task).(map[string]any)
				for key, entry := range yamlValue(t, "{"+extra+"}").(map[string]any) {
					value[key] = entry
				}
				doc := baseDocument(t)
				stage(doc)["tasks"] = []any{value}
				if err := schema.Validate(doc); err == nil {
					t.Fatal("schema accepted invalid common field")
				}
			})
		}
	}
}

func TestExecutionTaskFields(t *testing.T) {
	schema := loadSchema(t)
	for _, task := range []string{
		`{type: command, program: /bin/true}`,
		`{type: docker_exec, container: db, program: /bin/true}`,
		`{type: shell, shell: /bin/sh, command: "true"}`,
	} {
		for _, tt := range []struct {
			field string
			valid bool
		}{
			{`timeout_seconds: 1`, true},
			{`timeout_seconds: 9223372036`, true},
			{`timeout_seconds: 0`, false},
			{`timeout_seconds: -1`, false},
			{`timeout_seconds: 9223372037`, false},
			{`timeout_seconds: 1.5`, false},
			{`timeout_seconds: null`, false},
			{`timeout_seconds: "1"`, false},
			{`lock_wait: 1`, false},
		} {
			t.Run(task+" "+tt.field, func(t *testing.T) {
				value := yamlValue(t, task).(map[string]any)
				for key, entry := range yamlValue(t, "{"+tt.field+"}").(map[string]any) {
					value[key] = entry
				}
				doc := baseDocument(t)
				stage(doc)["tasks"] = []any{value}
				err := schema.Validate(doc)
				if (err == nil) != tt.valid {
					t.Fatalf("validation error = %v, want valid %v", err, tt.valid)
				}
			})
		}
	}
	for _, task := range []string{
		`{type: command, program: /bin/true}`,
		`{type: docker_exec, container: db, program: /bin/true}`,
	} {
		for _, tt := range []struct {
			field string
			valid bool
		}{
			{`args: []`, true},
			{`args: ["", "a b", "$(literal)"]`, true},
			{`args: null`, false},
			{`args: "a"`, false},
			{`args: [1]`, false},
			{`args: [null]`, false},
		} {
			t.Run(task+" "+tt.field, func(t *testing.T) {
				value := yamlValue(t, task).(map[string]any)
				for key, entry := range yamlValue(t, "{"+tt.field+"}").(map[string]any) {
					value[key] = entry
				}
				doc := baseDocument(t)
				stage(doc)["tasks"] = []any{value}
				err := schema.Validate(doc)
				if (err == nil) != tt.valid {
					t.Fatalf("validation error = %v, want valid %v", err, tt.valid)
				}
			})
		}
	}
}

func TestExecutionFieldDescriptions(t *testing.T) {
	data, err := os.ReadFile("../../schema/config-v1.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource(schemaURL, doc); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		task, field, description string
	}{
		{"commandTask", "program", "Executable name or path."},
		{"dockerExecTask", "program", "Executable name or path."},
		{"commandTask", "args", "Literal arguments passed without shell interpretation by Cairn; defaults to no arguments."},
		{"dockerExecTask", "args", "Literal arguments passed without shell interpretation by Cairn; defaults to no arguments."},
		{"commandTask", "timeout_seconds", "Timeout in seconds; defaults to 300 (5 minutes)."},
		{"dockerExecTask", "timeout_seconds", "Timeout in seconds; defaults to 300 (5 minutes)."},
		{"shellTask", "timeout_seconds", "Timeout in seconds; defaults to 300 (5 minutes)."},
	} {
		t.Run(tt.task+"/"+tt.field, func(t *testing.T) {
			task, err := compiler.Compile(schemaURL + "#/$defs/" + tt.task)
			if err != nil {
				t.Fatal(err)
			}
			property := task.Properties[tt.field]
			if task.DraftVersion != 2020 || property == nil || property.Ref == nil {
				t.Fatalf("draft=%d property=%+v", task.DraftVersion, property)
			}
			if property.Description != "" || property.Ref.Description != tt.description {
				t.Fatalf("description=%q referenced=%q", property.Description, property.Ref.Description)
			}
			if tt.field == "program" && (property.Ref.Ref == nil || property.Ref.Ref.Description != "") {
				t.Fatal("executable description must not modify the generic string schema")
			}
		})
	}
	shell, err := compiler.Compile(schemaURL + "#/$defs/shellTask")
	if err != nil {
		t.Fatal(err)
	}
	if got := shell.Properties["shell"].Description; got != "Installed shell executable name or path; invoked with -c." {
		t.Fatalf("shell description = %q", got)
	}
}

func TestExecutionCleanupTasks(t *testing.T) {
	schema := loadSchema(t)
	for _, phase := range []string{"on_failure", "finally"} {
		for _, tc := range []struct {
			task  string
			valid bool
		}{
			{`{type: command, program: echo, args: ["", "a b"], timeout_seconds: 1}`, true},
			{`{type: shell, shell: sh, command: "true", timeout_seconds: 9223372036}`, true},
			{`{type: command, program: echo, timeout_seconds: 0}`, false},
			{`{type: shell, shell: sh, command: "true", timeout_seconds: null}`, false},
			{`{type: docker_exec, container: db, program: /bin/true}`, false},
		} {
			t.Run(phase+" "+tc.task, func(t *testing.T) {
				doc := baseDocument(t)
				workflow(doc)[phase] = []any{yamlValue(t, tc.task)}
				err := schema.Validate(doc)
				if (err == nil) != tc.valid {
					t.Fatalf("validation error = %v, want valid %v", err, tc.valid)
				}
			})
		}
	}
}

func TestDocumentStructure(t *testing.T) {
	schema := loadSchema(t)
	for _, tt := range []struct {
		name   string
		valid  bool
		change func(map[string]any)
	}{
		{"empty maps", true, func(d map[string]any) {
			d["repositories"], d["workflows"] = map[string]any{}, map[string]any{}
		}},
		{"scheduled workflow", true, func(d map[string]any) { workflow(d)["cron"] = "0 2 * * *" }},
		{"schedule with timezone", true, func(d map[string]any) {
			workflow(d)["cron"], workflow(d)["timezone"] = "@daily", "Europe/Berlin"
		}},
		{"manual workflow timezone", true, func(d map[string]any) { workflow(d)["timezone"] = "UTC" }},
		{"parallel tasks", true, func(d map[string]any) {
			stage(d)["tasks"] = []any{
				yamlValue(t, "{type: compact, repository: local}"),
				yamlValue(t, "{type: compact, repository: local}"),
			}
		}},
		{"ordered stages", true, func(d map[string]any) {
			workflow(d)["stages"] = []any{stage(d), stage(d)}
		}},
		{"missing version", false, func(d map[string]any) { delete(d, "version") }},
		{"unsupported version", false, func(d map[string]any) { d["version"] = 2 }},
		{"string version", false, func(d map[string]any) { d["version"] = "1" }},
		{"null version", false, func(d map[string]any) { d["version"] = nil }},
		{"missing repositories", false, func(d map[string]any) { delete(d, "repositories") }},
		{"missing workflows", false, func(d map[string]any) { delete(d, "workflows") }},
		{"old jobs field", false, func(d map[string]any) { d["jobs"] = map[string]any{} }},
		{"unknown top level", false, func(d map[string]any) { d["extra"] = true }},
		{"repository list", false, func(d map[string]any) { d["repositories"] = []any{} }},
		{"null repositories", false, func(d map[string]any) { d["repositories"] = nil }},
		{"workflow list", false, func(d map[string]any) { d["workflows"] = []any{} }},
		{"null workflows", false, func(d map[string]any) { d["workflows"] = nil }},
		{"empty repository name", false, func(d map[string]any) {
			d["repositories"].(map[string]any)[""] = repository(d)
		}},
		{"empty workflow name", false, func(d map[string]any) {
			d["workflows"].(map[string]any)[""] = workflow(d)
		}},
		{"unknown workflow field", false, func(d map[string]any) { workflow(d)["extra"] = true }},
		{"empty cron", false, func(d map[string]any) { workflow(d)["cron"] = "" }},
		{"numeric cron", false, func(d map[string]any) { workflow(d)["cron"] = 123 }},
		{"null cron", false, func(d map[string]any) { workflow(d)["cron"] = nil }},
		{"empty timezone", false, func(d map[string]any) { workflow(d)["timezone"] = "" }},
		{"numeric timezone", false, func(d map[string]any) { workflow(d)["timezone"] = 123 }},
		{"null timezone", false, func(d map[string]any) { workflow(d)["timezone"] = nil }},
		{"missing stages", false, func(d map[string]any) { delete(workflow(d), "stages") }},
		{"empty stages", false, func(d map[string]any) { workflow(d)["stages"] = []any{} }},
		{"null stages", false, func(d map[string]any) { workflow(d)["stages"] = nil }},
		{"named stages", false, func(d map[string]any) { workflow(d)["stages"] = map[string]any{} }},
		{"named stage", false, func(d map[string]any) { stage(d)["name"] = "maintenance" }},
		{"unknown stage field", false, func(d map[string]any) { stage(d)["extra"] = true }},
		{"missing tasks", false, func(d map[string]any) { delete(stage(d), "tasks") }},
		{"empty tasks", false, func(d map[string]any) { stage(d)["tasks"] = []any{} }},
		{"null tasks", false, func(d map[string]any) { stage(d)["tasks"] = nil }},
		{"named tasks", false, func(d map[string]any) { stage(d)["tasks"] = map[string]any{} }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			doc := baseDocument(t)
			tt.change(doc)
			err := schema.Validate(doc)
			if (err == nil) != tt.valid {
				t.Fatalf("validation error = %v, want valid %v", err, tt.valid)
			}
		})
	}
	for _, document := range []string{"null", "[]", "{}", "1", "text"} {
		t.Run("root "+document, func(t *testing.T) {
			if err := schema.Validate(yamlValue(t, document)); err == nil {
				t.Fatal("schema accepted invalid document")
			}
		})
	}
}

func TestRuntimeValidationBoundary(t *testing.T) {
	// These are intentionally accepted structurally. The runtime loader validates
	// references and operation/schedule semantics; schema success is not enough.
	schema := loadSchema(t)
	doc := taskDocument(t, "{type: compact, repository: not-defined}")
	workflow(doc)["cron"] = "not-a-cron-expression"
	workflow(doc)["timezone"] = "not-a-timezone"
	repository(doc)["identity_file"] = "./identity-for-local-repo"
	if err := schema.Validate(doc); err != nil {
		t.Fatal(err)
	}
}
