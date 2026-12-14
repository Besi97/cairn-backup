package tui

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/Besi97/cairn-backup/cli/internal/borg"
	"github.com/Besi97/cairn-backup/cli/internal/config"
	"github.com/Besi97/cairn-backup/cli/internal/dockerhelper"
	"github.com/Besi97/cairn-backup/cli/internal/helperintent"
	"github.com/Besi97/cairn-backup/cli/internal/history"
	"github.com/Besi97/cairn-backup/cli/internal/lifecycle"
	"github.com/Besi97/cairn-backup/cli/internal/volume"
	"github.com/Besi97/cairn-backup/cli/internal/workflow"
)

func TestAutoStopRunMessagesDistinguishActions(t *testing.T) {
	row := volume.Consumer{Name: "reader", ID: "id"}
	for _, tc := range []struct{ kind, want string }{
		{"candidates", "Discovered auto-stop candidates"},
		{"paused", "Skipped paused consumers"},
		{"stopped", "Stop request succeeded"},
	} {
		text := autoStopMessage(dockerhelper.AutoStopEvent{Volume: "data", Kind: tc.kind, Consumers: []volume.Consumer{row}})
		if !strings.Contains(text, tc.want) || !strings.Contains(text, "reader (id)") {
			t.Fatalf("%s: %s", tc.kind, text)
		}
	}
}

const volumeConfig = `version: 1
repositories:
  local: {location: ./repo, passphrase: never-display-this}
workflows:
  backup:
    stages:
      - tasks:
          - type: docker_volume_backup
            repository: local
            volume: app-data
            image: cairn:test
            archive_name: daily
            exclude: ["*.tmp"]
`

func volumeModel(t *testing.T, dir string) Model {
	t.Helper()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(volumeConfig), 0600); err != nil {
		t.Fatal(err)
	}
	selected, err := config.Load(config.Options{Path: path, Explicit: true, Directory: dir})
	if err != nil {
		t.Fatal(err)
	}
	next, _ := New(selected).Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	m := next.(Model)
	m.page = workflowsPage
	m.refresh()
	return m
}

func TestIntentStoreOpenFailureGuidance(t *testing.T) {
	for _, tc := range []struct {
		name, problem string
		docker, want  bool
	}{
		{"docker symlink", "symlink", true, true},
		{"non-docker symlink", "symlink", false, true},
		{"docker unsafe directory", "unsafe", true, true},
		{"non-docker unsafe directory", "unsafe", false, true},
		{"unrelated invalid state path", "not-directory", true, false},
		{"non-docker invalid state path", "not-directory", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			t.Setenv("XDG_RUNTIME_DIR", "")
			state := filepath.Join(dir, "state")
			t.Setenv("XDG_STATE_HOME", state)
			if tc.problem == "not-directory" {
				if err := os.WriteFile(state, []byte("private-state"), 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Mkdir(state, 0700); err != nil {
					t.Fatal(err)
				}
				intentDir := filepath.Join(state, "cairn-helper-intents")
				if tc.problem == "symlink" {
					if err := os.Symlink(filepath.Join(dir, "private-target"), intentDir); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := os.Mkdir(intentDir, 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(intentDir, 0755); err != nil {
						t.Fatal(err)
					}
				}
			}
			m := volumeModel(t, dir)
			if !tc.docker {
				m.selected.Workflows["backup"] = config.Workflow{Stages: []config.Stage{{Tasks: []config.Task{{Type: "compact", Repository: "local"}}}}}
			}
			var runErr error
			m.runs.run = func(ctx context.Context, manual workflow.Manual) (workflow.Result, error) {
				result, err := manual.Run(ctx, workflow.Executor{Stdout: io.Discard, Stderr: io.Discard})
				runErr = err
				return result, err
			}
			m, _ = press(m, 's', 0)
			m, cmd := press(m, 'y', 0)
			<-m.runs.done
			for {
				update := cmd()
				if progress, ok := update.(manualProgressWait); ok {
					cmd = progress.next
					continue
				}
				next, _ := m.Update(update)
				m = next.(Model)
				break
			}
			var inspect *helperintent.InspectError
			if errors.As(runErr, &inspect) != tc.want || strings.Contains(m.runs.message, helperRecoveryNotice) != tc.want {
				t.Fatalf("error=%v message=%q", runErr, m.runs.message)
			}
			if tc.problem == "symlink" && !errors.Is(runErr, syscall.ENOTDIR) && !errors.Is(runErr, syscall.ELOOP) {
				t.Fatalf("symlink error cause lost: %v", runErr)
			}
			if strings.Contains(m.runs.message, dir) || strings.Contains(m.runs.message, "private-target") {
				t.Fatalf("private error exposed: %s", m.runs.message)
			}
			m.runs.close()
			m.history.close()
		})
	}
}

func TestDockerVolumeTaskInspector(t *testing.T) {
	m := volumeModel(t, t.TempDir())
	m, _ = press(m, tea.KeyEnter, 0)
	m, _ = press(m, tea.KeyEnter, 0)
	if m.page != taskPage {
		t.Fatal("task inspector not opened")
	}
	contains(t, m, "Operation: docker_volume_backup", "Volume: app-data",
		"Image: cairn:test", "Archive name: daily", "Exclude:", "*.tmp",
		"Repository: local", "Passphrase: [redacted]", "not a snapshot",
		"Helper cleanup is part of the task", "removal may fail or require manual recovery")
}

func withStopPreview(t *testing.T, m Model, source config.Task) {
	t.Helper()
	t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "1")
	w := m.selected.Workflows["backup"]
	source.Type = "docker_stop"
	w.Stages = append([]config.Stage{{Tasks: []config.Task{source}}}, w.Stages...)
	w.Finally = []config.Task{{Type: "docker_restart_stopped"}}
	m.selected.Workflows["backup"] = w
}

