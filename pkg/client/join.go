package client

import (
	"context"
	"fmt"
	"strings"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/pkg/api"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
)

// ListJoinKeys asks every machine for the keys of its join service. Machines without the service answer with
// Enabled false; usually one machine runs it. Machines that are down aren't asked: they come back with an Error.
func (cli *Client) ListJoinKeys(ctx context.Context) ([]api.MachineJoinKeys, error) {
	// Only machines that may answer: a down machine's request would wait for its connection to time out.
	machines, err := cli.ListMachines(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("list machines: %w", err)
	}
	var ids []string
	var out []api.MachineJoinKeys
	for _, m := range machines {
		if m.Machine == nil {
			continue
		}
		if m.State == pb.MachineMember_UP || m.State == pb.MachineMember_SUSPECT {
			ids = append(ids, m.Machine.Id)
		} else {
			out = append(out, api.MachineJoinKeys{MachineID: m.Machine.Id, MachineName: m.Machine.Name,
				Error: "the machine is " + strings.ToLower(m.State.String())})
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	resp, err := cli.join.ListJoinKeys(ProxyMachinesContext(ctx, ids), &emptypb.Empty{})
	if err != nil {
		return nil, err
	}
	for _, m := range resp.Messages {
		mk := api.MachineJoinKeys{Enabled: m.Enabled, Keys: make([]api.JoinKey, 0, len(m.Keys))}
		if m.Metadata != nil {
			mk.MachineID, mk.MachineName, mk.Error = m.Metadata.MachineId, m.Metadata.MachineName, m.Metadata.Error
		}
		for _, k := range m.Keys {
			mk.Keys = append(mk.Keys, joinKeyFromProto(k))
		}
		out = append(out, mk)
	}
	return out, nil
}

// CreateJoinKey creates a key in the join service on the machine and returns it with its join string, which is
// shown only here.
func (cli *Client) CreateJoinKey(ctx context.Context, machine string, opts api.JoinKeyOptions) (api.JoinKey, string, error) {
	req := &pb.CreateJoinKeyRequest{Url: opts.URL, Name: opts.Name, Uses: int32(opts.Uses)}
	if opts.TTL > 0 {
		req.Ttl = durationpb.New(opts.TTL)
	}
	resp, err := cli.join.CreateJoinKey(ProxySingleMachineContext(ctx, machine), req)
	if err != nil {
		return api.JoinKey{}, "", err
	}
	return joinKeyFromProto(resp.Key), resp.JoinString, nil
}

// RevokeJoinKey stops new joins with a key of the join service on the machine. Machines that joined with it stay.
func (cli *Client) RevokeJoinKey(ctx context.Context, machine, id string) error {
	_, err := cli.join.RevokeJoinKey(ProxySingleMachineContext(ctx, machine), &pb.RevokeJoinKeyRequest{Id: id})
	return err
}

func joinKeyFromProto(k *pb.JoinKey) api.JoinKey {
	return api.JoinKey{
		ID: k.Id, Name: k.Name, Uses: int(k.Uses), Expires: k.Expires.AsTime(), MachineIDs: k.MachineIds,
	}
}
