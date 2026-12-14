// Package secrets stores named cluster secrets, sealed with the cluster key, and serves the Secrets gRPC service.
package secrets

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/machine/sealing"
	"github.com/svnix-solutions/unpack/internal/machine/store"
	"github.com/svnix-solutions/unpack/pkg/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// Namespace is the cluster store namespace of the secrets.
	Namespace = "secrets"
	// valuePrefix starts the key of each secret: value/<name>.
	valuePrefix = "value/"
)

// ErrNotFound is returned when a secret doesn't exist.
var ErrNotFound = errors.New("secret not found")

// Keyspace is the part of the cluster store keyspace the secrets use.
type Keyspace interface {
	Get(ctx context.Context, key string) (store.Record, error)
	Put(ctx context.Context, key string, value []byte) error
	Delete(ctx context.Context, key string, opts store.KeyspaceDeleteOptions) error
	List(ctx context.Context, prefix string, opts store.KeyspaceListOptions) ([]store.Record, error)
}

// Sealer seals secret values. Unlike credentials, secrets are never written unsealed.
type Sealer interface {
	SealRequired(ctx context.Context, record string, plaintext []byte) ([]byte, error)
	Open(record string, value []byte) ([]byte, error)
	Status(ctx context.Context) (sealing.Status, error)
}

// Container is a container that may use secrets.
type Container struct {
	ServiceID   string
	ServiceName string
	Spec        api.ContainerSpec
}

// record is a stored secret.
type record struct {
	// Value is the sealed value.
	Value    string `json:"value"`
	Size     int    `json:"size"`
	Revision string `json:"revision"`
}

// Server stores secrets and serves the Secrets service.
type Server struct {
	pb.UnimplementedSecretsServer

	kv         Keyspace
	sealer     Sealer
	containers func(ctx context.Context) ([]Container, error)
}

// NewServer returns a secrets server. containers lists every container in the cluster.
func NewServer(kv Keyspace, sealer Sealer, containers func(ctx context.Context) ([]Container, error)) *Server {
	return &Server{kv: kv, sealer: sealer, containers: containers}
}

func storeKey(name string) string { return valuePrefix + name }

// sealRecord is the record name a secret's value is sealed for.
func sealRecord(name string) string { return Namespace + "/" + storeKey(name) }

func newRevision() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// PutSecret creates or replaces a secret.
func (s *Server) PutSecret(ctx context.Context, req *pb.PutSecretRequest) (*pb.SecretInfo, error) {
	if err := api.ValidateSecretName(req.Name); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if len(req.Value) > api.MaxSecretSize {
		return nil, status.Errorf(codes.InvalidArgument, "secret %q is %d bytes; the most is %d", req.Name,
			len(req.Value), api.MaxSecretSize)
	}
	sealed, err := s.sealer.SealRequired(ctx, sealRecord(req.Name), req.Value)
	if err != nil {
		if errors.Is(err, sealing.ErrNotReady) {
			return nil, status.Errorf(codes.FailedPrecondition, "can't store secrets yet: %v", err)
		}
		return nil, status.Errorf(codes.Internal, "seal secret: %v", err)
	}
	rev, err := newRevision()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	data, err := json.Marshal(record{Value: string(sealed), Size: len(req.Value), Revision: rev})
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if err = s.kv.Put(ctx, storeKey(req.Name), data); err != nil {
		return nil, status.Errorf(codes.Internal, "store secret: %v", err)
	}
	info := &pb.SecretInfo{Name: req.Name, Size: int64(len(req.Value)), Revision: rev,
		UpdatedAt: timestamppb.New(time.Now())}
	if users, err := s.users(ctx); err == nil {
		info.UsedBy = usersOf(users, req.Name, rev)
	}
	return info, nil
}