func TestBindTaskDiscoveryAndConfirmation(t *testing.T) {
	m := volumeModel(t, t.TempDir())
	w := m.selected.Workflows["backup"]
	w.Stages[0].Tasks[0].Volume = ""
	w.Stages[0].Tasks[0].BindSource = "/srv/application/data"
	withStopPreview(t, m, config.Task{BindSource: "/srv/application/data"})
	m.volumeDiscovery.source = func(ctx context.Context, name string) ([]volume.Consumer, error) {
		if name != "/srv/application/data" {
			t.Errorf("discovery source = %q", name)
		}
		return []volume.Consumer{{ID: "one", Name: "writer", State: "running"}}, nil
	}
	defer m.volumeDiscovery.close()
	m, _ = press(m, tea.KeyEnter, 0)
	m, _ = press(m, tea.KeyEnter, 0)
	m, cmd := press(m, 'v', 0)
	if cmd == nil || m.volumePending != "/srv/application/data" {
		t.Fatal("bind inspector did not start discovery")
	}
	next, _ := m.Update(cmd())
	m = next.(Model)
	contains(t, m, "Bind source consumers", "writer")
	m, _ = press(m, tea.KeyEscape, 0)
	m, cmd = press(m, 's', 0)
	if cmd == nil || m.page != confirmPage {
		t.Fatal("bind preview did not start")
	}
	next, _ = m.Update(cmd())
	m = next.(Model)
	text := m.confirmation()
	for _, want := range []string{"Bind source: /srv/application/data", "writer", "not a snapshot", "discovered again"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in confirmation: %s", want, text)
		}
	}
}

func TestDockerStopInspectorShowsDiscoveryAndCleanup(t *testing.T) {
	m := volumeModel(t, t.TempDir())
	withStopPreview(t, m, config.Task{Volume: "app-data"})
	m.refresh()
	m, _ = press(m, tea.KeyEnter, 0)
	m, _ = press(m, tea.KeyEnter, 0)
	detail := m.taskDetail()
	for _, want := range []string{"Finally attempts to restart containers this run stopped", "helpers are confirmed gone", "Volume consumers", "not atomic"} {
		if !strings.Contains(detail, want) {
			t.Errorf("task detail missing %q: %s", want, detail)
		}
	}
}

