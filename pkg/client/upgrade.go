package client

import (
	"context"

	"github.com/svnix-solutions/unpack/api/pb"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/emptypb"
)

// ConnectedMachine returns the machine this client is connected through.
func (cli *Client) ConnectedMachine(ctx context.Context) (*pb.MachineInfo, error) {
	return cli.MachineClient.Inspect(metadata.NewOutgoingContext(ctx, outgoingMetadataWithoutProxyTargets(ctx)), &emptypb.Empty{})
}

// ListReleases returns a machine's unpackd version, whether it can upgrade itself, and the releases newer than it.
func (cli *Client) ListReleases(ctx context.Context, machineID string) (*pb.ListReleasesResponse, error) {
	return cli.upgrade.ListReleases(ProxySingleMachineContext(ctx, machineID), &emptypb.Empty{})
}

// UpgradeDaemon starts upgrading a machine's unpackd to version, or to the newest release when version is empty.
func (cli *Client) UpgradeDaemon(ctx context.Context, machineID, version string) (*pb.UpgradeStatus, error) {
	return cli.upgrade.UpgradeDaemon(ProxySingleMachineContext(ctx, machineID),
		&pb.UpgradeDaemonRequest{Version: version})
}

// UpgradeStatus returns the last upgrade of a machine's unpackd.
func (cli *Client) UpgradeStatus(ctx context.Context, machineID string) (*pb.UpgradeStatus, error) {
	return cli.upgrade.GetUpgradeStatus(ProxySingleMachineContext(ctx, machineID), &emptypb.Empty{})
}
