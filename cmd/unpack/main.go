package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/svnix-solutions/unpack/cmd/unpack/alert"
	"github.com/svnix-solutions/unpack/cmd/unpack/caddy"
	cmdcontext "github.com/svnix-solutions/unpack/cmd/unpack/context"
	"github.com/svnix-solutions/unpack/cmd/unpack/dns"
	"github.com/svnix-solutions/unpack/cmd/unpack/hook"
	"github.com/svnix-solutions/unpack/cmd/unpack/image"
	"github.com/svnix-solutions/unpack/cmd/unpack/job"
	cmdmachine "github.com/svnix-solutions/unpack/cmd/unpack/machine"
	"github.com/svnix-solutions/unpack/cmd/unpack/repo"
	"github.com/svnix-solutions/unpack/cmd/unpack/secret"
	"github.com/svnix-solutions/unpack/cmd/unpack/service"
	"github.com/svnix-solutions/unpack/cmd/unpack/snapshot"
	"github.com/svnix-solutions/unpack/cmd/unpack/volume"
	"github.com/svnix-solutions/unpack/cmd/unpack/wg"
	"github.com/svnix-solutions/unpack/internal/cli"
	"github.com/svnix-solutions/unpack/internal/cli/config"
	"github.com/svnix-solutions/unpack/internal/cli/tui"
	"github.com/svnix-solutions/unpack/internal/fs"
	"github.com/svnix-solutions/unpack/internal/log"
	"github.com/svnix-solutions/unpack/internal/machine"
	"github.com/svnix-solutions/unpack/internal/version"
)

type globalOptions struct {
	configPath string
	connect    string
	context    string
}

