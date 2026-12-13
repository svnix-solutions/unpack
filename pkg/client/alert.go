package client

import (
	"context"

	"github.com/svnix-solutions/unpack/api/pb"
	"google.golang.org/protobuf/types/known/emptypb"
)

// AlertSettings returns the cluster's alert rules, with their defaults filled in.
func (cli *Client) AlertSettings(ctx context.Context) (*pb.AlertSettings, error) {
	return cli.alerts.GetSettings(ctx, &emptypb.Empty{})
}

// SetAlertSettings replaces the cluster's alert rules. A rule left out gets its default.
func (cli *Client) SetAlertSettings(ctx context.Context, s *pb.AlertSettings) (*pb.AlertSettings, error) {
	return cli.alerts.SetSettings(ctx, s)
}

// AlertOverrides lists the per-machine and per-service overrides of the alert rules.
func (cli *Client) AlertOverrides(ctx context.Context) (*pb.AlertOverrides, error) {
	return cli.alerts.ListOverrides(ctx, &emptypb.Empty{})
}

// SetMachineAlertOverride sets a machine's own alert limits. One with no rules removes the override.
func (cli *Client) SetMachineAlertOverride(
	ctx context.Context, o *pb.MachineAlertOverride,
) (*pb.MachineAlertOverride, error) {
	return cli.alerts.SetMachineOverride(ctx, o)
}

// SetServiceAlertOverride sets a service's own alert rules. One with no rules removes the override.
func (cli *Client) SetServiceAlertOverride(
	ctx context.Context, o *pb.ServiceAlertOverride,
) (*pb.ServiceAlertOverride, error) {
	return cli.alerts.SetServiceOverride(ctx, o)
}

// ListAlertChannels lists the channels notifications go to, with their secrets.
func (cli *Client) ListAlertChannels(ctx context.Context) ([]*pb.AlertChannel, error) {
	resp, err := cli.alerts.ListChannels(ctx, &emptypb.Empty{})
	if err != nil {
		return nil, err
	}
	return resp.Channels, nil
}

// PutAlertChannel adds a channel, or replaces the one with the same name.
func (cli *Client) PutAlertChannel(ctx context.Context, c *pb.AlertChannel) (*pb.AlertChannel, error) {
	return cli.alerts.PutChannel(ctx, c)
}

// RemoveAlertChannel removes a channel.
func (cli *Client) RemoveAlertChannel(ctx context.Context, name string) error {
	_, err := cli.alerts.RemoveChannel(ctx, &pb.RemoveAlertChannelRequest{Name: name})
	return err
}

// TestAlertChannel sends a test notification through a channel from the machine the client is connected to, without
// storing the channel.
func (cli *Client) TestAlertChannel(ctx context.Context, c *pb.AlertChannel) error {
	_, err := cli.alerts.TestChannel(ctx, c)
	return err
}

// ListAlerts lists alerts: firing ones first, then the rest, newest first.
func (cli *Client) ListAlerts(ctx context.Context, req *pb.ListAlertsRequest) ([]*pb.Alert, error) {
	resp, err := cli.alerts.ListAlerts(ctx, req)
	if err != nil {
		return nil, err
	}
	return resp.Alerts, nil
}

// RaiseAlert records an event, such as a failed deploy or build, and sends it through the channels.
func (cli *Client) RaiseAlert(ctx context.Context, req *pb.RaiseAlertRequest) (*pb.Alert, error) {
	return cli.alerts.RaiseAlert(ctx, req)
}