func TestStopTrustBlocksConfirmationButAllowsVolumeInspection(t *testing.T) {
	m := volumeModel(t, t.TempDir())
	withStopPreview(t, m, config.Task{Volume: "app-data"})
	t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "")
	m.volumeDiscovery.source = func(_ context.Context, _ string) ([]volume.Consumer, error) {
		return []volume.Consumer{{ID: "one", Name: "reader", State: "running"}}, nil
	}
	defer m.volumeDiscovery.close()
	m, _ = press(m, tea.KeyEnter, 0)
	m, cmd := press(m, 'v', 0)
	if cmd == nil {
		t.Fatal("trust opt-in should not prevent named-volume inspection")
	}
	next, _ := m.Update(cmd())
	m = next.(Model)
	contains(t, m, "reader")
	m, cmd = press(m, 's', 0)
	if cmd != nil || m.page != workflowPage || m.prepared != nil ||
		!strings.Contains(m.status, "CAIRN_DOCKER_TRUST_SHARED_PATHS=1") {
		t.Fatalf("missing prerequisite before confirmation: %q", m.status)
	}
}

func TestAutoStopConfirmationDiscovery(t *testing.T) {
	m := volumeModel(t, t.TempDir())
	withStopPreview(t, m, config.Task{Volume: "app-data"})
	m.volumeDiscovery.source = func(ctx context.Context, name string) ([]volume.Consumer, error) {
		return []volume.Consumer{
			{Name: "reader", ID: "one", State: "running", Mode: "read-only"},
			{Name: "stopped", ID: "two", State: "exited"},
			{Name: "paused", ID: "three", State: "paused", Running: true, Paused: true},
		}, nil
	}
	defer m.volumeDiscovery.close()
	m, _ = press(m, tea.KeyEnter, 0)
	m, cmd := press(m, 's', 0)
	if cmd == nil || !m.volumeLoading || m.page != confirmPage {
		t.Fatal("preview not started")
	}
	if !strings.Contains(m.confirmation(), "point-in-time") {
		t.Fatal("missing preview caveat")
	}
	next, _ := m.Update(cmd())
	m = next.(Model)
	text := m.confirmation()
	if !strings.Contains(text, "reader") || !strings.Contains(text, "Observed paused in preview: paused") || strings.Contains(text, "stopped,") || !strings.Contains(text, "discovered again") ||
		!strings.Contains(text, "observed paused at discovery or recheck are skipped") || !strings.Contains(text, "external stop") || !strings.Contains(text, "may resume") {
		t.Fatalf("unexpected preview: %s", text)
	}
}

func TestAutoStopConfirmationWaitsForPreview(t *testing.T) {
	for _, tc := range []struct {
		name string
		rows []volume.Consumer
		err  error
		want string
	}{
		{"match", []volume.Consumer{{ID: "one", Name: "reader", State: "running"}}, nil, "reader"},
		{"empty", nil, nil, "running candidates: none"},
		{"failure", nil, errors.New("private error"), "Discovery failed; execution will retry."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := volumeModel(t, t.TempDir())
			withStopPreview(t, m, config.Task{Volume: "app-data"})
			started, release := make(chan struct{}), make(chan struct{})
			m.volumeDiscovery.source = func(ctx context.Context, _ string) ([]volume.Consumer, error) {
				close(started)
				select {
				case <-release:
					return tc.rows, tc.err
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			defer m.volumeDiscovery.close()
			m.runs.run = func(context.Context, workflow.Manual) (workflow.Result, error) {
				return workflow.Result{Outcome: borg.Success}, nil
			}
			m, _ = press(m, tea.KeyEnter, 0)
			m, preview := press(m, 's', 0)
			<-started
			m, cmd := press(m, 'y', 0)
			if cmd != nil || m.page != confirmPage || m.runs.active || !strings.Contains(m.confirmation(), "Wait for the preview") {
				t.Fatal("confirmation started before preview completed")
			}
			close(release)
			next, _ := m.Update(preview())
			m = next.(Model)
			if !strings.Contains(m.confirmation(), tc.want) || strings.Contains(m.confirmation(), "private error") {
				t.Fatalf("preview: %s", m.confirmation())
			}
			m, cmd = press(m, 'y', 0)
			if cmd == nil || m.page != progressPage || !m.runs.active {
				t.Fatal("confirmation did not start after preview")
			}
			<-m.runs.done
		})
	}
}

func TestAutoStopConfirmationCancelsDiscovery(t *testing.T) {
	m := volumeModel(t, t.TempDir())
	withStopPreview(t, m, config.Task{Volume: "app-data"})
	started, stopped := make(chan struct{}), make(chan struct{})
	m.volumeDiscovery.source = func(ctx context.Context, _ string) ([]volume.Consumer, error) {
		close(started)
		<-ctx.Done()
		close(stopped)
		return nil, ctx.Err()
	}
	defer m.volumeDiscovery.close()
	m, _ = press(m, tea.KeyEnter, 0)
	m, cmd := press(m, 's', 0)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("preview did not start")
	}
	m, _ = press(m, tea.KeyEscape, 0)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("preview not canceled")
	}
	next, _ := m.Update(cmd())
	if next.(Model).volumePreview != nil {
		t.Fatal("stale preview accepted")
	}
}

