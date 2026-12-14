package client

import (
	"context"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/pkg/api"
	"google.golang.org/protobuf/types/known/emptypb"
)

var _ api.SecretClient = (*Client)(nil)

// PutSecret creates a cluster secret or replaces its value.
func (cli *Client) PutSecret(ctx context.Context, name string, value []byte) (*pb.SecretInfo, error) {
	return cli.secrets.PutSecret(ctx, &pb.PutSecretRequest{Name: name, Value: value})
}

// DeleteSecret deletes a cluster secret. Without force, it fails while services use it.
func (cli *Client) DeleteSecret(ctx context.Context, name string, force bool) error {
	_, err := cli.secrets.DeleteSecret(ctx, &pb.DeleteSecretRequest{Name: name, Force: force})
	return err
}

// ListSecrets lists the cluster secrets, without their values.
func (cli *Client) ListSecrets(ctx context.Context) (*pb.ListSecretsResponse, error) {
	return cli.secrets.ListSecrets(ctx, &emptypb.Empty{})
}

// SecretRevisions returns the current revision of every cluster secret, by name.
func (cli *Client) SecretRevisions(ctx context.Context) (map[string]string, error) {
	resp, err := cli.ListSecrets(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(resp.Secrets))
	for _, s := range resp.Secrets {
		out[s.Name] = s.Revision
	}
	return out, nil
}
