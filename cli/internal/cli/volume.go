package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/Besi97/cairn-backup/cli/internal/config"
	"github.com/Besi97/cairn-backup/cli/internal/volume"
	"github.com/spf13/cobra"
)

func newVolumeCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "volume", Short: "Inspect Docker named volumes"}
	cmd.AddCommand(&cobra.Command{
		Use: "consumers NAME", Short: "List containers using a Docker volume",
		Args: cobra.ExactArgs(1), ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(cmd *cobra.Command, args []string) error {
			rows, err := volume.Discover(cmd.Context(), args[0])
			if err != nil {
				var dockerErr *volume.DockerError
				if errors.As(err, &dockerErr) && strings.TrimSpace(dockerErr.Stderr) != "" {
					err = fmt.Errorf("%w: %s", err, config.DisplayText(dockerErr.Stderr))
				}
				return &exitError{code: exitFailure, err: err}
			}
			for _, row := range rows {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\t%s\n", config.DisplayText(row.Name), config.DisplayText(row.State), row.Mode, config.DisplayText(row.Destination)); err != nil {
					return &exitError{code: exitFailure, err: err}
				}
			}
			return nil
		},
	})
	return cmd
}
