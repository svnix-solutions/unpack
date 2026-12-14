package caddyconfig

import (
	"context"
	"errors"
	"os"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/machine/store"
	"github.com/svnix-solutions/unpack/pkg/api"
)

// Server implements the gRPC Caddy service.
type Server struct {
	pb.UnimplementedCaddyServer
	service *Service
	tls     *TLSStore
	// global returns the caddy service's own Caddy config, empty if it has none.
	global func(ctx context.Context) (string, error)
}

// SetTLS sets where the cluster's TLS settings are, and how to read the caddy service's own Caddy config.
func (s *Server) SetTLS(tls *TLSStore, global func(ctx context.Context) (string, error)) {
	s.tls = tls
	s.global = global
}

func NewServer(service *Service) *Server {
	return &Server{service: service}
}

// GetConfig retrieves the saved Caddy configuration and the latest reconciliation error from the machine.
func (s *Server) GetConfig(ctx context.Context, _ *emptypb.Empty) (*pb.GetCaddyConfigResponse, error) {
	caddyfile, modifiedAt, err := s.service.Caddyfile()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if lastErr := s.service.LastReconciliationError(); lastErr != nil {
				return nil, status.Errorf(codes.NotFound, "%v; last Caddy config load failed: %v", err, lastErr)
			}
			return nil, status.Error(codes.NotFound, err.Error())
		}
		return nil, status.Error(codes.Internal, err.Error())
	}

	recErr := ""
	if lastErr := s.service.LastReconciliationError(); lastErr != nil {
		recErr = lastErr.Error()
	}
	return &pb.GetCaddyConfigResponse{
		Caddyfile:               caddyfile,
		ModifiedAt:              timestamppb.New(modifiedAt),
		LastReconciliationError: recErr,
	}, nil
}

// GetCertificateStatus reports the hostnames this machine's Caddy serves over HTTPS and their certificates.
func (s *Server) GetCertificateStatus(ctx context.Context, _ *emptypb.Empty) (*pb.CertificateStatusResponse, error) {
	hosts, unavailable := s.service.CertificateStatus(ctx)
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	return &pb.CertificateStatusResponse{Messages: []*pb.MachineCertificateStatus{{
		Hostnames:   hosts,
		Unavailable: unavailable,
	}}}, nil
}

// GetTLSSettings returns the cluster's TLS settings and the caddy service's options that override them.
func (s *Server) GetTLSSettings(ctx context.Context, _ *emptypb.Empty) (*pb.CaddyTLSStatus, error) {
	if s.tls == nil {
		return nil, status.Error(codes.Unimplemented, "TLS settings aren't available on this machine")
	}
	settings, err := s.tls.Get(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read TLS settings: %v", err)
	}
	return s.tlsStatus(ctx, settings)
}

// SetTLSSettings validates and stores the cluster's TLS settings. Every machine's controller applies them.
func (s *Server) SetTLSSettings(ctx context.Context, req *pb.CaddyTLSSettings) (*pb.CaddyTLSStatus, error) {
	if s.tls == nil {
		return nil, status.Error(codes.Unimplemented, "TLS settings aren't available on this machine")
	}
	req.Email = strings.TrimSpace(req.Email)
	req.Ca = strings.TrimSpace(req.Ca)
	if err := ValidateTLSSettings(req); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := s.tls.Put(ctx, req); err != nil {
		return nil, status.Errorf(codes.Internal, "store TLS settings: %v", err)
	}
	return s.tlsStatus(ctx, req)
}

func (s *Server) tlsStatus(ctx context.Context, settings *pb.CaddyTLSSettings) (*pb.CaddyTLSStatus, error) {
	out := &pb.CaddyTLSStatus{Settings: settings, Directory: TLSDirectory(settings)}
	if s.global != nil {
		global, err := s.global(ctx)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "read the caddy service's Caddy config: %v", err)
		}
		out.OverriddenBy = IssuerOverrides(global)
	}
	return out, nil
}

// CaddyServiceConfig returns a function that reads the caddy service's own Caddy config from the cluster store: that
// of its newest container.
func CaddyServiceConfig(st *store.Store) func(ctx context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		recs, err := st.ListContainers(ctx, store.ListOptions{
			ServiceIDOrName: store.ServiceIDOrNameOptions{Name: CaddyServiceName},
		})
		if err != nil {
			return "", err
		}
		var newest *api.ServiceContainer
		for _, r := range recs {
			c := r.Container
			if c.IsHook() || c.ServiceName() != CaddyServiceName {
				continue
			}
			if newest == nil || c.CreatedTime().After(newest.CreatedTime()) {
				newest = &c
			}
		}
		if newest == nil {
			return "", nil
		}
		return newest.ServiceSpec.CaddyConfig(), nil
	}
}
