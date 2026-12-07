package context

import (
	"github.com/spf13/cobra"
	"github.com/svnix-solutions/unpack/internal/cli"
)

func NewRootCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "ctx",
		Aliases: []string{"context"},
		Short:   "Switch between different cluster contexts. Contains subcommands to manage contexts.",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			return selectContext(uncli)
		},
	}

	cmd.AddCommand(
		NewListCommand(),
		NewUseCommand(),
		NewConnectionCommand(),
		NewShowCommand(),
	)

	return cmd
}
