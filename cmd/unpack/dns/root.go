package dns

import (
	"github.com/spf13/cobra"
)

func NewRootCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "dns",
		Short: "Manage the cluster domain.",
		Long: "Manage the cluster domain.\n" +
			"DNS records are yours to manage: point a wildcard record at the machines running Caddy.",
	}
	cmd.AddCommand(
		NewShowCommand(),
		NewSetCommand(),
	)
	return cmd
}
