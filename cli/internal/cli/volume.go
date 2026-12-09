package cli

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/Besi97/cairn-backup/cli/internal/config"
	"github.com/Besi97/cairn-backup/cli/internal/volume"
	"github.com/spf13/cobra"
)

func newVolumeCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "volume", Short: "Inspect Docker backup sources"}
	var bindSource string
	consumers := &cobra.Command{
		Use: "consumers [NAME | --bind-source PATH]", Short: "List containers using a Docker backup source",
		Args: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("bind-source") {
				if len(args) != 0 || bindSource == "" || !filepath.IsAbs(bindSource) {
					return errors.New("provide either a volume NAME or --bind-source with an absolute PATH")
				}
				return nil
			}
			if len(args) != 1 || filepath.IsAbs(args[0]) {
				return errors.New("provide a volume NAME or --bind-source PATH")
			}
			return nil
		}, ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(cmd *cobra.Command, args []string) error {
			source := bindSource
			if source == "" {
				source = args[0]
			}
			rows, err := volume.Discover(cmd.Context(), source)
			if err != nil {
				return &exitError{code: exitFailure, err: err}
			}
			for _, row := range rows {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\t%s\n", config.DisplayText(row.Name), config.DisplayText(row.State), row.Mode, config.DisplayText(row.Destination)); err != nil {
					return &exitError{code: exitFailure, err: err}
				}
			}
			return nil
		},
	}
	consumers.Flags().StringVar(&bindSource, "bind-source", "", "Absolute bind-source directory (backups require Docker 25+, API 1.44+, Linux daemon 5.12+)")
	cmd.AddCommand(consumers)
	return cmd
}
