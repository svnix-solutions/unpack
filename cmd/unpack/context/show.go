package context

import (
	"fmt"

	"github.com/spf13/cobra"
	"github.com/svnix-solutions/unpack/internal/cli"
)

func NewShowCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "show",
		Short: "Show current cluster context.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			return show(uncli)
		},
	}

	return cmd
}

func show(uncli *cli.CLI) error {
	fmt.Println(uncli.ContextOverrideOrCurrent())
	return nil
}
