package caddyconfig

import (
	"context"
	"errors"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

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
	// certs has the uploaded certificates. sealReady fails while some machines don't hold the cluster key, which
	// must seal their keys. secretValue reads a cluster secret, to check the DNS provider's credentials exist.
	certs       *CertStore
	sealReady   func(ctx context.Context) error
	secretValue func(ctx context.Context, name string) ([]byte, string, error)
}

// SetCertificates sets where uploaded certificates are, how to tell they can be sealed, and how to read secrets.
func (s *Server) SetCertificates(certs *CertStore, sealReady func(ctx context.Context) error,
	secretValue func(ctx context.Context, name string) ([]byte, string, error),
) {
	s.certs = certs
	s.sealReady = sealReady
	s.secretValue = secretValue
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
	if s.certs != nil && len(hosts) > 0 {
		if certs, err := s.certs.List(ctx); err == nil {
			now := time.Now()
			for _, h := range hosts {
				if c := certForHost(certs, h.Hostname, now); c != nil {
					h.Uploaded = c.Info.Name
				}
			}
		}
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
	if req.Dns != nil && req.Dns.Provider == "" && len(req.Dns.Secrets) == 0 && len(req.Dns.Options) == 0 {
		req.Dns = nil
	}
	if err := ValidateTLSSettings(req); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if usesDNS(req) {
		if s.secretValue != nil {
			for _, param := range slices.Sorted(maps.Keys(req.Dns.Secrets)) {
				name := req.Dns.Secrets[param]
				if _, _, err := s.secretValue(ctx, name); err != nil {
					if status.Code(err) == codes.NotFound || errors.Is(err, store.ErrKeyNotFound) {
						return nil, status.Errorf(codes.InvalidArgument,
							"the secret %s for %s isn't stored: add it first", name, param)
					}
					return nil, status.Errorf(codes.Internal, "read the secret %s: %v", name, err)
				}
			}
		}
		if providers, known := s.service.DNSProviders(ctx); known && !slices.Contains(providers, req.Dns.Provider) {
			return nil, status.Errorf(codes.FailedPrecondition, "the running Caddy has no %s DNS provider: build "+
				"Caddy from svnix-solutions/unpack-apps (caddy/) with DNS_PROVIDERS including %s, and deploy it",
				req.Dns.Provider, req.Dns.Provider)
		}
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
	out.DnsProviders, out.DnsProvidersKnown = s.service.DNSProviders(ctx)
	return out, nil
}

// ListUploadedCertificates returns the uploaded certificates without their keys.
func (s *Server) ListUploadedCertificates(ctx context.Context, _ *emptypb.Empty) (*pb.ListUploadedCertificatesResponse, error) {
	if s.certs == nil {
		return nil, status.Error(codes.Unimplemented, "uploaded certificates aren't available on this machine")
	}
	certs, err := s.certs.List(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list uploaded certificates: %v", err)
	}
	out := &pb.ListUploadedCertificatesResponse{Certificates: make([]*pb.UploadedCertificate, len(certs))}
	for i, c := range certs {
		out.Certificates[i] = c.Info
	}
	return out, nil
}

// PutUploadedCertificate checks and stores a certificate with its key, sealed with the cluster key.
func (s *Server) PutUploadedCertificate(ctx context.Context, req *pb.PutUploadedCertificateRequest) (*pb.UploadedCertificate, error) {
	if s.certs == nil {
		return nil, status.Error(codes.Unimplemented, "uploaded certificates aren't available on this machine")
	}
	if _, err := ParseUploadedCert(req.Name, req.Chain, req.Key); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if s.sealReady != nil {
		if err := s.sealReady(ctx); err != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "can't store certificate keys yet: %v", err)
		}
	}
	info, err := s.certs.Put(ctx, req.Name, req.Chain, req.Key, time.Now())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "store the certificate: %v", err)
	}
	return info, nil
}

// RemoveUploadedCertificate removes an uploaded certificate.
func (s *Server) RemoveUploadedCertificate(ctx context.Context, req *pb.RemoveUploadedCertificateRequest) (*emptypb.Empty, error) {
	if s.certs == nil {
		return nil, status.Error(codes.Unimplemented, "uploaded certificates aren't available on this machine")
	}
	if err := s.certs.Remove(ctx, req.Name); err != nil {
		if errors.Is(err, store.ErrKeyNotFound) {
			return nil, status.Errorf(codes.NotFound, "no uploaded certificate %q", req.Name)
		}
		return nil, status.Errorf(codes.Internal, "remove the certificate: %v", err)
	}
	return &emptypb.Empty{}, nil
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
