package client

import (
	"context"

	"github.com/svnix-solutions/unpack/pkg/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// GetDomain returns the cluster domain or api.ErrNotFound if none is configured.
func (cli *Client) GetDomain(ctx context.Context) (api.ClusterDomain, error) {
	domain, err := cli.ClusterClient.GetDomain(ctx, nil)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return api.ClusterDomain{}, api.ErrNotFound
		}
		return api.ClusterDomain{}, err
	}

	return api.ClusterDomain{Name: domain.Name, Reserved: domain.GetReserved()}, nil
}
