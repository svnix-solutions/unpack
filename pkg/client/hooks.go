package client

import (
	"context"

	"github.com/svnix-solutions/unpack/api/pb"
	"google.golang.org/protobuf/types/known/emptypb"
)

// HookHostname returns the hostname the cluster's webhooks are served on, or "" when none is set.
func (cli *Client) HookHostname(ctx context.Context) (string, error) {
	s, err := cli.hooks.GetHookSettings(ctx, &emptypb.Empty{})
	if err != nil {
		return "", err
	}
	return s.Hostname, nil
}

// SetHookHostname sets the hostname the webhooks are served on, and returns it as stored. "" stops serving them.
func (cli *Client) SetHookHostname(ctx context.Context, hostname string) (string, error) {
	s, err := cli.hooks.SetHookSettings(ctx, &pb.HookSettings{Hostname: hostname})
	if err != nil {
		return "", err
	}
	return s.Hostname, nil
}

// ListHookDeliveries returns the kept webhook deliveries, oldest first: one hook's, or every hook's for "".
func (cli *Client) ListHookDeliveries(ctx context.Context, hook string) ([]*pb.HookDelivery, error) {
	resp, err := cli.hooks.ListHookDeliveries(ctx, &pb.ListHookDeliveriesRequest{Hook: hook})
	if err != nil {
		return nil, err
	}
	return resp.Deliveries, nil
}

// DeleteHookDeliveries deletes kept deliveries once they're handled.
func (cli *Client) DeleteHookDeliveries(ctx context.Context, ids []string) error {
	_, err := cli.hooks.DeleteHookDeliveries(ctx, &pb.DeleteHookDeliveriesRequest{Ids: ids})
	return err
}
