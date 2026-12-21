package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Masterminds/semver"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/pkg/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
)

// JoinServicePort is the join service's default port, used to guess its address.
const JoinServicePort = 8443

// InstallCodeOptions are the options of a new install code.
type InstallCodeOptions struct {
	// JoinMachine names the machine (name or ID) whose join service makes the key. Empty: the only machine that
	// runs one.
	JoinMachine string
	// JoinURL is the join service's address the new machines use. Empty: guessed from JoinMachine's public IP, or
	// its first WireGuard endpoint, on JoinServicePort.
	JoinURL string
	// Name of the machine, only for one use.
	Name string
	// Uses is how many machines may install with the code. 0 means 1.
	Uses int
	// TTL is how long the code works. 0 means 24 hours.
	TTL time.Duration
	// Cluster is the name the installer shows.
	Cluster string
	// Channel is Flatcar's channel. Empty: stable.
	Channel string
	// Version of unpackd to install. Empty: the newest version the cluster's machines run.
	Version       string
	SSHKey        string
	Ingress       bool
	Disk          string
	Wipe          bool
	MergeIgnition []byte
}

// CreatedInstallCode is a new install code, with the code itself, which is shown only here.
type CreatedInstallCode struct {
	Code  *pb.InstallCode
	Value string
	// Hostname serves the boot files.
	Hostname string
}

// ClusterVersion returns the newest unpackd version among the machines.
func ClusterVersion(machines api.MachineMembersList) (string, error) {
	var newest *semver.Version
	for _, m := range machines {
		if m.Machine == nil {
			continue
		}
		v, err := semver.NewVersion(m.Machine.DaemonVersion)
		if err != nil || v.Prerelease() != "" {
			continue
		}
		if newest == nil || v.GreaterThan(newest) {
			newest = v
		}
	}
	if newest == nil {
		return "", status.Error(codes.FailedPrecondition,
			"no machine runs a released unpackd version: give the version to install")
	}
	return newest.String(), nil
}

// GuessJoinURL returns the join service's likely address on a machine: its public IP, else its first WireGuard
// endpoint, on JoinServicePort.
func GuessJoinURL(m *pb.MachineInfo) string {
	if m == nil {
		return ""
	}
	if m.PublicIp != nil {
		if ip, err := m.PublicIp.ToAddr(); err == nil && ip.IsValid() {
			return "https://" + net.JoinHostPort(ip.String(), strconv.Itoa(JoinServicePort))
		}
	}
	if m.Network != nil {
		for _, e := range m.Network.Endpoints {
			if e == nil {
				continue
			}
			if ap, err := e.ToAddrPort(); err == nil {
				return "https://" + net.JoinHostPort(ap.Addr().String(), strconv.Itoa(JoinServicePort))
			}
		}
	}
	return ""
}

// CreateInstallCode makes a join key on a machine running the join service, then an install code for it. If the code
// can't be made, the key is revoked.
func (cli *Client) CreateInstallCode(ctx context.Context, opts InstallCodeOptions) (*CreatedInstallCode, error) {
	machines, err := cli.ListMachines(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("list machines: %w", err)
	}
	version := opts.Version
	if version == "" {
		if version, err = ClusterVersion(machines); err != nil {
			return nil, err
		}
	}

	services, err := cli.ListJoinKeys(ctx)
	if err != nil {
		return nil, fmt.Errorf("list the join services: %w", err)
	}
	var enabled []string
	for _, s := range services {
		if s.Enabled {
			enabled = append(enabled, s.MachineID)
		}
	}
	var join *pb.MachineInfo
	switch {
	case opts.JoinMachine != "":
		for _, m := range machines {
			if m.Machine != nil && (m.Machine.Id == opts.JoinMachine || m.Machine.Name == opts.JoinMachine) {
				join = m.Machine
			}
		}
		if join == nil {
			return nil, status.Errorf(codes.InvalidArgument, "no machine %q in the cluster", opts.JoinMachine)
		}
		if !slices.Contains(enabled, join.Id) {
			return nil, status.Errorf(codes.FailedPrecondition, "machine %s doesn't run the join service", join.Name)
		}
	case len(enabled) == 0:
		return nil, status.Error(codes.FailedPrecondition, "no machine runs the join service: set it up on a "+
			"machine first (unpack-join-server.service)")
	case len(enabled) > 1:
		return nil, status.Error(codes.InvalidArgument, "several machines run the join service: choose one")
	default:
		for _, m := range machines {
			if m.Machine != nil && m.Machine.Id == enabled[0] {
				join = m.Machine
			}
		}
		if join == nil {
			return nil, fmt.Errorf("the join service's machine %s isn't in the cluster", enabled[0])
		}
	}
	url := opts.JoinURL
	if url == "" {
		if url = GuessJoinURL(join); url == "" {
			return nil, status.Errorf(codes.InvalidArgument, "can't guess the join service's address on %s: give it",
				join.Name)
		}
	}

	key, joinString, err := cli.CreateJoinKey(ctx, join.Id, api.JoinKeyOptions{
		URL: url, Name: opts.Name, Uses: opts.Uses, TTL: opts.TTL,
	})
	if err != nil {
		return nil, fmt.Errorf("create a join key on %s: %w", join.Name, err)
	}
	req := &pb.CreateInstallCodeRequest{
		JoinString: joinString, JoinMachineId: join.Id, JoinKeyId: key.ID, Name: opts.Name,
		Uses: int32(opts.Uses), Cluster: opts.Cluster, Channel: opts.Channel, Version: version,
		SshKey: strings.TrimSpace(opts.SSHKey), Ingress: opts.Ingress, Disk: opts.Disk, Wipe: opts.Wipe,
		MergeIgnition: opts.MergeIgnition,
	}
	if opts.TTL > 0 {
		req.Ttl = durationpb.New(opts.TTL)
	}
	resp, err := cli.boot.CreateInstallCode(ctx, req)
	if err != nil {
		if rerr := cli.RevokeJoinKey(context.WithoutCancel(ctx), join.Id, key.ID); rerr != nil {
			err = errors.Join(err, fmt.Errorf("revoke the join key %s on %s: %w", key.ID, join.Name, rerr))
		}
		return nil, err
	}
	return &CreatedInstallCode{Code: resp.Code, Value: resp.Value, Hostname: resp.Hostname}, nil
}

// ListInstallCodes returns the install codes, newest first, with their states.
func (cli *Client) ListInstallCodes(ctx context.Context) ([]*pb.InstallCode, error) {
	resp, err := cli.boot.ListInstallCodes(ctx, &emptypb.Empty{})
	if err != nil {
		return nil, err
	}
	return resp.Codes, nil
}

// DeleteInstallCode deletes an install code and revokes its join key. Machines that joined with it stay.
func (cli *Client) DeleteInstallCode(ctx context.Context, id string) error {
	list, err := cli.ListInstallCodes(ctx)
	if err != nil {
		return err
	}
	var code *pb.InstallCode
	for _, c := range list {
		if c.Id == id {
			code = c
		}
	}
	if code == nil {
		return status.Errorf(codes.NotFound, "no install code %q", id)
	}
	if _, err = cli.boot.DeleteInstallCode(ctx, &pb.DeleteInstallCodeRequest{Id: id}); err != nil {
		return err
	}
	err = cli.RevokeJoinKey(ctx, code.JoinMachineId, code.JoinKeyId)
	if err != nil && status.Code(err) != codes.NotFound {
		return fmt.Errorf("deleted the code, but couldn't revoke its join key %s: %w", code.JoinKeyId, err)
	}
	return nil
}
