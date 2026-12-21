package machine

import (
	"github.com/spf13/cobra"
)

func NewRootCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "machine",
		Aliases: []string{"m"},
		Short:   "Manage machines in the cluster.",
	}
	cmd.AddCommand(
		NewAddCommand(),
		NewCodeCommand(),
		NewDrainCommand(),
		NewInitCommand(),
		NewInstallerImageCommand(),
		NewListCommand(),
		NewLogsCommand(),
		NewRenameCommand(),
		NewResumeCommand(),
		NewRmCommand(),
		NewRTTCommand(),
		NewUpdateCommand(),
		NewUpgradeCommand(),
	)
	return cmd
}
