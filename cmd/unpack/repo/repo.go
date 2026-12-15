// Package repo is the 'unpack repo' command: reading git repositories on a cluster machine.
package repo

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
	"github.com/svnix-solutions/unpack/internal/cli"
	"github.com/svnix-solutions/unpack/pkg/api"
)

func NewRootCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "repo",
		Short: "Read git repositories on a cluster machine, as builds clone them.",
	}
	cmd.AddCommand(newFetchCommand())
	return cmd
}

type fetchOptions struct {
	machine    string
	ref        string
	sshKey     string
	knownHosts string
	tokenEnv   string
	tokenUser  string
	out        string
	timeout    time.Duration
}

func newFetchCommand() *cobra.Command {
	var opts fetchOptions
	cmd := &cobra.Command{
		Use:   "fetch URL PATH...",
		Short: "Read files from a git repository at a ref, on a cluster machine.",
		Long: `Read files from a git repository at a ref. A cluster machine clones the repository the way builds do, with
the same credentials and host key rules, and removes the clone afterwards. Nothing is checked out on your computer.

With one PATH and no --out, the file is written to standard output. With --out, each file is written under that
directory at its path. The commit is printed to standard error, and so is the server's host key for an ssh repository
when --known-hosts isn't given, to pin it later.

At most 32 files, 1 MiB each and 3 MiB in all. A symlink is followed while it stays in the repository.`,
		Example: `  # The default branch's compose.yaml, over ssh with a deploy key, pinning the server's key.
  unpack repo fetch ssh://git@git.example.com/shop.git compose.yaml -i deploy_key --known-hosts known_hosts

  # Two files at a tag, from a private https repository, into ./fetched.
  GIT_TOKEN=... unpack repo fetch https://github.com/acme/shop.git compose.yaml deploy/compose.prod.yaml \
    --ref v1.2.0 --token-env GIT_TOKEN -o fetched`,
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runFetch(cmd, args[0], args[1:], opts)
		},
	}
	f := cmd.Flags()
	f.StringVarP(&opts.machine, "machine", "m", "",
		"Machine to clone on (name or ID). Default: the one you're connected to.")
	f.StringVar(&opts.ref, "ref", "", "Branch, tag or full commit SHA. Default: the repository's default branch.")
	f.StringVarP(&opts.sshKey, "ssh-key", "i", "", "File with the private key for an ssh repository.")
	f.StringVar(&opts.knownHosts, "known-hosts", "", "File with the trusted host keys of an ssh repository's server.")
	f.StringVar(&opts.tokenEnv, "token-env", "", "Environment variable that holds the token for an https repository.")
	f.StringVar(&opts.tokenUser, "token-user", "", `User name sent with the token. Default: "x-access-token".`)
	f.StringVarP(&opts.out, "out", "o", "", "Directory to write the files to.")
	f.DurationVar(&opts.timeout, "timeout", 0, "How long the clone may take. Default: the machine's, 2 minutes.")
	return cmd
}

func runFetch(cmd *cobra.Command, url string, paths []string, opts fetchOptions) error {
	if opts.out == "" && len(paths) > 1 {
		return errors.New("give --out to fetch more than one file")
	}
	req := api.FetchFilesOptions{RepoURL: url, Ref: opts.ref, Paths: paths, TokenUser: opts.tokenUser,
		Timeout: opts.timeout}
	if opts.sshKey != "" {
		b, err := os.ReadFile(opts.sshKey)
		if err != nil {
			return fmt.Errorf("read the SSH key: %w", err)
		}
		req.SSHKey = string(b)
	}
	if opts.knownHosts != "" {
		b, err := os.ReadFile(opts.knownHosts)
		if err != nil {
			return fmt.Errorf("read the known hosts: %w", err)
		}
		req.KnownHosts = string(b)
	}
	if opts.tokenEnv != "" {
		if req.Token = os.Getenv(opts.tokenEnv); req.Token == "" {
			return fmt.Errorf("the environment variable %s is empty", opts.tokenEnv)
		}
	}

	uncli := cmd.Context().Value("cli").(*cli.CLI)
	c, err := uncli.ConnectCluster(cmd.Context())
	if err != nil {
		return fmt.Errorf("connect to cluster: %w", err)
	}
	defer c.Close()

	got, err := c.FetchFiles(cmd.Context(), opts.machine, req)
	if err != nil {
		return err
	}

	stderr := cmd.ErrOrStderr()
	fmt.Fprintf(stderr, "Commit: %s\n", got.Commit)
	if got.HostKey != "" && opts.knownHosts == "" {
		fmt.Fprintf(stderr, "Host key: %s\n", got.HostKey)
	}
	if opts.out == "" {
		_, err = cmd.OutOrStdout().Write(got.Files[got.Paths[0]])
		return err
	}
	for _, p := range got.Paths {
		if !filepath.IsLocal(filepath.FromSlash(p)) {
			return fmt.Errorf("the machine returned a path outside the directory: %q", p)
		}
		dst := filepath.Join(opts.out, filepath.FromSlash(p))
		if err = os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err = os.WriteFile(dst, got.Files[p], 0o644); err != nil {
			return err
		}
	}
	fmt.Fprintf(stderr, "Wrote %d files to %s\n", len(got.Paths), opts.out)
	return nil
}
