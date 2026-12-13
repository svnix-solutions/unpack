package snapshot

import (
	"errors"
	"fmt"
	"os"
	"time"

	"charm.land/lipgloss/v2"
	"filippo.io/age"
	"github.com/spf13/cobra"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/cli"
	"github.com/svnix-solutions/unpack/internal/cli/tui"
)

func newKeyCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "key",
		Short: "Manage the cluster's snapshot key.",
	}

	var output string
	generate := &cobra.Command{
		Use:   "generate",
		Short: "Make a new key pair: the private key goes to a file, the public key to the cluster.",
		Long: `Make a new key pair: the private key goes to a file, the public key to the cluster.

Keep the file safe and off the cluster: without it no snapshot can be restored. Snapshots taken before a new key
still need the old one.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			if output == "" {
				return errors.New("give the --output file for the private key")
			}
			id, err := age.GenerateX25519Identity()
			if err != nil {
				return err
			}
			f, err := os.OpenFile(output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(f, "# Unpack snapshot key, created %s\n# public key: %s\n%s\n",
				time.Now().UTC().Format(time.RFC3339), id.Recipient(), id)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return err
			}
			c, err := uncli.ConnectCluster(cmd.Context())
			if err != nil {
				return fmt.Errorf("connect to cluster: %w", err)
			}
			defer c.Close()
			if err = c.SetSnapshotPublicKey(cmd.Context(), id.Recipient().String()); err != nil {
				return err
			}
			fmt.Printf("Wrote the private key to %s. The cluster encrypts snapshots to %s.\n", output, id.Recipient())
			return nil
		},
	}
	generate.Flags().StringVarP(&output, "output", "o", "", "File to write the private key to. It must not exist.")

	set := &cobra.Command{
		Use:   "set PUBLIC_KEY",
		Short: "Encrypt snapshots to an age public key (age1...) whose private key you hold.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			c, err := uncli.ConnectCluster(cmd.Context())
			if err != nil {
				return fmt.Errorf("connect to cluster: %w", err)
			}
			defer c.Close()
			return c.SetSnapshotPublicKey(cmd.Context(), args[0])
		},
	}

	show := &cobra.Command{
		Use:   "show",
		Short: "Print the public key snapshots are encrypted to.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			c, err := uncli.ConnectCluster(cmd.Context())
			if err != nil {
				return fmt.Errorf("connect to cluster: %w", err)
			}
			defer c.Close()
			s, err := c.SnapshotSettings(cmd.Context())
			if err != nil {
				return err
			}
			if s.PublicKey == "" {
				return errors.New("no snapshot key yet: make one with 'unpack snapshot key generate'")
			}
			fmt.Println(s.PublicKey)
			return nil
		},
	}
	cmd.AddCommand(generate, set, show)
	return cmd
}

func newTargetCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "target",
		Short: "Manage where snapshots are uploaded.",
	}

	s3 := &pb.S3Target{}
	add := &cobra.Command{
		Use:   "add NAME",
		Short: "Add or replace an S3-compatible target.",
		Long: `Add or replace an S3-compatible target: AWS S3, Cloudflare R2, Backblaze B2, MinIO and others.

The secret is read from the S3_SECRET_ACCESS_KEY environment variable. Leave it unset when replacing a target to
keep its stored secret. Targets are stored in the cluster store, where every machine can read them.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			t := &pb.SnapshotTarget{Name: args[0], Kind: &pb.SnapshotTarget_S3{S3: s3}}
			s3.SecretAccessKey = os.Getenv("S3_SECRET_ACCESS_KEY")
			c, err := uncli.ConnectCluster(cmd.Context())
			if err != nil {
				return fmt.Errorf("connect to cluster: %w", err)
			}
			defer c.Close()
			if err = c.PutSnapshotTarget(cmd.Context(), t); err != nil {
				return err
			}
			fmt.Printf("Target '%s' saved.\n", args[0])
			return nil
		},
	}
	add.Flags().StringVar(&s3.Endpoint, "endpoint", "", "Host and optional port, without https://.")
	add.Flags().StringVar(&s3.Region, "region", "", "Region, when the provider needs one.")
	add.Flags().StringVar(&s3.Bucket, "bucket", "", "Bucket name.")
	add.Flags().StringVar(&s3.Prefix, "prefix", "", "Prefix for every object, such as unpack/prod.")
	add.Flags().StringVar(&s3.AccessKeyId, "access-key-id", "", "Access key ID.")
	add.Flags().BoolVar(&s3.Insecure, "insecure", false, "Use plain HTTP, for a local MinIO.")

	sf := &pb.SFTPTarget{}
	var keyFile string
	addSFTP := &cobra.Command{
		Use:   "add-sftp NAME",
		Short: "Add or replace an SFTP target.",
		Long: `Add or replace an SFTP target: a directory on an SSH server.

A machine connects first, checks the directory can be written, and pins the server's host key: later connections
fail if the server shows another. Give an unencrypted private key with --key-file, or the password in the
SFTP_PASSWORD environment variable. Leave both out when replacing a target to keep its stored credentials.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			if keyFile != "" {
				b, err := os.ReadFile(keyFile)
				if err != nil {
					return fmt.Errorf("read key: %w", err)
				}
				sf.PrivateKey = string(b)
			}
			sf.Password = os.Getenv("SFTP_PASSWORD")
			t := &pb.SnapshotTarget{Name: args[0], Kind: &pb.SnapshotTarget_Sftp{Sftp: sf}}
			c, err := uncli.ConnectCluster(cmd.Context())
			if err != nil {
				return fmt.Errorf("connect to cluster: %w", err)
			}
			defer c.Close()
			test, err := c.TestSnapshotTarget(cmd.Context(), t)
			if err != nil {
				return err
			}
			sf.HostKey = test.HostKey
			if err = c.PutSnapshotTarget(cmd.Context(), t); err != nil {
				return err
			}
			fmt.Printf("Target '%s' saved, with the server's host key pinned: %s\n", args[0], test.HostKeyFingerprint)
			return nil
		},
	}
	addSFTP.Flags().StringVar(&sf.Host, "host", "", "Server name or address.")
	addSFTP.Flags().Uint32Var(&sf.Port, "port", 22, "SSH port.")
	addSFTP.Flags().StringVar(&sf.User, "user", "", "User to log in as.")
	addSFTP.Flags().StringVar(&sf.Path, "path", "", "Directory for the snapshots. Relative paths start at the login directory.")
	addSFTP.Flags().StringVar(&keyFile, "key-file", "", "Unencrypted private key to log in with.")

	ls := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List targets.",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			c, err := uncli.ConnectCluster(cmd.Context())
			if err != nil {
				return fmt.Errorf("connect to cluster: %w", err)
			}
			defer c.Close()
			s, err := c.SnapshotSettings(cmd.Context())
			if err != nil {
				return err
			}
			if len(s.Targets) == 0 {
				fmt.Println("No targets.")
				return nil
			}
			t := tui.NewTable()
			t.Headers("NAME", "TYPE", "WHERE", "PREFIX OR PATH")
			for _, tg := range s.Targets {
				if b := tg.GetS3(); b != nil {
					t.Row(tg.Name, "s3", b.Endpoint+"/"+b.Bucket, b.Prefix)
				}
				if f := tg.GetSftp(); f != nil {
					where := f.User + "@" + f.Host
					if f.Port != 0 && f.Port != 22 {
						where += fmt.Sprintf(":%d", f.Port)
					}
					t.Row(tg.Name, "sftp", where, f.Path)
				}
			}
			lipgloss.Println(t)
			return nil
		},
	}

	rm := &cobra.Command{
		Use:     "rm NAME",
		Aliases: []string{"remove"},
		Short:   "Remove a target. The snapshots on it stay where they are.",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			c, err := uncli.ConnectCluster(cmd.Context())
			if err != nil {
				return fmt.Errorf("connect to cluster: %w", err)
			}
			defer c.Close()
			return c.DeleteSnapshotTarget(cmd.Context(), args[0])
		},
	}
	cmd.AddCommand(add, addSFTP, ls, rm)
	return cmd
}
