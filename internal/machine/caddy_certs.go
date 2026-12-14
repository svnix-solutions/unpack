package machine

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"strings"

	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/svnix-solutions/unpack/internal/machine/alert"
	"github.com/svnix-solutions/unpack/internal/machine/caddyconfig"
	"github.com/svnix-solutions/unpack/internal/machine/caddystorage"
)

// listCaddyCertificates returns the certificates Caddy can serve, for the certificate expiry alert: those from the CA
// in Caddy's cluster storage, and the uploaded ones.
func listCaddyCertificates(ctx context.Context, storage *caddystorage.Server, uploaded *caddyconfig.CertStore,
) ([]alert.Certificate, error) {
	resp, err := storage.ListCertificates(ctx, &emptypb.Empty{})
	if err != nil {
		return nil, err
	}
	var out []alert.Certificate
	for _, c := range resp.Certificates {
		block, _ := pem.Decode(c.Chain)
		if block == nil {
			continue
		}
		leaf, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			continue
		}
		issuer := leaf.Issuer.CommonName
		if len(leaf.Issuer.Organization) > 0 {
			issuer = leaf.Issuer.Organization[0]
		}
		names := leaf.DNSNames
		if len(names) == 0 {
			names = []string{c.San}
		}
		out = append(out, alert.Certificate{
			Key:       "ca:" + strings.ToLower(c.San) + ":" + leaf.SerialNumber.Text(16),
			Names:     names,
			Issuer:    issuer,
			NotBefore: leaf.NotBefore,
			NotAfter:  leaf.NotAfter,
		})
	}
	if uploaded != nil {
		certs, err := uploaded.List(ctx)
		if err != nil {
			return nil, err
		}
		for _, c := range certs {
			out = append(out, alert.Certificate{
				Key:       "uploaded:" + c.Info.Name,
				Names:     c.Info.Names,
				Uploaded:  c.Info.Name,
				Issuer:    c.Info.Issuer,
				NotBefore: c.Info.NotBefore.AsTime(),
				NotAfter:  c.Info.NotAfter.AsTime(),
			})
		}
	}
	return out, nil
}