func TestVolumeDiscoveryInTaskInspector(t *testing.T) {
	m := volumeModel(t, t.TempDir())
	m.volumeDiscovery.source = func(ctx context.Context, _ string) ([]volume.Consumer, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	defer m.volumeDiscovery.close()
	m, _ = press(m, tea.KeyEnter, 0)
	m, _ = press(m, tea.KeyEnter, 0)
	m, cmd := press(m, 'v', 0)
	if cmd == nil || !m.volumeLoading {
		t.Fatal("discovery not started")
	}
	next, _ := m.Update(volumeResult{job: m.volumeJob, rows: []volume.Consumer{
		{Name: "reader", State: "exited", Mode: "read-only", Destination: "/data"},
		{Name: "writer", State: "running", Mode: "read-write", Destination: "/data"},
	}})
	m = next.(Model)
	contains(t, m, "reader", "exited", "read-only", "writer", "running", "read-write")
	next, _ = m.Update(volumeResult{job: m.volumeJob - 1, err: errors.New("old result")})
	if next.(Model).volumeErr != nil {
		t.Fatal("stale result replaced current discovery")
	}
	m, _ = press(m, 'v', 0)
	next, _ = m.Update(volumeResult{job: m.volumeJob, err: errors.New("secret\x1b[31m")})
	m = next.(Model)
	contains(t, m, "Discovery failed")
	if strings.Contains(m.View().Content, "secret") {
		t.Fatal("Docker diagnostics exposed in TUI")
	}
}

func TestAutoStopPreviewPreservesInspectorDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name, inspectorWant string
		inspectorErr        bool
		previewErr          bool
		cancel              bool
	}{
		{"preview matches", "inspector-reader", false, false, false},
		{"preview failure", "inspector-reader", false, true, false},
		{"cancel preview", "inspector-reader", false, false, true},
		{"inspector failure", "Discovery failed", true, false, false},
		{"cancel with inspector failure", "Discovery failed", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := volumeModel(t, t.TempDir())
			withStopPreview(t, m, config.Task{Volume: "app-data"})
			started := make(chan struct{})
			calls := 0
			m.volumeDiscovery.source = func(ctx context.Context, _ string) ([]volume.Consumer, error) {
				calls++
				if calls == 1 {
					if tc.inspectorErr {
						return nil, errors.New("inspector error")
					}
					return []volume.Consumer{{Name: "inspector-reader", ID: "one", State: "running", Mode: "read-only", Destination: "/data"}}, nil
				}
				close(started)
				if tc.cancel {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				if tc.previewErr {
					return nil, errors.New("preview error")
				}
				return []volume.Consumer{{Name: "preview-writer", ID: "two", State: "running"}}, nil
			}
			defer m.volumeDiscovery.close()
			m, _ = press(m, tea.KeyEnter, 0)
			m, inspector := press(m, 'v', 0)
			next, _ := m.Update(inspector())
			m = next.(Model)
			if !strings.Contains(m.volumeDetails("app-data"), tc.inspectorWant) {
				t.Fatalf("inspector before preview: %s", m.volumeDetails("app-data"))
			}
			m, preview := press(m, 's', 0)
			<-started
			// Even a result with the active job number cannot cross result kinds.
			next, _ = m.Update(volumeResult{job: m.volumeJob, kind: volumeInspector, rows: []volume.Consumer{{Name: "wrong-kind"}}})
			m = next.(Model)
			if !m.volumeLoading || strings.Contains(m.volumeDetails("app-data"), "wrong-kind") {
				t.Fatal("wrong-kind result accepted")
			}
			if tc.cancel {
				m, _ = press(m, tea.KeyEscape, 0)
				next, _ = m.Update(preview())
				m = next.(Model)
				if m.volumePreview != nil {
					t.Fatal("canceled preview accepted")
				}
			} else {
				next, _ = m.Update(preview())
				m = next.(Model)
				if tc.previewErr && !strings.Contains(m.confirmation(), "Discovery failed") {
					t.Fatal("preview failure not displayed")
				}
				m, _ = press(m, tea.KeyEscape, 0)
			}
			detail := m.volumeDetails("app-data")
			if m.volumeName != "app-data" || !strings.Contains(detail, tc.inspectorWant) || strings.Contains(detail, "preview-writer") || strings.Contains(detail, "wrong-kind") {
				t.Fatalf("inspector after preview: %s (volume %q)", detail, m.volumeName)
			}
			// A late result from the preview must not change the retained inspector.
			next, _ = m.Update(volumeResult{job: m.volumeJob - 1, kind: volumeConfirmation, preview: map[string]volumePreview{"app-data": {err: errors.New("stale")}}})
			m = next.(Model)
			if !strings.Contains(m.volumeDetails("app-data"), tc.inspectorWant) {
				t.Fatal("stale preview changed inspector")
			}
		})
	}
}

