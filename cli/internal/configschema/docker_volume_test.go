package configschema

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Besi97/cairn-backup/cli/internal/config"
)

func TestDockerTaskSchemaAndRuntime(t *testing.T) {
	schema := loadSchema(t)
	const backup = `{type: docker_volume_backup, repository: local, volume: data, archive_name: daily}`
	const bind = `{type: docker_volume_backup, repository: local, bind_source: /srv/data, archive_name: bind}`
	const stop = `{type: docker_stop, containers: [app, worker]}`
	const discover = `{type: docker_stop, volume: data}`
	const restart = `{type: docker_restart_stopped}`
	const command = `{type: command, program: /bin/true}`
	for _, tc := range []struct {
		name, stages, finally, onFailure string
		valid                            bool
	}{
		{"parallel backups", backup + ", " + bind, "", "", true},
		{"explicit stop", stop + "]}, {tasks: [" + backup + ", " + bind, restart, "", true},
		{"separate stop stages", stop + "]}, {tasks: [" + discover, restart, command, true},
		{"bind stop", `{type: docker_stop, bind_source: /srv/data}`, restart + ", " + command, "", true},
		{"stop beside ordinary task", stop + ", " + command, restart, "", true},
		{"missing restart", stop, "", "", false},
		{"restart without stop", backup, restart, "", false},
		{"duplicate restart", stop, restart + ", " + restart, "", false},
		{"restart in stage", stop + ", " + restart, restart, "", false},
		{"restart on failure", stop, restart, restart, false},
		{"restart targets", stop, `{type: docker_restart_stopped, containers: [app]}`, "", false},
		{"stop in finally", stop, stop + ", " + restart, "", false},
		{"stop on failure", stop, restart, stop, false},
		{"two stops in stage", stop + ", " + discover, restart, "", false},
		{"stop alongside Docker backup", stop + ", " + backup, restart, "", false},
		{"backup alongside stop", bind + ", " + discover, restart, "", false},
		{"legacy auto stop", `{type: docker_volume_backup, repository: local, volume: data, archive_name: daily, auto_stop: false}`, "", "", false},
		{"legacy stop list", `{type: docker_volume_backup, repository: local, volume: data, archive_name: daily, stop_containers: []}`, "", "", false},
		{"multi-repository Docker backup", `{type: docker_volume_backup, repositories: [local], volume: data, archive_name: daily}`, "", "", false},
		{"multi-repository ordinary backup", `{type: backup, repositories: [local], sources: [.], archive_name: daily}`, "", "", false},
		{"missing stop selector", `{type: docker_stop}`, restart, "", false},
		{"multiple stop selectors", `{type: docker_stop, containers: [app], volume: data}`, restart, "", false},
		{"both discovery selectors", `{type: docker_stop, volume: data, bind_source: /srv/data}`, restart, "", false},
		{"empty explicit list", `{type: docker_stop, containers: []}`, restart, "", false},
		{"null explicit list", `{type: docker_stop, containers: null}`, restart, "", false},
		{"scalar explicit list", `{type: docker_stop, containers: app}`, restart, "", false},
		{"duplicate names", `{type: docker_stop, containers: [app, app]}`, restart, "", false},
		{"option target", `{type: docker_stop, containers: ["-a"]}`, restart, "", false},
		{"too many names", `{type: docker_stop, containers: [a,b,c,d,e,f,g,h,i,j,k,l,m,n,o,p,q]}`, restart, "", false},
		{"invalid volume", `{type: docker_stop, volume: "/data"}`, restart, "", false},
		{"relative bind path", `{type: docker_stop, bind_source: data}`, restart, "", false},
		{"unrelated stop field", `{type: docker_stop, volume: data, repository: local}`, restart, "", false},
		{"backup without source", `{type: docker_volume_backup, repository: local, archive_name: daily}`, "", "", false},
		{"backup with two sources", `{type: docker_volume_backup, repository: local, volume: data, bind_source: /srv/data, archive_name: daily}`, "", "", false},
		{"backup with two archive selectors", `{type: docker_volume_backup, repository: local, volume: data, archive_name: daily, archive_prefix: daily}`, "", "", false},
		{"empty bind path", `{type: docker_volume_backup, repository: local, bind_source: "", archive_name: daily}`, "", "", false},
		{"relative backup bind path", `{type: docker_volume_backup, repository: local, bind_source: "~/data", archive_name: daily}`, "", "", false},
		{"null bind path", `{type: docker_volume_backup, repository: local, bind_source: null, archive_name: daily}`, "", "", false},
		{"numeric bind path", `{type: docker_volume_backup, repository: local, bind_source: 1, archive_name: daily}`, "", "", false},
		{"comma bind path", `{type: docker_volume_backup, repository: local, bind_source: "/srv/a,b", archive_name: daily}`, "", "", false},
		{"newline bind path", `{type: docker_volume_backup, repository: local, bind_source: "/srv/a\nb", archive_name: daily}`, "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := "version: 1\nrepositories: {local: {location: ./repo}}\nworkflows:\n  manual:\n    stages: [{tasks: [" + tc.stages + "]}]\n"
			if tc.finally != "" {
				text += "    finally: [" + tc.finally + "]\n"
			}
			if tc.onFailure != "" {
				text += "    on_failure: [" + tc.onFailure + "]\n"
			}
			doc := yamlValue(t, text)
			if err := schema.Validate(doc); (err == nil) != tc.valid {
				t.Fatalf("schema error = %v; valid = %t", err, tc.valid)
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
			if _, err := config.Load(config.Options{Path: path, Explicit: true, Directory: dir, Home: dir}); (err == nil) != tc.valid {
				t.Fatalf("runtime error = %v; valid = %t", err, tc.valid)
			}
		})
	}
}
