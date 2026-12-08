package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/Besi97/cairn-backup/cli/internal/config"
	"github.com/Besi97/cairn-backup/cli/internal/volume"
)

type volumeResult struct {
	job     int
	kind    volumeJobKind
	rows    []volume.Consumer
	err     error
	preview map[string]volumePreview
}

type volumeJobKind uint8

const (
	volumeInspector volumeJobKind = iota
	volumeConfirmation
)

type volumePreview struct {
	rows []volume.Consumer
	err  error
}

type volumeJob struct {
	cancel context.CancelFunc
	done   chan struct{}
	result chan volumeResult
}

type volumeDiscovery struct {
	ctx    context.Context
	job    *volumeJob
	source func(context.Context, string) ([]volume.Consumer, error)
}

func newVolumeDiscovery() *volumeDiscovery {
	return &volumeDiscovery{ctx: context.Background(), source: volume.Discover}
}

func (d *volumeDiscovery) stop() {
	if d.job != nil {
		d.job.cancel()
	}
}

func (d *volumeDiscovery) close() {
	d.stop()
	if d.job != nil {
		<-d.job.done
	}
}

func (d *volumeDiscovery) start(id int, name string) tea.Cmd {
	previous := d.job
	d.stop()
	ctx, cancel := context.WithTimeout(d.ctx, 15*time.Second)
	job := &volumeJob{cancel: cancel, done: make(chan struct{}), result: make(chan volumeResult, 1)}
	d.job = job
	source := d.source
	go func() {
		defer close(job.done)
		defer cancel()
		if previous != nil {
			<-previous.done
		}
		if ctx.Err() != nil {
			job.result <- volumeResult{job: id, err: ctx.Err()}
			return
		}
		rows, err := source(ctx, name)
		job.result <- volumeResult{job: id, rows: rows, err: err}
	}()
	return func() tea.Msg { return <-job.result }
}

func (d *volumeDiscovery) startPreview(id int, names []string) tea.Cmd {
	previous := d.job
	d.stop()
	ctx, cancel := context.WithTimeout(d.ctx, 15*time.Second)
	job := &volumeJob{cancel: cancel, done: make(chan struct{}), result: make(chan volumeResult, 1)}
	d.job = job
	go func() {
		defer close(job.done)
		defer cancel()
		if previous != nil {
			<-previous.done
		}
		results := make(map[string]volumePreview)
		for _, name := range names {
			if _, ok := results[name]; ok {
				continue
			}
			rows, err := d.source(ctx, name)
			results[name] = volumePreview{rows: rows, err: err}
		}
		job.result <- volumeResult{job: id, kind: volumeConfirmation, preview: results}
	}()
	return func() tea.Msg { return <-job.result }
}

func previewTargets(p volumePreview) string {
	if p.err != nil {
		return "Discovery failed; execution will retry."
	}
	seen := make(map[string]bool)
	var names, paused []string
	for _, row := range p.rows {
		if (row.Running || row.Paused || row.State == "running" || row.State == "paused") && !seen[row.ID] {
			seen[row.ID] = true
			if row.Paused || row.State == "paused" {
				paused = append(paused, config.DisplayText(row.Name))
			} else {
				names = append(names, config.DisplayText(row.Name))
			}
		}
	}
	if len(names) == 0 {
		names = append(names, "none")
	}
	if len(paused) == 0 {
		paused = append(paused, "none")
	}
	return "running candidates: " + strings.Join(names, ", ") + "\nObserved paused in preview: " + strings.Join(paused, ", ")
}

func (m *Model) stopVolume() {
	m.volumeDiscovery.stop()
	if m.volumeLoading {
		m.volumeJob++
		m.volumeLoading = false
		if m.volumeJobKind == volumeInspector {
			m.volumeName = ""
		}
	}
}

func (m Model) volumeDetails(name string) string {
	prompt := "Press v to discover containers. Results are momentary and informational."
	if m.volumeName != name {
		return prompt
	}
	if m.volumeLoading && m.volumeJobKind == volumeInspector {
		return "Discovering containers..."
	}
	if m.volumeErr != nil {
		return "Discovery failed. Check Docker access and the volume name; press v to retry."
	}
	if len(m.volumeRows) == 0 {
		return "No containers found.\n" + prompt
	}
	rows := []string{prompt}
	for _, row := range m.volumeRows {
		rows = append(rows, fmt.Sprintf("%s · %s · %s\n  %s", config.DisplayText(row.Name), config.DisplayText(row.State), row.Mode, config.DisplayText(row.Destination)))
	}
	return strings.Join(rows, "\n\n")
}
