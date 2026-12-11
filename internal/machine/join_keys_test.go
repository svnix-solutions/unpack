package machine

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/join"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestJoinKeysServerWithoutService(t *testing.T) {
	s := newJoinKeysServer(t.TempDir())
	resp, err := s.ListJoinKeys(context.Background(), &emptypb.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Messages) != 1 || resp.Messages[0].Enabled || len(resp.Messages[0].Keys) != 0 {
		t.Fatalf("ListJoinKeys = %v", resp)
	}
	_, err = s.CreateJoinKey(context.Background(), &pb.CreateJoinKeyRequest{Url: "https://203.0.113.10:8443"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("CreateJoinKey: %v", err)
	}
}

func TestJoinKeysServer(t *testing.T) {
	dir := t.TempDir()
	// The join service creates its certificate on first start; the CLI's key create does too.
	err := join.Run(context.Background(), []string{"key", "create", "--data", dir, "--url", "https://203.0.113.10:8443"})
	if err != nil {
		t.Fatal(err)
	}
	s := newJoinKeysServer(dir)
	ctx := context.Background()

	created, err := s.CreateJoinKey(ctx, &pb.CreateJoinKeyRequest{
		Url: "https://203.0.113.10:8443", Uses: 2, Ttl: durationpb.New(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(created.JoinString, "https://203.0.113.10:8443#") || created.Key.Uses != 2 {
		t.Fatalf("CreateJoinKey = %v", created)
	}
	if d := time.Until(created.Key.Expires.AsTime()); d < 59*time.Minute || d > time.Hour {
		t.Fatalf("expires in %s", d)
	}

	// Defaults: one use, 24 hours.
	def, err := s.CreateJoinKey(ctx, &pb.CreateJoinKeyRequest{Url: "https://203.0.113.10:8443", Name: "node-9"})
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Until(def.Key.Expires.AsTime()); def.Key.Uses != 1 || def.Key.Name != "node-9" || d < 23*time.Hour {
		t.Fatalf("default key %v, expires in %s", def.Key, d)
	}

	_, err = s.CreateJoinKey(ctx, &pb.CreateJoinKeyRequest{Url: "https://203.0.113.10:8443", Name: "node-9", Uses: 3})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("named multi-use key: %v", err)
	}

	list, err := s.ListJoinKeys(ctx, &emptypb.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	if m := list.Messages[0]; !m.Enabled || len(m.Keys) != 3 {
		// 3: the CLI's, and the two above.
		t.Fatalf("ListJoinKeys = %v", list)
	}

	if _, err := s.RevokeJoinKey(ctx, &pb.RevokeJoinKeyRequest{Id: created.Key.Id}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RevokeJoinKey(ctx, &pb.RevokeJoinKeyRequest{Id: created.Key.Id}); status.Code(err) != codes.NotFound {
		t.Fatalf("revoking twice: %v", err)
	}
}
