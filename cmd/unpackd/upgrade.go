package main

import (
	"context"
	"fmt"
	"time"

	"github.com/spf13/cobra"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/grpcversion"
	"github.com/svnix-solutions/unpack/internal/machine"
	"github.com/svnix-solutions/unpack/internal/machine/upgrade"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/emptypb"
)

// newUpgradeCommand holds the step of an upgrade that runs outside the daemon. The daemon starts it; it isn't for
// people to run.
func newUpgradeCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:    "upgrade",
		Short:  "Steps of an unpackd upgrade. Use 'unpack machine upgrade' to upgrade.",
		Hidden: true,
	}

	var a upgrade.Applier
	var sock string
	apply := &cobra.Command{
		Use:   "apply",
		Short: "Replace unpackd with the downloaded release and restart it, rolling back if it doesn't come up.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a.Restart = upgrade.SystemctlRestart
			a.MainPID = upgrade.SystemctlMainPID
			a.Refresh = upgrade.SystemdSysextRefresh
			a.RunningVersion = func(ctx context.Context) (string, error) { return runningVersion(ctx, sock) }
			a.Timeout = 90 * time.Second
			a.Stable = 5 * time.Second
			return a.Run(cmd.Context())
		},
	}
	f := apply.Flags()
	f.StringVar(&a.Dir, "dir", "", "Directory with the new and the old binary and the status.")
	f.StringVar(&a.Unit, "unit", "unpack.service", "systemd unit running unpackd.")
	f.StringVar(&a.Target, "target", "", "Path of the unpackd binary the unit runs.")
	f.StringVar(&a.From, "from", "", "Version running now.")
	f.StringVar(&a.To, "to", "", "Version to upgrade to.")
	f.StringVar(&a.Sysext, "sysext", "", "System extension link of unpackd's image, on Flatcar.")
	f.StringVar(&a.Image, "image", "", "File name of the new system extension image, with --sysext.")
	f.StringVar(&sock, "socket", machine.DefaultClusterAPISockPath, "unpackd's API socket.")
	for _, name := range []string{"dir", "target", "from", "to"} {
		_ = apply.MarkFlagRequired(name)
	}
	cmd.AddCommand(apply)
	return cmd
}

// runningVersion asks the unpackd listening on sock its version.
func runningVersion(ctx context.Context, sock string) (string, error) {
	conn, err := grpc.NewClient("unix:"+sock, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithUnaryInterceptor(grpcversion.ClientUnaryInterceptor))
	if err != nil {
		return "", err
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	info, err := pb.NewMachineClient(conn).Inspect(ctx, &emptypb.Empty{})
	if err != nil {
		return "", fmt.Errorf("ask unpackd its version: %w", err)
	}
	return info.DaemonVersion, nil
}
