package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/miekg/dns"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/internal/machine/store"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

// uncloudDNSKey stores the cluster domain.
const uncloudDNSKey = "uncloud_dns"

type uncloudDNSDomain struct {
	Name string
}

func (c *Cluster) GetDomain(ctx context.Context, _ *emptypb.Empty) (*pb.Domain, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}

	domain, err := c.storedDomain(ctx)
	if err != nil {
		return nil, err
	}

	return &pb.Domain{Name: domain.Name, Reserved: proto.Bool(false)}, nil
}

func (c *Cluster) storedDomain(ctx context.Context) (uncloudDNSDomain, error) {
	var domain uncloudDNSDomain
	var domainJSON []byte

	if err := c.store.Get(ctx, uncloudDNSKey, &domainJSON); err != nil {
		if errors.Is(err, store.ErrKeyNotFound) {
			return domain, status.Errorf(codes.NotFound, "domain not found")
		}
		return domain, status.Errorf(codes.Internal, "get domain from store: %v", err)
	}

	if err := json.Unmarshal(domainJSON, &domain); err != nil {
		return domain, status.Errorf(codes.Internal, "unmarshal domain: %v", err)
	}

	return domain, nil
}

func (c *Cluster) SetDomain(ctx context.Context, req *pb.SetDomainRequest) (*emptypb.Empty, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}

	name := req.GetName()
	if name != "" {
		if labels, ok := dns.IsDomainName(name); !ok || labels < 2 {
			return nil, status.Errorf(codes.InvalidArgument,
				"invalid cluster domain '%s': must be a valid domain name with at least two labels", name)
		}
	}
	name = strings.ToLower(strings.TrimSuffix(name, "."))

	_, err := c.storedDomain(ctx)
	if err != nil && status.Code(err) != codes.NotFound {
		return nil, err
	}
	if name == "" {
		if err == nil {
			if err := c.store.Delete(ctx, uncloudDNSKey); err != nil {
				return nil, status.Errorf(codes.Internal, "unset cluster domain: %v", err)
			}
		}
		return &emptypb.Empty{}, nil
	}
	if err == nil {
		return nil, status.Error(codes.AlreadyExists, "cluster domain already configured")
	}

	domain := uncloudDNSDomain{Name: name}
	domainJSON, err := json.Marshal(domain)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "marshal set domain for store: %v", err)
	}
	if err = c.store.Put(ctx, uncloudDNSKey, domainJSON); err != nil {
		return nil, status.Errorf(codes.Internal, "store set domain: %v", err)
	}

	return &emptypb.Empty{}, nil
}
