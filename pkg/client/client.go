package client

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/docker/cli/cli/streams"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/machine/docker"
	"github.com/svnix-solutions/unpack/pkg/api"
	distlockgrpc "github.com/svnix-solutions/unpack/pkg/distlock/grpc"
	"golang.org/x/net/proxy"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// Client is a client for the machine API.
type Client struct {
	connector Connector
	conn      *grpc.ClientConn

	// TODO: refactor to not embed MachineClient and instead expose only required methods.
	//  Methods such as Reset or Inspect are ambiguous in the context of a machine+cluster client.
	pb.MachineClient
	pb.ClusterClient
	// Caddy provides Caddy configuration, deployment, and certificate storage operations.
	Caddy *CaddyClient
	// Docker is a namespaced client for the Docker service to distinguish Unpack-specific service container operations
	// from generic Docker operations.
	Docker    *docker.Client
	join      pb.JoinClient
	build     pb.BuildClient
	metrics   pb.MetricsClient
	snapshots pb.SnapshotsClient
	jobs      pb.JobsClient
	alerts    pb.AlertsClient
	secrets   pb.SecretsClient
	hooks     pb.HooksClient
	boot      pb.BootClient
	upgrade   pb.UpgradeClient
	leases    distlockgrpc.LeaseClient
}

var _ api.Client = (*Client)(nil)

// Connector is an interface for establishing a connection to the cluster.
type Connector interface {
	// Connect establishes a gRPC client connection to the machine API.
	Connect(ctx context.Context) (*grpc.ClientConn, error)
	// Dialer returns a proxy dialer for establishing connections within the cluster if supported by the connector.
	Dialer() (proxy.ContextDialer, error)
	Close() error
}

// New creates a new client for the machine API. The connector is used to establish the connection
// either locally or remotely. The client is responsible for closing the connector.
func New(ctx context.Context, connector Connector) (*Client, error) {
	c := &Client{
		connector: connector,
	}
	var err error
	c.conn, err = connector.Connect(ctx)
	if err != nil {
		return nil, fmt.Errorf("connect to machine: %w", err)
	}

	c.MachineClient = pb.NewMachineClient(c.conn)
	c.ClusterClient = pb.NewClusterClient(c.conn)
	c.join = pb.NewJoinClient(c.conn)
	c.build = pb.NewBuildClient(c.conn)
	c.metrics = pb.NewMetricsClient(c.conn)
	c.snapshots = pb.NewSnapshotsClient(c.conn)
	c.jobs = pb.NewJobsClient(c.conn)
	c.alerts = pb.NewAlertsClient(c.conn)
	c.secrets = pb.NewSecretsClient(c.conn)
	c.hooks = pb.NewHooksClient(c.conn)
	c.boot = pb.NewBootClient(c.conn)
	c.upgrade = pb.NewUpgradeClient(c.conn)
	c.Caddy = &CaddyClient{
		Storage: pb.NewCaddyStorageClient(c.conn),
		grpc:    pb.NewCaddyClient(c.conn),
		client:  c,
	}
	c.Docker = docker.NewClient(c.conn)
	c.leases = distlockgrpc.NewLeaseClient(c.conn)

	return c, nil
}

func (cli *Client) Close() error {
	return errors.Join(cli.conn.Close(), cli.connector.Close())
}

// Dialer returns a proxy dialer for establishing connections within the cluster if supported by the connector.
func (cli *Client) Dialer() (proxy.ContextDialer, error) {
	return cli.connector.Dialer()
}

// progressOut returns an output stream for progress writer.
func (cli *Client) progressOut() *streams.Out {
	return streams.NewOut(os.Stdout)
}

// ProxyMachinesContext returns a new context that proxies gRPC requests to the specified machines.
// If namesOrIDs is nil or empty, all machines are included.
// This triggers One2Many proxying, which always injects metadata into the response.
// TODO: validate namesOrIDs can't contain "*" as this is reserved as internal value and may break the caller logic.
func ProxyMachinesContext(ctx context.Context, namesOrIDs []string) context.Context {
	md := outgoingMetadataWithoutProxyTargets(ctx)
	if len(namesOrIDs) == 0 {
		md.Append("machines", "*")
	} else {
		md.Append("machines", namesOrIDs...)
	}

	return metadata.NewOutgoingContext(ctx, md)
}

// ProxySingleMachineContext returns a new context that proxies gRPC requests to a single specified machine.
// This triggers One2One proxying, which does NOT inject metadata into the response.
// Use this for requests that expect a single response message without metadata wrapper.
func ProxySingleMachineContext(ctx context.Context, nameOrID string) context.Context {
	md := outgoingMetadataWithoutProxyTargets(ctx)
	md.Set("machine", nameOrID)
	return metadata.NewOutgoingContext(ctx, md)
}

func outgoingMetadataWithoutProxyTargets(ctx context.Context) metadata.MD {
	md, _ := metadata.FromOutgoingContext(ctx)
	md = md.Copy()
	md.Delete("machine")
	md.Delete("machines")
	return md
}

// ProxyMachinesContext returns a new context that proxies gRPC requests to the specified machines.
func (cli *Client) ProxyMachinesContext(ctx context.Context, namesOrIDs []string) context.Context {
	return ProxyMachinesContext(ctx, namesOrIDs)
}

// ProxySingleMachineContext returns a new context that proxies gRPC requests to a single specified machine.
func (cli *Client) ProxySingleMachineContext(ctx context.Context, nameOrID string) context.Context {
	return ProxySingleMachineContext(ctx, nameOrID)
}
