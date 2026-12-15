package caddyconfig

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/machine/store"
)

// testCert returns a self-signed PEM certificate for names, valid from notBefore to notAfter, and its PEM key.
func testCert(t *testing.T, notBefore, notAfter time.Time, names ...string) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: names[0]},
		Issuer:       pkix.Name{CommonName: "Test CA"},
		DNSNames:     names,
		NotBefore:    notBefore,
		NotAfter:     notAfter,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
}

func TestParseUploadedCert(t *testing.T) {
	now := time.Now()
	chain, key := testCert(t, now.Add(-time.Hour), now.Add(30*24*time.Hour), "*.Example.com", "example.com")
	_, otherKey := testCert(t, now, now.Add(time.Hour), "other.example.com")

	info, err := ParseUploadedCert("shop", chain, key)
	require.NoError(t, err)
	assert.Equal(t, "shop", info.Name)
	assert.Equal(t, []string{"*.example.com", "example.com"}, info.Names)
	assert.Len(t, info.Sha256, 64)
	assert.WithinDuration(t, now.Add(30*24*time.Hour), info.NotAfter.AsTime(), time.Second)

	for name, tc := range map[string]struct{ name, chain, key, want string }{
		"bad name":       {"Shop!", chain, key, "name"},
		"no chain":       {"shop", "", key, "certificate chain"},
		"key mismatch":   {"shop", chain, otherKey, "doesn't match"},
		"two keys":       {"shop", chain, key + key, "one PEM private key"},
		"not a key":      {"shop", chain, chain, "one PEM private key"},
		"encrypted key":  {"shop", chain, strings.Replace(key, "PRIVATE KEY", "ENCRYPTED PRIVATE KEY", 2), "encrypted"},
		"key in chain":   {"shop", chain + key, key, "certificate chain"},
		"too long chain": {"shop", strings.Repeat("x", maxCertPEMLen+1), key, "at most"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseUploadedCert(tc.name, tc.chain, tc.key)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestCertCovers(t *testing.T) {
	assert.True(t, certCovers("a.example.com", "A.example.com"))
	assert.True(t, certCovers("*.example.com", "a.example.com"))
	assert.True(t, certCovers("*.example.com", "*.example.com"))
	assert.False(t, certCovers("*.example.com", "example.com"))
	assert.False(t, certCovers("*.example.com", "a.b.example.com"))
	assert.False(t, certCovers("*.example.com", "*.b.example.com"))
	assert.False(t, certCovers("a.example.com", "*.example.com"))
}

func uploaded(name string, notAfter time.Time, names ...string) UploadedCert {
	return UploadedCert{Info: &pb.UploadedCertificate{Name: name, Names: names, NotAfter: timestamppb.New(notAfter)}}
}

func TestCertForHost(t *testing.T) {
	now := time.Now()
	certs := []UploadedCert{
		uploaded("wild", now.Add(60*24*time.Hour), "*.example.com"),
		uploaded("exact", now.Add(10*24*time.Hour), "shop.example.com"),
		uploaded("wild-short", now.Add(5*24*time.Hour), "*.example.com"),
		uploaded("expired", now.Add(-time.Hour), "old.example.org"),
	}
	assert.Equal(t, "exact", certForHost(certs, "shop.example.com", now).Info.Name)
	assert.Equal(t, "wild", certForHost(certs, "api.example.com", now).Info.Name)
	assert.Equal(t, "wild", certForHost(certs, "*.example.com", now).Info.Name)
	assert.Nil(t, certForHost(certs, "old.example.org", now))
	assert.Nil(t, certForHost(certs, "example.com", now))
}

// listKV is an in-memory keyspace with List and Delete.
type listKV struct{ memKV }

func (m listKV) Delete(_ context.Context, key string, _ store.KeyspaceDeleteOptions) error {
	delete(m.memKV, key)
	return nil
}

func (m listKV) List(_ context.Context, prefix string, _ store.KeyspaceListOptions) ([]store.Record, error) {
	var out []store.Record
	for _, k := range slices.Sorted(func(yield func(string) bool) {
		for k := range m.memKV {
			if !yield(k) {
				return
			}
		}
	}) {
		if strings.HasPrefix(k, prefix) {
			out = append(out, store.Record{Key: k, Value: m.memKV[k]})
		}
	}
	return out, nil
}

func TestCertStore(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	s := NewCertStore(listKV{memKV{}})
	chain, key := testCert(t, now, now.Add(24*time.Hour), "shop.example.com")

	_, err := s.Put(ctx, "Bad Name", chain, key, now)
	require.Error(t, err)
	info, err := s.Put(ctx, "shop", chain, key, now)
	require.NoError(t, err)
	assert.Equal(t, []string{"shop.example.com"}, info.Names)

	certs, err := s.List(ctx)
	require.NoError(t, err)
	require.Len(t, certs, 1)
	assert.Equal(t, chain, certs[0].Chain)
	assert.Equal(t, key, certs[0].Key)
	first := certs[0].Revision

	_, err = s.Put(ctx, "shop", chain, key, now.Add(time.Minute))
	require.NoError(t, err)
	certs, err = s.List(ctx)
	require.NoError(t, err)
	assert.NotEqual(t, first, certs[0].Revision, "a replaced certificate gets a new revision")

	require.NoError(t, s.Remove(ctx, "shop"))
	require.ErrorIs(t, s.Remove(ctx, "shop"), store.ErrKeyNotFound)
	certs, err = s.List(ctx)
	require.NoError(t, err)
	assert.Empty(t, certs)
}

func TestCaddyfileGeneratorSiteTLS(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	containers := []store.ContainerRecord{
		newContainerRecordWithPorts("web", "10.210.0.3",
			[]string{"*.apps.example.com:8080/https", "shop.example.com:8080/https", "plain.example.com:8080/https"},
			"test-machine-id"),
	}
	g := NewCaddyfileGenerator("test-machine-id", "test-machine", nil, nil)
	g.SetTLSSettings(&pb.CaddyTLSSettings{Dns: &pb.CaddyDNSChallenge{
		Provider: "rfc2136", Secrets: map[string]string{"key": "dns/tsig"},
		Options: map[string]string{"server": "10.0.0.53:53", "key_name": "acme", "key_alg": "hmac-sha256"},
	}})
	g.SetUploadedCerts([]UploadedCert{uploaded("shop", now.Add(24*time.Hour), "shop.example.com")})

	config, err := g.Generate(ctx, caddyContainerFromTestContainers(containers), containers, false)
	require.NoError(t, err)
	assert.Contains(t, config, "https://*.apps.example.com {\n\ttls {\n\t\tdns rfc2136 {\n"+
		"\t\t\tkey {file./etc/caddy/dns/key}\n\t\t\tkey_alg hmac-sha256\n\t\t\tkey_name acme\n\t\t\tserver 10.0.0.53:53\n\t\t}\n\t}\n"+
		"\treverse_proxy")
	assert.Contains(t, config, "https://shop.example.com {\n\ttls /etc/caddy/certs/shop.crt /etc/caddy/certs/shop.key\n"+
		"\treverse_proxy")
	assert.Contains(t, config, "https://plain.example.com {\n\treverse_proxy")
	assert.NotContains(t, config, "acme_dns", "only wildcards use DNS unless all_hostnames is set")

	// all_hostnames: every site without an uploaded certificate uses DNS, with the resolvers.
	g.tls.Dns.AllHostnames = true
	g.tls.Dns.Resolvers = []string{"10.0.0.53"}
	config, err = g.Generate(ctx, caddyContainerFromTestContainers(containers), containers, false)
	require.NoError(t, err)
	assert.Contains(t, config, "https://plain.example.com {\n\ttls {\n\t\tdns rfc2136 {")
	assert.Contains(t, config, "\t\t}\n\t\tresolvers 10.0.0.53\n\t}\n\treverse_proxy")
	assert.Contains(t, config, "https://shop.example.com {\n\ttls /etc/caddy/certs/shop.crt")
	assert.Contains(t, config, "\tacme_dns rfc2136 {", "and the global option, for x-caddy sites")
	g.tls.Dns.AllHostnames, g.tls.Dns.Resolvers = false, nil

	// A caddy service config that sets issuer options wins: no DNS challenge on the wildcard site.
	caddy := newContainerRecordWithCaddyConfig("caddy", "10.210.0.1", "{\n\tacme_ca https://ca.internal/dir\n}",
		"test-machine-id", now)
	withCaddy := append(slices.Clone(containers), caddy)
	config, err = g.Generate(ctx, caddyContainerFromTestContainers(withCaddy), withCaddy, false)
	require.NoError(t, err)
	assert.Contains(t, config, "https://*.apps.example.com {\n\treverse_proxy")
	assert.Contains(t, config, "tls /etc/caddy/certs/shop.crt", "uploaded certificates still apply")

	// An expired uploaded certificate is left out, so Caddy goes to the CA.
	g.SetUploadedCerts([]UploadedCert{uploaded("shop", now.Add(-time.Hour), "shop.example.com")})
	config, err = g.Generate(ctx, caddyContainerFromTestContainers(containers), containers, false)
	require.NoError(t, err)
	assert.Contains(t, config, "https://shop.example.com {\n\treverse_proxy")
}

func TestControllerWriteTLSFiles(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Now()
	chain, key := testCert(t, now, now.Add(24*time.Hour), "shop.example.com")
	secrets := map[string]string{"dns/tsig": "c2VjcmV0\n"}
	c := &Controller{caddyfilePath: filepath.Join(dir, "Caddyfile"), log: testLogger()}
	c.secretValue = func(_ context.Context, name string) ([]byte, string, error) {
		v, ok := secrets[name]
		if !ok {
			return nil, "", store.ErrKeyNotFound
		}
		return []byte(v), "rev-" + v, nil
	}
	c.tls = &pb.CaddyTLSSettings{Dns: &pb.CaddyDNSChallenge{Provider: "rfc2136",
		Secrets: map[string]string{"key": "dns/tsig"}}}
	c.certs = []UploadedCert{{Info: &pb.UploadedCertificate{Name: "shop"}, Chain: chain, Key: key, Revision: "1"}}

	id, err := c.writeTLSFiles(ctx)
	require.NoError(t, err)
	b, err := os.ReadFile(filepath.Join(dir, "dns", "key"))
	require.NoError(t, err)
	assert.Equal(t, "c2VjcmV0", string(b), "trailing newlines are trimmed")
	b, err = os.ReadFile(filepath.Join(dir, "certs", "shop.key"))
	require.NoError(t, err)
	assert.Equal(t, key, string(b))
	for _, p := range []string{"dns", "certs"} {
		st, err := os.Stat(filepath.Join(dir, p))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o700), st.Mode().Perm())
	}
	st, err := os.Stat(filepath.Join(dir, "certs", "shop.key"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), st.Mode().Perm())

	again, err := c.writeTLSFiles(ctx)
	require.NoError(t, err)
	assert.Equal(t, id, again)

	secrets["dns/tsig"] = "bmV3"
	changed, err := c.writeTLSFiles(ctx)
	require.NoError(t, err)
	assert.NotEqual(t, id, changed, "a new secret revision changes the identifier, so Caddy reloads")

	// A missing secret leaves its file out; no settings and no certificates remove the directories.
	delete(secrets, "dns/tsig")
	_, err = c.writeTLSFiles(ctx)
	require.NoError(t, err)
	assert.NoFileExists(t, filepath.Join(dir, "dns", "key"))
	c.tls, c.certs = nil, nil
	_, err = c.writeTLSFiles(ctx)
	require.NoError(t, err)
	assert.NoDirExists(t, filepath.Join(dir, "dns"))
	assert.NoDirExists(t, filepath.Join(dir, "certs"))
}

func TestCaddyfileGeneratorHookSite(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	containers := []store.ContainerRecord{
		newContainerRecordWithPorts("web", "10.210.0.3", []string{"shop.example.com:8080/https"}, "test-machine-id"),
	}
	g := NewCaddyfileGenerator("test-machine-id", "test-machine", nil, nil)

	config, err := g.Generate(ctx, caddyContainerFromTestContainers(containers), containers, false)
	require.NoError(t, err)
	assert.NotContains(t, config, "Webhooks", "no site without a hostname")

	g.SetHookSite("hooks.example.com", "10.210.0.1:51080")
	config, err = g.Generate(ctx, caddyContainerFromTestContainers(containers), containers, false)
	require.NoError(t, err)
	assert.Contains(t, config, "https://hooks.example.com {\n\treverse_proxy 10.210.0.1:51080\n\tlog\n}")

	// It gets a certificate like any other site: here an uploaded one.
	g.SetUploadedCerts([]UploadedCert{uploaded("hooks", now.Add(24*time.Hour), "hooks.example.com")})
	config, err = g.Generate(ctx, caddyContainerFromTestContainers(containers), containers, false)
	require.NoError(t, err)
	assert.Contains(t, config, "https://hooks.example.com {\n\ttls /etc/caddy/certs/hooks.crt /etc/caddy/certs/hooks.key\n"+
		"\treverse_proxy 10.210.0.1:51080")

	// A service that uses the hostname keeps it: two sites for one hostname would stop Caddy loading the file.
	g.SetHookSite("shop.example.com", "10.210.0.1:51080")
	config, err = g.Generate(ctx, caddyContainerFromTestContainers(containers), containers, false)
	require.NoError(t, err)
	assert.NotContains(t, config, "51080")
	assert.Contains(t, config, "https://shop.example.com {")
}
