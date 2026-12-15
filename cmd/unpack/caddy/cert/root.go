package cert

import "github.com/spf13/cobra"

func NewRootCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cert",
		Short: "Caddy's certificates: those in cluster storage, those it serves, and uploaded ones.",
	}
	cmd.AddCommand(NewListCommand(), NewStatusCommand(), NewAddCommand(), NewRmCommand(), NewUploadedCommand())
	return cmd
}