// DeleteSecret deletes a secret.
func (s *Server) DeleteSecret(ctx context.Context, req *pb.DeleteSecretRequest) (*emptypb.Empty, error) {
	if err := api.ValidateSecretName(req.Name); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if _, err := s.kv.Get(ctx, storeKey(req.Name)); err != nil {
		if errors.Is(err, store.ErrKeyNotFound) {
			return nil, status.Errorf(codes.NotFound, "secret %q not found", req.Name)
		}
		return nil, status.Errorf(codes.Internal, "get secret: %v", err)
	}
	if !req.Force {
		users, err := s.users(ctx)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "list containers: %v", err)
		}
		if used := usersOf(users, req.Name, ""); len(used) > 0 {
			names := make([]string, 0, len(used))
			for _, u := range used {
				names = append(names, u.ServiceName)
			}
			return nil, status.Errorf(codes.FailedPrecondition,
				"secret %q is used by %s: remove it from them first, or force the delete", req.Name,
				strings.Join(names, ", "))
		}
	}
	if err := s.kv.Delete(ctx, storeKey(req.Name), store.KeyspaceDeleteOptions{}); err != nil {
		return nil, status.Errorf(codes.Internal, "delete secret: %v", err)
	}
	return &emptypb.Empty{}, nil
}

// ListSecrets lists the secrets without their values.
func (s *Server) ListSecrets(ctx context.Context, _ *emptypb.Empty) (*pb.ListSecretsResponse, error) {
	recs, err := s.kv.List(ctx, valuePrefix, store.KeyspaceListOptions{})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list secrets: %v", err)
	}
	users, err := s.users(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list containers: %v", err)
	}
	resp := &pb.ListSecretsResponse{}
	for _, r := range recs {
		var rec record
		if err = json.Unmarshal(r.Value, &rec); err != nil {
			continue
		}
		name := strings.TrimPrefix(r.Key, valuePrefix)
		resp.Secrets = append(resp.Secrets, &pb.SecretInfo{
			Name: name, Size: int64(rec.Size), Revision: rec.Revision, UpdatedAt: timestamppb.New(r.UpdatedAt),
			UsedBy: usersOf(users, name, rec.Revision),
		})
	}
	if st, err := s.sealer.Status(ctx); err == nil {
		resp.Sealing = &pb.SealingStatus{Ready: st.Ready, KeyId: st.KeyID, Waiting: st.Waiting}
	}
	return resp, nil
}

// Value returns a secret's value and revision, for a machine that starts a container.
func (s *Server) Value(ctx context.Context, name string) ([]byte, string, error) {
	r, err := s.kv.Get(ctx, storeKey(name))
	if err != nil {
		if errors.Is(err, store.ErrKeyNotFound) {
			return nil, "", fmt.Errorf("%w: %q", ErrNotFound, name)
		}
		return nil, "", err
	}
	var rec record
	if err = json.Unmarshal(r.Value, &rec); err != nil {
		return nil, "", fmt.Errorf("read secret %q: %w", name, err)
	}
	v, err := s.sealer.Open(sealRecord(name), []byte(rec.Value))
	if err != nil {
		return nil, "", fmt.Errorf("open secret %q: %w", name, err)
	}
	return v, rec.Revision, nil
}

// use is a service's use of a secret: the revisions its containers were deployed with.
type use struct {
	serviceID, serviceName string
	revisions              map[string][]string
}

func (s *Server) users(ctx context.Context) ([]use, error) {
	ctrs, err := s.containers(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*use)
	var order []string
	for _, c := range ctrs {
		names := c.Spec.SecretNames()
		if len(names) == 0 {
			continue
		}
		u, ok := byID[c.ServiceID]
		if !ok {
			u = &use{serviceID: c.ServiceID, serviceName: c.ServiceName, revisions: map[string][]string{}}
			byID[c.ServiceID] = u
			order = append(order, c.ServiceID)
		}
		revs := make(map[string]string, len(c.Spec.Secrets))
		for _, r := range c.Spec.Secrets {
			revs[r.Name] = r.Revision
		}
		for _, n := range names {
			u.revisions[n] = append(u.revisions[n], revs[n])
		}
	}
	out := make([]use, 0, len(order))
	for _, id := range order {
		out = append(out, *byID[id])
	}
	slices.SortFunc(out, func(a, b use) int { return strings.Compare(a.serviceName, b.serviceName) })
	return out, nil
}

// usersOf returns the services that use secret name. With a revision, a service whose containers were deployed with
// another revision needs a redeploy.
func usersOf(users []use, name, revision string) []*pb.SecretUser {
	var out []*pb.SecretUser
	for _, u := range users {
		revs, ok := u.revisions[name]
		if !ok {
			continue
		}
		stale := false
		if revision != "" {
			for _, r := range revs {
				if r != revision {
					stale = true
				}
			}
		}
		out = append(out, &pb.SecretUser{ServiceId: u.serviceID, ServiceName: u.serviceName, NeedsRedeploy: stale})
	}
	return out
}
