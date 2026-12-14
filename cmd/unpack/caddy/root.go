package caddy

import (
	"github.com/spf13/cobra"
	"github.com/svnix-solutions/unpack/cmd/unpack/caddy/cert"
)

func NewRootCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "caddy",
		Short: "Manage Caddy reverse proxy service.",
	}
	cmd.AddCommand(
		cert.NewRootCommand(),
		NewConfigCommand(),
		NewDeployCommand(),
		NewLogsCommand(),
		NewTLSCommand(),
	)
	return cmd
}
