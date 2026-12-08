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
	job  int
	rows []volume.Consumer
	err  error
}

func discoverVolume(parent context.Context, job int, name string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(parent, 15*time.Second)
		defer cancel()
		rows, err := volume.Discover(ctx, name)
		return volumeResult{job, rows, err}
	}
}

func (m Model) volumeDetails(name string) string {
	prompt := "Press v to discover containers. Results are momentary and informational."
	if m.volumeName != name {
		return prompt
	}
	if m.volumeLoading {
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
