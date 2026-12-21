package machine

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/grpcversion"
	"github.com/svnix-solutions/unpack/internal/machine/constants"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/emptypb"
)

const joinKeysCallTimeout = 10 * time.Second

// joinKeysOn returns the keys of the join service on a machine of the cluster: this one, or another over the
// management network.
func (m *Machine) joinKeysOn(ctx context.Context, machineID string) ([]*pb.JoinKey, error) {
	ctx, cancel := context.WithTimeout(ctx, joinKeysCallTimeout)
	defer cancel()
	var resp *pb.ListJoinKeysResponse
	if machineID == m.state.ID {
		var err error
		if resp, err = m.joinKeys.ListJoinKeys(ctx, &emptypb.Empty{}); err != nil {
			return nil, err
		}
	} else {
		machines, err := m.cluster.ListMachines(ctx, nil)
		if err != nil {
			return nil, fmt.Errorf("list machines: %w", err)
		}
		addr := ""
		for _, mm := range machines.Machines {
			if mm.Machine != nil && mm.Machine.Id == machineID && mm.Machine.Network != nil &&
				mm.Machine.Network.ManagementIp != nil {
				if ip, err := mm.Machine.Network.ManagementIp.ToAddr(); err == nil {
					addr = net.JoinHostPort(ip.String(), strconv.Itoa(constants.UnpackAPIPort))
				}
			}
		}
		if addr == "" {
			return nil, fmt.Errorf("machine %s isn't in the cluster", machineID)
		}
		conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithUnaryInterceptor(grpcversion.ClientUnaryInterceptor))
		if err != nil {
			return nil, err
		}
		defer conn.Close()
		if resp, err = pb.NewJoinClient(conn).ListJoinKeys(ctx, &emptypb.Empty{}); err != nil {
			return nil, err
		}
	}
	if len(resp.Messages) == 0 || !resp.Messages[0].Enabled {
		return nil, fmt.Errorf("the join service isn't set up on machine %s", machineID)
	}
	return resp.Messages[0].Keys, nil
}