func main() {
	log.InitLoggerFromEnv()

	opts := globalOptions{}
	cmd := &cobra.Command{
		Use:           "unpack",
		Short:         "A CLI tool for managing Unpack resources such as machines, services, and volumes.",
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			// Shell completion runs through the hidden __complete command which has flag parsing disabled,
			// so the global flags from the completed command line are never parsed. Apply them manually to make
			// completion work with --connect, --context, and --unpack-config.
			if cmd.Name() == cobra.ShellCompRequestCmd {
				applyGlobalFlagsFromCompletionArgs(cmd.Root().PersistentFlags(), os.Args[1:])
			}

			cli.BindEnvToFlag(cmd, "connect", "UNPACK_CONNECT")
			cli.BindEnvToFlag(cmd, "context", "UNPACK_CONTEXT")
			cli.BindEnvToFlag(cmd, "unpack-config", "UNPACK_CONFIG")

			var conn *config.MachineConnection
			if opts.connect != "" {
				if after, ok := strings.CutPrefix(opts.connect, "tcp://"); ok {
					addrPort, err := netip.ParseAddrPort(after)
					if err != nil {
						return fmt.Errorf("parse TCP address: %w", err)
					}
					conn = &config.MachineConnection{
						TCP: &addrPort,
					}
				} else if after, ok := strings.CutPrefix(opts.connect, "ssh+go://"); ok {
					conn = &config.MachineConnection{
						SSHGo: config.SSHDestination(after),
					}
				} else if after, ok := strings.CutPrefix(opts.connect, "ssh+cli://"); ok {
					// Backward-compatible alias for ssh://.
					conn = &config.MachineConnection{
						SSH: config.SSHDestination(after),
					}
				} else if strings.HasPrefix(opts.connect, "unix://") {
					conn = &config.MachineConnection{
						Unix: opts.connect[len("unix://"):],
					}
				} else {
					// Default: system ssh CLI command (no prefix or ssh:// prefix).
					dest := strings.TrimPrefix(opts.connect, "ssh://")
					conn = &config.MachineConnection{
						SSH: config.SSHDestination(dest),
					}
				}
			}

			configPath := fs.ExpandHomeDir(opts.configPath)

			// Make uc connect via the local Unix socket when running on a cluster machine.
			if opts.connect == "" {
				if !fs.Exists(configPath) && fs.Exists(machine.DefaultClusterAPISockPath) {
					conn = &config.MachineConnection{
						Unix: machine.DefaultClusterAPISockPath,
					}
				}
			}

			uncli, err := cli.New(configPath, conn, opts.context)
			if err != nil {
				return fmt.Errorf("initialise CLI: %w", err)
			}
			cmd.SetContext(context.WithValue(cmd.Context(), "cli", uncli))
			return nil
		},
	}

	cmd.PersistentFlags().StringVar(&opts.connect, "connect", "",
		"Connect to a remote cluster machine without using the Unpack configuration file. [$UNPACK_CONNECT]\n"+
			"Format: [ssh://]user@host[:port], ssh+go://user@host[:port], tcp://host:port, or unix:///path/to/uncloud.sock")
	cmd.PersistentFlags().StringVar(&opts.configPath, "unpack-config", "~/.config/unpack/config.yaml",
		"Path to the Unpack configuration file. [$UNPACK_CONFIG]")
	_ = cmd.MarkPersistentFlagFilename("unpack-config", "yaml", "yml")
	cmd.PersistentFlags().StringVarP(&opts.context, "context", "c", "",
		"Name of the cluster context to use (default is the current context). [$UNPACK_CONTEXT]")

	// Set custom help function to show links to docs and Discord only for the root 'uc' command.
	defaultHelpFunc := cmd.HelpFunc()
	cmd.SetHelpFunc(func(c *cobra.Command, args []string) {
		defaultHelpFunc(c, args)
		// Only show links for the root 'uc' command.
		if c.Name() == "unpack" {
			fmt.Fprintln(c.OutOrStdout())
			fmt.Fprintf(c.OutOrStdout(), "Learn more about Unpack:       %s\n",
				tui.URLStyle.Render(version.DocsURL))
		}
	})

	cmd.AddGroup(&cobra.Group{
		ID:    "service",
		Title: "Deploy and manage services:",
	})

	cmd.AddCommand(
		NewBuildCommand(),
		NewDeployCommand(),
		NewImagesCommand(),
		NewPsCommand(),
		NewProxyCommand(),
		caddy.NewRootCommand(),
		cmdcontext.NewRootCommand(),
		dns.NewRootCommand(),
		image.NewRootCommand(),
		cmdmachine.NewRootCommand(),
		service.NewRootCommand(),
		service.NewExecCommand("service"),
		service.NewInspectCommand("service"),
		service.NewListCommand("service"),
		service.NewLogsCommand("service"),
		service.NewRmCommand("service"),
		service.NewRunCommand("service"),
		service.NewScaleCommand("service"),
		service.NewStartCommand("service"),
		service.NewStopCommand("service"),
		snapshot.NewRootCommand(),
		alert.NewRootCommand(),
		secret.NewRootCommand(),
		hook.NewRootCommand(),
		job.NewRootCommand(),
		repo.NewRootCommand(),
		NewVersionCommand(),
		volume.NewRootCommand(),
		wg.NewRootCommand(),
	)

	ctx, stop := notifyInterrupt(context.Background())
	err := cmd.ExecuteContext(ctx)
	interrupted, isInterrupted := errors.AsType[*interruptedError](context.Cause(ctx))
	stop()

	if cancelled, ok := errors.AsType[*cli.CancelledError](err); ok {
		fmt.Fprintln(os.Stderr, cancelled.Error())
		if isInterrupted {
			os.Exit(interrupted.exitCode())
		}
		os.Exit(1)
	}

	if isInterrupted {
		// The error of an interrupted command is most likely a context cancellation or broken connection error
		// that isn't useful to the user.
		slog.Debug("Command interrupted.", "signal", interrupted.signal, "err", err)
		os.Exit(interrupted.exitCode())
	}

	cobra.CheckErr(err)
}

// applyGlobalFlagsFromCompletionArgs parses the global flags from the raw arguments of a __complete command and applies
// the ones found to flags. The trailing word being completed, unknown flags, and positional arguments are ignored.
func applyGlobalFlagsFromCompletionArgs(flags *pflag.FlagSet, args []string) {
	// The shell always passes the word being completed as the last argument, even if it's empty.
	// Exclude it from parsing as its value may not be complete yet.
	if len(args) == 0 {
		return
	}
	args = args[:len(args)-1]

	fset := pflag.NewFlagSet("global", pflag.ContinueOnError)
	fset.ParseErrorsAllowlist.UnknownFlags = true
	fset.String("connect", "", "")
	fset.StringP("context", "c", "", "")
	fset.String("unpack-config", "", "")
	// Parsing an incomplete command line may fail, apply the flags parsed so far anyway.
	_ = fset.Parse(args)

	fset.Visit(func(f *pflag.Flag) {
		// Setting the flag marks it as changed so it takes precedence over environment variables.
		_ = flags.Set(f.Name, f.Value.String())
	})
}
