package completion

import (
	"context"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/svnix-solutions/unpack/internal/cli"
	"github.com/svnix-solutions/unpack/pkg/api"
)

func Volumes(ctx context.Context, uncli *cli.CLI, args []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
	// Disable the connection progress output to not interfere with the shell completion output.
	client, err := uncli.ConnectClusterWithOptions(ctx, cli.ConnectOptions{})
	if err != nil {
		return nil, cobra.ShellCompDirectiveError
	}
	defer client.Close()

	volumes, err := client.ListVolumes(ctx, &api.VolumeFilter{})
	if err != nil {
		return nil, cobra.ShellCompDirectiveError
	}
	names := []cobra.Completion{}
	for _, volume := range volumes {
		if slices.Contains(args, volume.Volume.Name) {
			continue
		}
		if strings.HasPrefix(volume.Volume.Name, toComplete) {
			names = append(names, volume.Volume.Name)
		}
	}
	return names, cobra.ShellCompDirectiveNoFileComp
}
