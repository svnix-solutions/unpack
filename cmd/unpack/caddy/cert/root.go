package cert

import "github.com/spf13/cobra"

func NewRootCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cert",
		Short: "Inspect Caddy's certificates: those in cluster storage and those it serves.",
	}
	cmd.AddCommand(NewListCommand(), NewStatusCommand())
	return cmd
}
