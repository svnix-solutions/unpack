// Package secret is the 'unpack secret' command: named secrets stored in the cluster.
package secret

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/spf13/cobra"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/cli"
	"github.com/svnix-solutions/unpack/internal/cli/tui"
	"github.com/svnix-solutions/unpack/pkg/api"
	"github.com/svnix-solutions/unpack/pkg/client"
)

func NewRootCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "secret",
		Short: "Secrets stored in the cluster, for services to use as files or environment variables.",
		Long: `Secrets stored in the cluster, for services to use as files or environment variables.

Secrets are sealed with the cluster key, which only the machines hold, and no command shows their values. The machine
that starts a container reads the secrets it uses, so containers start again after a restart or a reschedule without
a client. Declare one in a Compose file with 'external: true':

  services:
    web:
      image: app
      secrets: [db_password]           # the file /run/secrets/db_password
      environment:
        API_TOKEN: secret://api_token  # an environment variable
  secrets:
    db_password:
      external: true
      name: shop/db_password           # the stored name, if it differs
    api_token:
      external: true

Changing a secret marks the services that use it as needing a redeploy; nothing restarts by itself.`,
	}
	cmd.AddCommand(newSetCommand(), newListCommand(), newRmCommand())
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

func newSetCommand() *cobra.Command {
	var file string
	cmd := &cobra.Command{
		Use:   "set NAME [-f FILE]",
		Short: "Create a secret, or replace its value. The value is read from standard input or a file.",
		Long: `Create a secret, or replace its value. The value is read from standard input or a file, exactly as it is,
so 'echo' adds a newline: use 'printf' or a file to avoid one.

  printf %s "$DB_PASSWORD" | unpack secret set shop/db_password
  unpack secret set tls/key -f key.pem

A name is 1 to 128 letters, digits, '.', '_', '-' and '/'. The value is at most 64 KiB.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := api.ValidateSecretName(args[0]); err != nil {
				return err
			}
			value, err := readValue(cmd, file)
			if err != nil {
				return err
			}
			c, err := connect(cmd.Context(), cmd)
			if err != nil {
				return err
			}
			defer c.Close()
			info, err := c.PutSecret(cmd.Context(), args[0], value)
			if err != nil {
				return err
			}
			fmt.Printf("Secret %s stored (%d bytes).\n", info.Name, info.Size)
			if stale := needsRedeploy(info.UsedBy); len(stale) > 0 {
				fmt.Printf("Redeploy %s to use the new value.\n", strings.Join(stale, ", "))
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&file, "file", "f", "", "Read the value from this file instead of standard input.")
	return cmd
}

func readValue(cmd *cobra.Command, file string) ([]byte, error) {
	var r io.Reader = cmd.InOrStdin()
	if file != "" {
		f, err := os.Open(file)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		r = f
	} else if f, ok := r.(*os.File); ok {
		if fi, err := f.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
			return nil, errors.New("pipe the value into the command, or give it with --file")
		}
	}
	value, err := io.ReadAll(io.LimitReader(r, api.MaxSecretSize+1))
	if err != nil {
		return nil, fmt.Errorf("read the value: %w", err)
	}
	if len(value) > api.MaxSecretSize {
		return nil, fmt.Errorf("the value is larger than %d bytes", api.MaxSecretSize)
	}
	return value, nil
}

func needsRedeploy(users []*pb.SecretUser) []string {
	var out []string
	for _, u := range users {
		if u.NeedsRedeploy {
			out = append(out, u.ServiceName)
		}
	}
	return out
}

func newListCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List the secrets and the services that use them, without their values.",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := connect(cmd.Context(), cmd)
			if err != nil {
				return err
			}
			defer c.Close()
			resp, err := c.ListSecrets(cmd.Context())
			if err != nil {
				return err
			}
			if s := resp.Sealing; s != nil && !s.Ready {
				if len(s.Waiting) > 0 {
					fmt.Printf("Secrets can't be stored until every machine holds the cluster key. Waiting for: %s.\n\n",
						strings.Join(s.Waiting, ", "))
				}
			}
			if len(resp.Secrets) == 0 {
				fmt.Println("No secrets.")
				return nil
			}
			t := tui.NewTable()
			t.Headers("NAME", "SIZE", "UPDATED", "USED BY")
			for _, s := range resp.Secrets {
				var users []string
				for _, u := range s.UsedBy {
					name := u.ServiceName
					if u.NeedsRedeploy {
						name += " (needs redeploy)"
					}
					users = append(users, name)
				}
				used := strings.Join(users, ", ")
				if used == "" {
					used = "-"
				}
				t.Row(s.Name, fmt.Sprintf("%d B", s.Size), s.UpdatedAt.AsTime().Local().Format("2006-01-02 15:04"), used)
			}
			lipgloss.Println(t)
			return nil
		},
	}
}

func newRmCommand() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:     "rm NAME...",
		Aliases: []string{"remove", "delete"},
		Short:   "Delete secrets. A secret that services use is kept unless --force is given.",
		Long: `Delete secrets. A secret that services use is kept unless --force is given. With --force, their running
containers keep the value they have, but new containers fail to start until the secret is stored again.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect(cmd.Context(), cmd)
			if err != nil {
				return err
			}
			defer c.Close()
			for _, name := range args {
				if err = c.DeleteSecret(cmd.Context(), name, force); err != nil {
					return err
				}
				fmt.Printf("Secret %s deleted.\n", name)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "Delete secrets even if services use them.")
	return cmd
}
