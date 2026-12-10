package machine

import (
	"context"
	"errors"
	"time"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/join"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// joinDataDir is the data directory of the join service (unpackd join serve) with its default --data.
const joinDataDir = join.DefaultDir

// joinKeysServer manages the keys of the join service running on this machine, if any.
type joinKeysServer struct {
	pb.UnimplementedJoinServer
	dir string
}

func newJoinKeysServer(dir string) *joinKeysServer { return &joinKeysServer{dir: dir} }

func (s *joinKeysServer) ListJoinKeys(context.Context, *emptypb.Empty) (*pb.ListJoinKeysResponse, error) {
	keys, err := join.ListKeys(s.dir)
	if errors.Is(err, join.ErrNotSetUp) {
		return &pb.ListJoinKeysResponse{Messages: []*pb.MachineJoinKeys{{}}}, nil
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list join keys: %v", err)
	}
	m := &pb.MachineJoinKeys{Enabled: true, Keys: make([]*pb.JoinKey, 0, len(keys))}
	for _, k := range keys {
		m.Keys = append(m.Keys, joinKeyToProto(k))
	}
	return &pb.ListJoinKeysResponse{Messages: []*pb.MachineJoinKeys{m}}, nil
}

func (s *joinKeysServer) CreateJoinKey(_ context.Context, req *pb.CreateJoinKeyRequest) (*pb.CreateJoinKeyResponse, error) {
	o := join.KeyOptions{URL: req.Url, Name: req.Name, Uses: int(req.Uses), TTL: 24 * time.Hour}
	if o.Uses == 0 {
		o.Uses = 1
	}
	if req.Ttl != nil {
		o.TTL = req.Ttl.AsDuration()
	}
	joinString, k, err := join.CreateKey(s.dir, o)
	if err != nil {
		return nil, joinKeyError("create join key", err)
	}
	return &pb.CreateJoinKeyResponse{Key: joinKeyToProto(k), JoinString: joinString}, nil
}

func (s *joinKeysServer) RevokeJoinKey(_ context.Context, req *pb.RevokeJoinKeyRequest) (*emptypb.Empty, error) {
	if err := join.RevokeKey(s.dir, req.Id); err != nil {
		return nil, joinKeyError("revoke join key", err)
	}
	return &emptypb.Empty{}, nil
}

func joinKeyError(op string, err error) error {
	var optErr *join.OptionError
	switch {
	case errors.Is(err, join.ErrNotSetUp):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, join.ErrNoSuchKey):
		return status.Error(codes.NotFound, err.Error())
	case errors.As(err, &optErr):
		return status.Error(codes.InvalidArgument, err.Error())
	}
	return status.Errorf(codes.Internal, "%s: %v", op, err)
}

func joinKeyToProto(k join.Key) *pb.JoinKey {
	return &pb.JoinKey{
		Id:         k.ID,
		Name:       k.Name,
		Uses:       int32(k.Uses),
		Expires:    timestamppb.New(k.Expires),
		MachineIds: k.Machines,
	}
}
