// Package hook is the 'unpack hook' command: webhooks the cluster receives and keeps for a client.
package hook

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"

	"charm.land/lipgloss/v2"
	"github.com/spf13/cobra"
	"github.com/svnix-solutions/unpack/internal/cli"
	"github.com/svnix-solutions/unpack/internal/cli/tui"
	"github.com/svnix-solutions/unpack/internal/machine/hooks"
	"github.com/svnix-solutions/unpack/pkg/client"
)

func NewRootCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "hook",
		Short: "Webhooks the cluster receives, such as git push events, kept for a client to collect.",
		Long: `Webhooks the cluster receives, such as git push events, kept for a client to collect.

A client that the internet can't reach, such as a tool on a laptop or behind NAT, can still get webhooks: once a
hostname is set, every machine's Caddy serves https://<hostname>/<hook>. A machine checks each delivery against the
cluster secret hook/<hook> and keeps it in the cluster store until the client lists and deletes it. Unsigned or
wrongly signed deliveries are refused, and so are deliveries to a hook without a secret.

The sender signs a delivery one of two ways:
  - GitHub, Gitea and Forgejo: a webhook secret, sent as an X-Hub-Signature-256 HMAC of the body;
  - GitLab: a secret token, sent as X-Gitlab-Token.

At most 100 deliveries of 1 MiB each are kept for a hook; further ones are refused until some are collected.

The same hostname serves the boot files of Flatcar installs under /boot/ ('unpack machine code'), so no hook can
be called boot.`,
	}
	cmd.AddCommand(newHostCommand(), newAddCommand(), newListCommand(), newRmCommand())
	return cmd
}

func connect(ctx context.Context, cmd *cobra.Command) (*client.Client, error) {
	uncli := cmd.Context().Value("cli").(*cli.CLI)
	c, err := uncli.ConnectCluster(ctx)
	if err != nil {
		return nil, fmt.Errorf("connect to cluster: %w", err)
	}
	return c, nil
}

func newHostCommand() *cobra.Command {
	var unset bool
	cmd := &cobra.Command{
		Use:   "host [HOSTNAME]",
		Short: "Show or set the hostname the webhooks are served on.",
		Long: `Show or set the hostname the webhooks are served on. It must point at the cluster's machines, like a service's
hostname, and gets a certificate the same way.`,
		Example: "  unpack hook host hooks.example.com",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect(cmd.Context(), cmd)
			if err != nil {
				return err
			}
			defer c.Close()
			if len(args) == 0 && !unset {
				h, err := c.HookHostname(cmd.Context())
				if err != nil {
					return err
				}
				if h == "" {
					fmt.Println("No hostname: the webhooks aren't served. Set one with 'unpack hook host HOSTNAME'.")
				} else {
					fmt.Println(h)
				}
				return nil
			}
			name := ""
			if len(args) == 1 {
				name = args[0]
			}
			h, err := c.SetHookHostname(cmd.Context(), name)
			if err != nil {
				return err
			}
			if h == "" {
				fmt.Println("The webhooks aren't served any more. Deliveries already kept stay.")
			} else {
				fmt.Printf("Webhooks are served on https://%s/<hook>.\n", h)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&unset, "unset", false, "Stop serving the webhooks.")
	return cmd
}

func newAddCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "add NAME",
		Short: "Make a hook with a new random secret, and show its URL and secret to give the sender.",
		Long: `Make a hook with a new random secret, stored as the cluster secret hook/NAME, and show its URL and the secret to
give the sender. The secret isn't shown again. Running it for an existing hook replaces its secret.
'unpack secret rm hook/NAME' removes the hook.`,
		Example: "  unpack hook add shop",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if !hooks.ValidName(name) {
				return fmt.Errorf("%q isn't a hook name: use letters, digits, '.', '_' and '-', and not boot", name)
			}
			c, err := connect(cmd.Context(), cmd)
			if err != nil {
				return err
			}
			defer c.Close()
			b := make([]byte, 24)
			_, _ = rand.Read(b)
			secret := hex.EncodeToString(b)
			if _, err = c.PutSecret(cmd.Context(), hooks.SecretPrefix+name, []byte(secret)); err != nil {
				return err
			}
			h, err := c.HookHostname(cmd.Context())
			if err != nil {
				return err
			}
			if h == "" {
				h = "<hostname>"
				fmt.Fprintln(os.Stderr, "No hostname is set yet: set one with 'unpack hook host HOSTNAME'.")
			}
			fmt.Printf("URL:    https://%s/%s\nSecret: %s\n", h, name, secret)
			return nil
		},
	}
}

func newListCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "ls [HOOK]",
		Aliases: []string{"list"},
		Short:   "List the deliveries waiting to be collected.",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect(cmd.Context(), cmd)
			if err != nil {
				return err
			}
			defer c.Close()
			hook := ""
			if len(args) == 1 {
				hook = args[0]
			}
			ds, err := c.ListHookDeliveries(cmd.Context(), hook)
			if err != nil {
				return err
			}
			if len(ds) == 0 {
				fmt.Println("No deliveries waiting.")
				return nil
			}
			t := tui.NewTable()
			t.Headers("ID", "HOOK", "RECEIVED", "SOURCE", "EVENT", "SIZE")
			for _, d := range ds {
				t.Row(d.Id, d.Hook, d.ReceivedAt.AsTime().Local().Format("2006-01-02 15:04:05"), d.Source, d.Event,
					fmt.Sprintf("%d B", len(d.Body)))
			}
			lipgloss.Println(t)
			return nil
		},
	}
}

func newRmCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "rm ID...",
		Aliases: []string{"remove", "delete"},
		Short:   "Delete waiting deliveries.",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect(cmd.Context(), cmd)
			if err != nil {
				return err
			}
			defer c.Close()
			return c.DeleteHookDeliveries(cmd.Context(), args)
		},
	}
}
