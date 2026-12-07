package main

import (
	"strings"

	"github.com/spf13/cobra"
	"github.com/svnix-solutions/unpack/cmd/unpack/image"
)

// NewImagesCommand returns the 'image ls' command modified to work as 'images'.
func NewImagesCommand() *cobra.Command {
	listCmd := image.NewListCommand()
	listCmd.Use = "images [IMAGE]"
	// Remove 'list' alias since this command is already an alias.
	listCmd.Aliases = nil
	listCmd.Example = strings.ReplaceAll(listCmd.Example, "unpack image ls", "unpack images")

	return listCmd
}
