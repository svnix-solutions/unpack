package caddyconfig

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/machine/store"
)

const (
	// CertsNamespace is where uploaded certificates live in the cluster store, sealed with the cluster key.
	CertsNamespace = "caddy-certs"

	// certsDir is the directory, in the Caddy config directory, with the uploaded certificates: NAME.crt and NAME.key.
	certsDir = "certs"
	// certsContainerDir is where the Caddy container sees certsDir.
	certsContainerDir = "/etc/caddy/" + certsDir

	maxCertPEMLen = 64 << 10
)

var certNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// storedCert is an uploaded certificate's record.
type storedCert struct {
	Chain     string    `json:"chain"`
	Key       string    `json:"key"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// UploadedCert is an uploaded certificate with what machines need to serve it.
type UploadedCert struct {
	Info  *pb.UploadedCertificate
	Chain string
	Key   string
	// Revision changes whenever the certificate is replaced.
	Revision string
}

// ParseUploadedCert checks a certificate chain and its key: PEM certificates only, the leaf first, a private key
// that matches it. It returns the certificate's details.
func ParseUploadedCert(name, chain, key string) (*pb.UploadedCertificate, error) {
	if !certNamePattern.MatchString(name) {
		return nil, fmt.Errorf("name %q must be 1 to 63 lowercase letters, digits and '-', starting with a letter or "+
			"digit", name)
	}
	if len(chain) > maxCertPEMLen || len(key) > maxCertPEMLen {
		return nil, fmt.Errorf("the chain and the key are at most %d KiB each", maxCertPEMLen>>10)
	}
	if err := checkPEMCertificates(chain); err != nil {
		return nil, fmt.Errorf("certificate chain: %w", err)
	}
	block, rest := pem.Decode([]byte(key))
	if block == nil || !strings.HasSuffix(block.Type, "PRIVATE KEY") || strings.TrimSpace(string(rest)) != "" {
		return nil, errors.New("the key must be one PEM private key")
	}
	if strings.Contains(block.Type, "ENCRYPTED") || block.Headers["Proc-Type"] != "" {
		return nil, errors.New("the key is encrypted: give it without a passphrase")
	}
	pair, err := tls.X509KeyPair([]byte(chain), []byte(key))
	if err != nil {
		return nil, fmt.Errorf("the key doesn't match the certificate or doesn't parse: %w", err)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("the certificate doesn't parse: %w", err)
	}
	names := certNames(leaf)
	if len(names) == 0 {
		return nil, errors.New("the certificate names no hostnames")
	}
	sum := sha256.Sum256(leaf.Raw)
	return &pb.UploadedCertificate{
		Name:      name,
		Names:     names,
		Issuer:    issuerName(leaf),
		NotBefore: timestamppb.New(leaf.NotBefore),
		NotAfter:  timestamppb.New(leaf.NotAfter),
		Sha256:    hex.EncodeToString(sum[:]),
	}, nil
}

// certNames returns the hostnames a certificate covers: its DNS names, or its common name when it has none.
func certNames(c *x509.Certificate) []string {
	var names []string
	for _, n := range c.DNSNames {
		n = strings.ToLower(n)
		if !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	if len(names) == 0 && strings.Contains(c.Subject.CommonName, ".") {
		names = append(names, strings.ToLower(c.Subject.CommonName))
	}
	return names
}

// certCovers reports whether a certificate name covers a hostname, which may itself be a wildcard. A wildcard name
// covers the hostnames one label below it, and the same wildcard.
func certCovers(name, host string) bool {
	name, host = strings.ToLower(name), strings.ToLower(host)
	if name == host {
		return true
	}
	suffix, ok := strings.CutPrefix(name, "*.")
	if !ok || strings.HasPrefix(host, "*.") {
		return false
	}
	label, rest, ok := strings.Cut(host, ".")
	return ok && label != "" && rest == suffix
}

// certForHost picks the uploaded certificate to serve for host: one naming it exactly over a wildcard, then the one
// valid longest. Expired certificates are skipped, so Caddy gets one from the CA instead.
func certForHost(certs []UploadedCert, host string, now time.Time) *UploadedCert {
	var best *UploadedCert
	bestExact := false
	for i := range certs {
		c := &certs[i]
		if !c.Info.NotAfter.AsTime().After(now) {
			continue
		}
		covers, exact := false, false
		for _, n := range c.Info.Names {
			if strings.EqualFold(n, host) {
				covers, exact = true, true
				break
			}
			if certCovers(n, host) {
				covers = true
			}
		}
		if !covers {
			continue
		}
		if best == nil || (exact && !bestExact) ||
			(exact == bestExact && c.Info.NotAfter.AsTime().After(best.Info.NotAfter.AsTime())) {
			best, bestExact = c, exact
		}
	}
	return best
}

// certFiles are where the Caddy container reads an uploaded certificate's chain and key.
func certFiles(name string) (chain, key string) {
	return certsContainerDir + "/" + name + ".crt", certsContainerDir + "/" + name + ".key"
}

// CertStore keeps uploaded certificates in the cluster store. Its keyspace seals their records.
type CertStore struct {
	kv certKeyspace
}

type certKeyspace interface {
	Get(ctx context.Context, key string) (store.Record, error)
	Put(ctx context.Context, key string, value []byte) error
	Delete(ctx context.Context, key string, opts store.KeyspaceDeleteOptions) error
	List(ctx context.Context, prefix string, opts store.KeyspaceListOptions) ([]store.Record, error)
}

func NewCertStore(kv certKeyspace) *CertStore {
	return &CertStore{kv: kv}
}

// List returns the uploaded certificates, sorted by name. Records that don't decode are skipped.
func (s *CertStore) List(ctx context.Context) ([]UploadedCert, error) {
	recs, err := s.kv.List(ctx, "", store.KeyspaceListOptions{})
	if err != nil {
		return nil, err
	}
	out := make([]UploadedCert, 0, len(recs))
	for _, r := range recs {
		var sc storedCert
		if err := json.Unmarshal(r.Value, &sc); err != nil {
			continue
		}
		info, err := ParseUploadedCert(r.Key, sc.Chain, sc.Key)
		if err != nil {
			continue
		}
		info.UpdatedAt = timestamppb.New(sc.UpdatedAt)
		out = append(out, UploadedCert{Info: info, Chain: sc.Chain, Key: sc.Key,
			Revision: info.Sha256 + "@" + sc.UpdatedAt.UTC().Format(time.RFC3339Nano)})
	}
	slices.SortFunc(out, func(a, b UploadedCert) int { return strings.Compare(a.Info.Name, b.Info.Name) })
	return out, nil
}

// Put checks and stores a certificate, replacing one with the same name.
func (s *CertStore) Put(ctx context.Context, name, chain, key string, now time.Time) (*pb.UploadedCertificate, error) {
	info, err := ParseUploadedCert(name, chain, key)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(storedCert{Chain: chain, Key: key, UpdatedAt: now.UTC()})
	if err != nil {
		return nil, err
	}
	if err = s.kv.Put(ctx, name, b); err != nil {
		return nil, err
	}
	info.UpdatedAt = timestamppb.New(now)
	return info, nil
}

// Remove deletes a certificate. It returns store.ErrKeyNotFound when there's none with the name.
func (s *CertStore) Remove(ctx context.Context, name string) error {
	if _, err := s.kv.Get(ctx, name); err != nil {
		return err
	}
	return s.kv.Delete(ctx, name, store.KeyspaceDeleteOptions{})
}
