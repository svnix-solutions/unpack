package main

import (
	"errors"
	"flag"

	"github.com/spf13/cobra"
	"github.com/svnix-solutions/unpack/internal/join"
)

func newJoinCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "join COMMAND",
		Short: "Join this machine to a cluster, or run the service that lets machines join.",
		// Package join parses its own flags.
		DisableFlagParsing: true,
		RunE: func(_ *cobra.Command, args []string) error {
			if err := join.Run(args); err != nil && !errors.Is(err, flag.ErrHelp) {
				return err
			}
			return nil
		},
	}
}
