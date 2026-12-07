// Package completion implements completion functions for the uc cli.
package completion

import (
	"context"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/svnix-solutions/unpack/internal/cli"
)

func Services(ctx context.Context, uncli *cli.CLI, args []string, toComplete string) ([]cobra.Completion, cobra.ShellCompDirective) {
	// Disable the connection progress output to not interfere with the shell completion output.
	client, err := uncli.ConnectClusterWithOptions(ctx, cli.ConnectOptions{})
	if err != nil {
		return nil, cobra.ShellCompDirectiveError
	}
	defer client.Close()

	services, err := client.ListServices(ctx)
	if err != nil {
		return nil, cobra.ShellCompDirectiveError
	}
	names := []cobra.Completion{}
	for _, service := range services {
		if slices.Contains(args, service.Name) {
			continue
		}
		if strings.HasPrefix(service.Name, toComplete) {
			names = append(names, service.Name)
		}
	}
	return names, cobra.ShellCompDirectiveNoFileComp
}
