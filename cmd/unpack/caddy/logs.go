package caddy

import (
	"github.com/spf13/cobra"
	"github.com/svnix-solutions/unpack/cmd/unpack/service"
	"github.com/svnix-solutions/unpack/internal/cli"
	"github.com/svnix-solutions/unpack/internal/cli/logs"
)

func NewLogsCommand() *cobra.Command {
	var options logs.Options

	cmd := &cobra.Command{
		Use:     "logs",
		Aliases: []string{"log"},
		Short:   "View caddy logs.",
		Long: `View caddy logs.

This calls "unpack logs caddy", see "unpack logs" for the documention.
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			args = append([]string{"caddy"}, args...)
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			return service.RunLogs(cmd.Context(), uncli, args, options)
		},
	}
	cmd.Flags().AddFlagSet(logs.Flags(&options))
	return cmd
}