func TestPreviewInterruptsInspectorWithoutInventingEmptyResult(t *testing.T) {
	for _, tc := range []struct {
		name, prior, want string
		cancelPreview     bool
	}{
		{"first discovery", "", "Press v to discover", false},
		{"first discovery and cancel preview", "", "Press v to discover", true},
		{"prior matches", "matches", "previous-reader", false},
		{"prior empty", "empty", "No containers found", false},
		{"prior failure", "failure", "Discovery failed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := volumeModel(t, t.TempDir())
			withStopPreview(t, m, config.Task{Volume: "app-data"})
			inspectorStarted, inspectorCanceled := make(chan struct{}), make(chan struct{})
			releaseInspector, previewStarted, releasePreview := make(chan struct{}), make(chan struct{}), make(chan struct{})
			calls := 0
			m.volumeDiscovery.source = func(ctx context.Context, _ string) ([]volume.Consumer, error) {
				calls++
				if tc.prior != "" && calls == 1 {
					switch tc.prior {
					case "matches":
						return []volume.Consumer{{Name: "previous-reader", ID: "old", State: "running"}}, nil
					case "failure":
						return nil, errors.New("previous failure")
					default:
						return nil, nil
					}
				}
				inspectorCall := 1
				if tc.prior != "" {
					inspectorCall++
				}
				if calls == inspectorCall {
					close(inspectorStarted)
					<-ctx.Done()
					close(inspectorCanceled)
					<-releaseInspector
					// A late success must not replace the retained state.
					return []volume.Consumer{{Name: "stale-reader", ID: "stale", State: "running"}}, nil
				}
				close(previewStarted)
				select {
				case <-releasePreview:
					return []volume.Consumer{{Name: "preview-reader", ID: "preview", State: "running"}}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			defer m.volumeDiscovery.close()
			m, _ = press(m, tea.KeyEnter, 0)
			if tc.prior != "" {
				var cmd tea.Cmd
				m, cmd = press(m, 'v', 0)
				next, _ := m.Update(cmd())
				m = next.(Model)
			}
			m, inspector := press(m, 'v', 0)
			<-inspectorStarted
			if got := m.volumeDetails("app-data"); got != "Discovering containers..." {
				t.Fatalf("pending discovery: %s", got)
			}
			m, preview := press(m, 's', 0)
			<-inspectorCanceled
			close(releaseInspector)
			next, _ := m.Update(inspector())
			m = next.(Model)
			if !m.volumeLoading || m.volumeJobKind != volumeConfirmation {
				t.Fatal("stale inspector result displaced the preview")
			}
			<-previewStarted
			if tc.cancelPreview {
				m, _ = press(m, tea.KeyEscape, 0)
				next, _ = m.Update(preview())
				m = next.(Model)
			} else {
				close(releasePreview)
				next, _ = m.Update(preview())
				m = next.(Model)
				m, _ = press(m, tea.KeyEscape, 0)
			}
			detail := m.volumeDetails("app-data")
			if !strings.Contains(detail, tc.want) || strings.Contains(detail, "stale-reader") || strings.Contains(detail, "preview-reader") {
				t.Fatalf("inspector after interrupted discovery: %s", detail)
			}
			if tc.prior == "" && strings.Contains(detail, "No containers found") {
				t.Fatalf("unknown discovery reported empty: %s", detail)
			}
		})
	}
}

func TestVolumeDiscoveryCancelsOnNavigationAndQuit(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  rune
		mod  tea.KeyMod
	}{
		{"back", tea.KeyEscape, 0},
		{"tab", tea.KeyTab, 0},
		{"help", '?', 0},
		{"quit", 'q', 0},
		{"interrupt", 'c', tea.ModCtrl},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := volumeModel(t, t.TempDir())
			m, _ = press(m, tea.KeyEnter, 0)
			m, _ = press(m, tea.KeyEnter, 0)
			started, stopped := make(chan struct{}), make(chan struct{})
			m.volumeDiscovery.source = func(ctx context.Context, _ string) ([]volume.Consumer, error) {
				close(started)
				<-ctx.Done()
				close(stopped)
				return nil, ctx.Err()
			}
			defer m.volumeDiscovery.close()
			m, cmd := press(m, 'v', 0)
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("discovery did not start")
			}
			m, _ = press(m, tc.key, tc.mod)
			select {
			case <-stopped:
			case <-time.After(5 * time.Second):
				t.Fatal("discovery was not canceled")
			}
			if m.volumeLoading {
				t.Fatal("discovery still shown as loading")
			}
			next, _ := m.Update(cmd())
			if next.(Model).volumeErr != nil {
				t.Fatal("canceled discovery replaced current state")
			}
		})
	}
}

