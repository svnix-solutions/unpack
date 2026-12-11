package client

import (
	"context"

	"github.com/svnix-solutions/unpack/api/pb"
	"google.golang.org/protobuf/types/known/emptypb"
)

// CurrentMetrics asks machines for their latest sample of themselves, their filesystems and their containers. Empty
// machines means every machine. A machine that can't answer has only its metadata, with the error.
func (cli *Client) CurrentMetrics(ctx context.Context, machines []string) ([]*pb.MachineCurrentMetrics, error) {
	resp, err := cli.metrics.Current(ProxyMachinesContext(ctx, machines), &emptypb.Empty{})
	if err != nil {
		return nil, err
	}
	return resp.Messages, nil
}

// QueryMetrics asks machines for the history in req. Empty machines means every machine. A machine that can't answer
// has only its metadata, with the error.
func (cli *Client) QueryMetrics(
	ctx context.Context, machines []string, req *pb.QueryMetricsRequest,
) ([]*pb.MachineMetricsSeries, error) {
	resp, err := cli.metrics.Query(ProxyMachinesContext(ctx, machines), req)
	if err != nil {
		return nil, err
	}
	return resp.Messages, nil
}

// MetricsRetention returns how long machines keep metrics.
func (cli *Client) MetricsRetention(ctx context.Context) (*pb.MetricsRetention, error) {
	return cli.metrics.GetRetention(ctx, &emptypb.Empty{})
}

// SetMetricsRetention changes how long every machine keeps metrics. Machines apply it within a minute.
func (cli *Client) SetMetricsRetention(ctx context.Context, r *pb.MetricsRetention) (*pb.MetricsRetention, error) {
	return cli.metrics.SetRetention(ctx, r)
}
