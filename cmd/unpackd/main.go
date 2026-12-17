package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
	"github.com/svnix-solutions/unpack/internal/cli/tui"
	"github.com/svnix-solutions/unpack/internal/daemon"
	"github.com/svnix-solutions/unpack/internal/log"
	"github.com/svnix-solutions/unpack/internal/machine"
	"github.com/svnix-solutions/unpack/internal/machine/upgrade"
	"github.com/svnix-solutions/unpack/internal/metrics"
	"github.com/svnix-solutions/unpack/internal/version"
)

func main() {
	logger := slog.New(log.NewSlogTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: slog.LevelDebug,
	}))
	slog.SetDefault(logger)

	var dataDir, releaseURL string
	cmd := &cobra.Command{
		Use:           "unpackd",
		Short:         "Unpack machine daemon.",
		Long:          "Unpack machine daemon.\n" + tui.URLStyle.Render(version.WebsiteURL),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			d, err := daemon.New(dataDir, releaseURL)
			if err != nil {
				return err
			}
			if err = d.Run(cmd.Context()); err == nil {
				slog.Info("Daemon stopped.")
			}
			return err
		},
	}
	cmd.PersistentFlags().StringVarP(&dataDir, "data-dir", "d", machine.DefaultDataDir,
		"Directory for storing persistent machine state.")
	_ = cmd.MarkFlagDirname("data-dir")
	cmd.Flags().StringVar(&releaseURL, "release-url", upgrade.DefaultReleaseURL,
		"Where upgrades list and download unpackd releases: GitHub's releases, or a mirror laid out like them\n"+
			"(<url>/download/v<version>/<file>, and <url>/releases.json listing them).")

	cmd.AddCommand(newDialStdioCommand())
	cmd.AddCommand(newJoinCommand())
	cmd.AddCommand(newVersionCommand())
	cmd.AddCommand(newUpgradeCommand())

	metrics.Version.WithLabelValues(version.String()).Set(1)

	// ctx is canceled when the daemon command is interrupted.
	ctx, cancel := context.WithCancel(context.Background())

	// Handle interrupt signals and cancel the context.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		sig := <-sigs
		slog.Info("Received signal, stopping daemon.", "signal", sig)
		cancel()
	}()

	cobra.CheckErr(cmd.ExecuteContext(ctx))
}