func TestVolumeDiscoveryReplacesPrevious(t *testing.T) {
	m := volumeModel(t, t.TempDir())
	m, _ = press(m, tea.KeyEnter, 0)
	m, _ = press(m, tea.KeyEnter, 0)
	started := make(chan context.Context, 2)
	m.volumeDiscovery.source = func(ctx context.Context, _ string) ([]volume.Consumer, error) {
		started <- ctx
		<-ctx.Done()
		return nil, ctx.Err()
	}
	defer m.volumeDiscovery.close()
	m, first := press(m, 'v', 0)
	var firstCtx context.Context
	select {
	case firstCtx = <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first discovery did not start")
	}
	m, second := press(m, 'v', 0)
	select {
	case <-firstCtx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("first discovery was not canceled")
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("replacement did not start")
	}
	next, _ := m.Update(first())
	m = next.(Model)
	if !m.volumeLoading {
		t.Fatal("stale result stopped replacement")
	}
	m, _ = press(m, 'q', 0)
	_ = second()
}

func TestDockerVolumeLockedExecutionAndHistory(t *testing.T) {
	for _, tc := range []struct {
		name, mode, message string
		outcome             lifecycle.Outcome
		intent, cancel      bool
	}{
		{"success", "success", "SUCCESS", lifecycle.Success, false, false},
		{"normal failure", "failure", "FAILED", lifecycle.Failure, false, false},
		{"removal uncertain", "remove", "FAILED", lifecycle.Failure, true, false},
		{"intent cleanup fails", "clear", "FAILED", lifecycle.Failure, true, false},
		{"creation uncertain", "create", "FAILED", lifecycle.Failure, true, false},
		{"cancel with removal uncertain", "remove", "INTERRUPTED", lifecycle.Interrupted, true, true},
		{"cancel with intent cleanup failure", "clear", "INTERRUPTED", lifecycle.Interrupted, true, true},
		{"cancel with cleanup success", "success", "INTERRUPTED", lifecycle.Interrupted, false, true},
		{"cancel during volume inspection", "inspect", "INTERRUPTED", lifecycle.Interrupted, false, true},
		{"cancel during inspection with intent failure", "inspect-clear", "INTERRUPTED", lifecycle.Interrupted, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			t.Setenv("XDG_RUNTIME_DIR", "")
			t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
			t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
			t.Setenv("DOCKER_HOST", "unix:///test.sock")
			t.Setenv("CAIRN_DOCKER_TRUST_SHARED_PATHS", "1")
			t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
			t.Setenv("TEST_DIR", dir)
			t.Setenv("TEST_MODE", tc.mode)
			script := `#!/bin/sh
printf '%s\n' "$3" >> "$TEST_DIR/calls"
case "$3" in
  volume)
    if [ "$TEST_MODE" = inspect ] || [ "$TEST_MODE" = inspect-clear ]; then
      if [ "$TEST_MODE" = inspect-clear ]; then
        for marker in "$TEST_DIR"/state/cairn-helper-intents/*.intent; do
          rm "$marker" && mkdir "$marker" && touch "$marker/keep" || exit 3
        done
      fi
      echo ready > "$TEST_DIR/ready"
      read line < "$TEST_DIR/release"
    fi
    exit 0 ;;
  create) [ "$TEST_MODE" != create ]; exit $? ;;
  start)
    cat >/dev/null
    echo never-display-this >&2
    echo ready > "$TEST_DIR/ready"
    read line < "$TEST_DIR/release"
    if [ "$TEST_MODE" = failure ]; then exit 2; fi
    exit 0 ;;
  inspect) if [ "$TEST_MODE" = failure ]; then echo "exited 2"; else echo "exited 0"; fi; exit 0 ;;
  rm)
    if [ "$TEST_MODE" = remove ]; then exit 1; fi
    if [ "$TEST_MODE" = clear ]; then
      for marker in "$TEST_DIR"/state/cairn-helper-intents/*.intent; do
        rm "$marker" && mkdir "$marker" && touch "$marker/keep" || exit 3
      done
    fi
    exit 0 ;;
esac
exit 2
`
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(dir, "repo"), 0700); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"ready", "release"} {
				if err := syscall.Mkfifo(filepath.Join(dir, name), 0600); err != nil {
					t.Fatal(err)
				}
			}
			ready, err := os.OpenFile(filepath.Join(dir, "ready"), os.O_RDWR, 0600)
			if err != nil {
				t.Fatal(err)
			}
			defer ready.Close()
			release, err := os.OpenFile(filepath.Join(dir, "release"), os.O_RDWR, 0600)
			if err != nil {
				t.Fatal(err)
			}
			defer release.Close()
			store, err := history.Open()
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			m := volumeModel(t, dir)
			var events []lifecycle.Event
			m.runs.ctx = lifecycle.WithObserver(t.Context(), func(event lifecycle.Event) error {
				events = append(events, event)
				return store.Observe(event)
			})
			m, _ = press(m, 's', 0)
			m, cmd := press(m, 'y', 0)
			if tc.mode != "create" {
				waiting := make(chan error, 1)
				go func() { var b [6]byte; _, err := ready.Read(b[:]); waiting <- err }()
				select {
				case err := <-waiting:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("helper did not start")
				}
				next, nextCmd := m.Update(cmd())
				m, cmd = next.(Model), nextCmd
				if !strings.Contains(m.View().Content, "Docker volume backup started") {
					t.Fatalf("missing progress: %s", m.View().Content)
				}
				if tc.cancel {
					m.runs.cancel()
				} else {
					if _, err := release.WriteString("continue\n"); err != nil {
						t.Fatal(err)
					}
				}
			}
			<-m.runs.done
			taskOutcome := tc.outcome
			if !tc.cancel && (tc.mode == "remove" || tc.mode == "clear") {
				taskOutcome = lifecycle.Success
			}
			foundFinished := false
			for _, event := range events {
				if event.Kind == lifecycle.TaskFinished {
					foundFinished = event.Operation == "docker_volume_backup" && event.Outcome == taskOutcome &&
						strings.Contains(progressMessage(event), "Docker volume backup "+string(taskOutcome))
				}
			}
			if !foundFinished {
				t.Fatalf("missing terminal volume task event: %+v", events)
			}
			var update tea.Msg
			for {
				update = cmd()
				if progress, ok := update.(manualProgressWait); ok {
					cmd = progress.next
					continue
				}
				break
			}
			next, historyCmd := m.Update(update)
			m = next.(Model)
			if !strings.Contains(m.runs.message, tc.message) || (tc.outcome != lifecycle.Success && strings.Contains(m.runs.message, "SUCCESS")) {
				t.Fatalf("completion: %s", m.runs.message)
			}
			if strings.Contains(m.runs.message, "never-display-this") || strings.Contains(m.runs.message, dir) {
				t.Fatalf("private diagnostic exposed: %s", m.runs.message)
			}
			if strings.Contains(m.runs.message, helperRecoveryNotice) != tc.intent {
				t.Fatalf("unexpected recovery guidance: %s", m.runs.message)
			}
			if strings.Contains(m.View().Content, "XDG_STATE_HOME") != tc.intent {
				t.Fatalf("recovery guidance not rendered: %s", m.View().Content)
			}
			if tc.cancel {
				var output bytes.Buffer
				if err := finishManualRunner(&output, m.runs); err != nil {
					t.Fatal(err)
				}
				if strings.Contains(output.String(), helperRecoveryNotice) != tc.intent {
					t.Fatalf("exit guidance: %q", output.String())
				}
			}
			m = finishHistory(t, m, historyCmd)
			if len(m.history.runs) != 1 {
				t.Fatalf("history: %+v", m.history.runs)
			}
			summary := m.history.runs[0].Summary
			if summary.Outcome != tc.outcome || summary.Incomplete || summary.Partial || summary.Cleanup.Success != 0 || summary.Cleanup.Failure != 0 {
				t.Fatalf("history: %+v", summary)
			}
			if taskOutcome == lifecycle.Success && summary.Tasks.Success != 1 || taskOutcome == lifecycle.Failure && summary.Tasks.Failure != 1 || taskOutcome == lifecycle.Interrupted && summary.Tasks.Interrupted != 1 {
				t.Fatalf("task history: %+v", summary.Tasks)
			}
			if tc.mode == "remove" || tc.mode == "clear" {
				if summary.TaskCleanupFailures != 1 {
					t.Fatalf("task cleanup history: %+v", summary)
				}
			}
			m.page = historyPage
			m.refresh()
			m, _ = press(m, tea.KeyEnter, 0)
			contains(t, m, "Recorded outcome: "+string(tc.outcome))
			calls, err := os.ReadFile(filepath.Join(dir, "calls"))
			if err != nil {
				t.Fatal(err)
			}
			want := "volume\ncreate\nstart\ninspect\nrm\n"
			if tc.mode == "create" {
				want = "volume\ncreate\n"
			}
			if strings.HasPrefix(tc.mode, "inspect") {
				want = "volume\n"
			}
			if string(calls) != want {
				t.Fatalf("docker calls: %q", calls)
			}
			intents, err := filepath.Glob(filepath.Join(dir, "state", "cairn-helper-intents", "*.intent"))
			if err != nil || (len(intents) > 0) != tc.intent {
				t.Fatalf("intents %v: %v", intents, err)
			}
			if tc.mode == "remove" && !tc.cancel {
				m.page = workflowsPage
				m, _ = press(m, 's', 0)
				m, retry := press(m, 'y', 0)
				<-m.runs.done
				for {
					update := retry()
					if progress, ok := update.(manualProgressWait); ok {
						retry = progress.next
						continue
					}
					next, _ := m.Update(update)
					m = next.(Model)
					break
				}
				if !strings.Contains(m.runs.message, helperRecoveryNotice) {
					t.Fatalf("retained intent guidance missing: %s", m.runs.message)
				}
				if err := os.Remove(intents[0]); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("private-missing-target", intents[0]); err != nil {
					t.Fatal(err)
				}
				m.page = workflowsPage
				m, _ = press(m, 's', 0)
				m, retry = press(m, 'y', 0)
				<-m.runs.done
				for {
					update := retry()
					if progress, ok := update.(manualProgressWait); ok {
						retry = progress.next
						continue
					}
					next, _ := m.Update(update)
					m = next.(Model)
					break
				}
				if !strings.Contains(m.runs.message, helperRecoveryNotice) || strings.Contains(m.runs.message, "private-missing-target") {
					t.Fatalf("uninspectable intent guidance: %s", m.runs.message)
				}
			}
			m.runs.close()
			m.history.close()
		})
	}
}
