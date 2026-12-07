package connector

import (
	"context"
	"fmt"

	"github.com/svnix-solutions/unpack/client"
	"golang.org/x/net/proxy"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// UnixConnector establishes a connection to the Unpack API through a Unix domain socket.
type UnixConnector struct {
	socketPath string
}

func NewUnixConnector(socketPath string) *UnixConnector {
	return &UnixConnector{socketPath: socketPath}
}

func (c *UnixConnector) Connect(_ context.Context) (*grpc.ClientConn, error) {
	// gRPC uses "unix:path" syntax for unix sockets.
	target := "unix:" + c.socketPath

	conn, err := client.NewConn(
		target,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultServiceConfig(defaultServiceConfig),
	)
	if err != nil {
		return nil, fmt.Errorf("create Unpack API client: %w", err)
	}
	return conn, nil
}

func (c *UnixConnector) Dialer() (proxy.ContextDialer, error) {
	return nil, fmt.Errorf("proxy connections are not supported over a unix connection")
}

func (c *UnixConnector) Close() error {
	return nil
}
