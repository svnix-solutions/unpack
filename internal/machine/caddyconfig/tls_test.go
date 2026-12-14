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
	"strings"
	"testing"
	"time"

	"github.com/caddyserver/certmagic"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/machine/store"
)

func testRootPEM(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test root"},
		NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestValidateTLSSettings(t *testing.T) {
	root := testRootPEM(t)
	ok := []*pb.CaddyTLSSettings{
		{},
		{Email: "ops@example.com"},
		{Ca: CALetsEncrypt},
		{Ca: CALetsEncryptStaging, Email: "ops@example.com"},
		{Ca: CAZeroSSL, Email: "ops@example.com"},
		{Ca: "https://ca.internal:14000/dir"},
		{Ca: "https://ca.internal:14000/dir", CaRoot: root},
		{Ca: "https://ca.internal:14000/dir", CaRoot: root + root},
	}
	for _, s := range ok {
		assert.NoError(t, ValidateTLSSettings(s), "%v", s)
	}
	bad := map[string]*pb.CaddyTLSSettings{
		"isn't an email address":        {Email: "not an email"},
		"isn't an email address ":       {Email: "Ops <ops@example.com>"},
		"must be letsencrypt":           {Ca: "http://ca.internal/dir"},
		"must be letsencrypt ":          {Ca: "lets-encrypt"},
		"must be letsencrypt  ":         {Ca: "https://ca.internal/dir {"},
		"ZeroSSL needs an email":        {Ca: CAZeroSSL},
		"only for the URL":              {Ca: CALetsEncrypt, CaRoot: root},
		"only for the URL ":             {CaRoot: root},
		"has no PEM certificate":        {Ca: "https://ca.internal/dir", CaRoot: "nothing"},
		"only certificates are allowed": {Ca: "https://ca.internal/dir", CaRoot: "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n"},
		"has data that isn't a PEM":     {Ca: "https://ca.internal/dir", CaRoot: root + "junk"},
	}
	for want, s := range bad {
		err := ValidateTLSSettings(s)
		require.Error(t, err, "%v", s)
		assert.Contains(t, err.Error(), strings.TrimSpace(want))
	}
}

func TestTLSDirectory(t *testing.T) {
	assert.Equal(t, "", TLSDirectory(nil))
	assert.Equal(t, "", TLSDirectory(&pb.CaddyTLSSettings{}))
	assert.Equal(t, certmagic.LetsEncryptProductionCA, TLSDirectory(&pb.CaddyTLSSettings{Ca: CALetsEncrypt}))
	assert.Equal(t, certmagic.LetsEncryptStagingCA, TLSDirectory(&pb.CaddyTLSSettings{Ca: CALetsEncryptStaging}))
	assert.Equal(t, certmagic.ZeroSSLProductionCA, TLSDirectory(&pb.CaddyTLSSettings{Ca: CAZeroSSL}))
	assert.Equal(t, "https://x/dir", TLSDirectory(&pb.CaddyTLSSettings{Ca: "https://x/dir"}))
}

func TestApplyTLSSettings(t *testing.T) {
	full := &pb.CaddyTLSSettings{Email: "ops@example.com", Ca: "https://ca.internal/dir", CaRoot: "x"}
	tests := []struct {
		name     string
		global   string
		settings *pb.CaddyTLSSettings
		want     string
	}{
		{
			name: "no settings", global: "{\n\tstorage uncloud\n}", settings: &pb.CaddyTLSSettings{},
			want: "{\n\tstorage uncloud\n}",
		},
		{
			name: "no global config", global: "", settings: &pb.CaddyTLSSettings{Email: "ops@example.com"},
			want: "# TLS settings of the cluster.\n{\n\temail ops@example.com\n}\n",
		},
		{
			name: "default global config", global: "{\n\tstorage uncloud\n}", settings: full,
			want: "{\n\tstorage uncloud\n\n\temail ops@example.com\n\tacme_ca https://ca.internal/dir\n" +
				"\tacme_ca_root /etc/caddy/acme-ca-root.pem\n}",
		},
		{
			name: "one-line block", global: "{ debug }\nexample.com {\n\trespond ok\n}",
			settings: &pb.CaddyTLSSettings{Ca: CALetsEncryptStaging},
			want:     "{ debug \n\tacme_ca " + certmagic.LetsEncryptStagingCA + "\n}\nexample.com {\n\trespond ok\n}",
		},
		{
			name:     "nested blocks",
			global:   "# comment\n{\n\tservers {\n\t\tprotocols h1 h2\n\t}\n\tstorage uncloud\n}\n\nexample.com {\n}",
			settings: &pb.CaddyTLSSettings{Email: "ops@example.com"},
			want: "# comment\n{\n\tservers {\n\t\tprotocols h1 h2\n\t}\n\tstorage uncloud\n\n\temail ops@example.com\n}\n" +
				"\nexample.com {\n}",
		},
		{
			name: "sites only", global: "example.com {\n\trespond ok\n}",
			settings: &pb.CaddyTLSSettings{Email: "ops@example.com"},
			want:     "# TLS settings of the cluster.\n{\n\temail ops@example.com\n}\n\nexample.com {\n\trespond ok\n}",
		},
		{
			name: "config sets the email", global: "{\n\temail me@example.com\n\tstorage uncloud\n}", settings: full,
			want: "{\n\temail me@example.com\n\tstorage uncloud\n}",
		},
		{
			name: "config sets an issuer", global: "{\n\tcert_issuer internal\n}", settings: full,
			want: "{\n\tcert_issuer internal\n}",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := applyTLSSettings(tt.global, tt.settings)
			assert.Equal(t, tt.want, got)
			if got != tt.global {
				// What was added is in the global options block.
				assert.NotEmpty(t, IssuerOverrides(got))
			}
		})
	}
}

func TestApplyTLSSettings_OptionsInTheGlobalBlock(t *testing.T) {
	got := applyTLSSettings("{\n\tstorage uncloud\n}", &pb.CaddyTLSSettings{Email: "a@example.com", Ca: CALetsEncrypt})
	assert.Equal(t, []string{"email", "acme_ca"}, IssuerOverrides(got))
}

func TestIssuerOverrides(t *testing.T) {
	assert.Nil(t, IssuerOverrides(""))
	assert.Nil(t, IssuerOverrides("example.com {\n\temail x\n}"))
	assert.Nil(t, IssuerOverrides("{\n\tstorage uncloud\n}"))
	// Only top-level options count, not words inside nested blocks or arguments.
	assert.Nil(t, IssuerOverrides("{\n\tservers {\n\t\temail x\n\t}\n\tlog email\n}"))
	assert.Equal(t, []string{"email", "acme_ca"},
		IssuerOverrides("{\n\temail a@example.com\n\tacme_ca https://x/dir\n\temail b@example.com\n}"))
	assert.Equal(t, []string{"local_certs"}, IssuerOverrides("{\n\tlocal_certs\n}"))
}

func TestCaddyfileGeneratorWithTLSSettings(t *testing.T) {
	containers := []store.ContainerRecord{
		newContainerRecordWithPorts("api", "10.210.0.3", []string{"api.example.com:8080/https"}, "test-machine-id"),
	}
	generator := NewCaddyfileGenerator("test-machine-id", "test-machine", nil, nil)
	generator.SetTLSSettings(&pb.CaddyTLSSettings{Email: "ops@example.com"})
	config, err := generator.Generate(context.Background(), caddyContainerFromTestContainers(containers), containers,
		true)
	require.NoError(t, err)
	assert.Contains(t, config, "\n# TLS settings of the cluster.\n{\n\temail ops@example.com\n}\n\n# Health check")
	assert.Equal(t, []string{"email"}, IssuerOverrides(config[strings.Index(config, "# TLS settings"):]))

	caddy := newContainerRecordWithCaddyConfig("caddy", "10.210.0.1", "{\n\tstorage uncloud\n}", "test-machine-id",
		time.Now())
	containers = append(containers, caddy)
	config, err = generator.Generate(context.Background(), caddyContainerFromTestContainers(containers), containers,
		true)
	require.NoError(t, err)
	assert.Contains(t, config, "{\n\tstorage uncloud\n\n\temail ops@example.com\n}")
	assert.NotContains(t, config, "# TLS settings of the cluster.")
}

type memKV map[string][]byte

func (m memKV) Get(_ context.Context, key string) (store.Record, error) {
	v, ok := m[key]
	if !ok {
		return store.Record{}, store.ErrKeyNotFound
	}
	return store.Record{Key: key, Value: v}, nil
}

func (m memKV) Put(_ context.Context, key string, value []byte) error {
	m[key] = value
	return nil
}

func TestTLSStore(t *testing.T) {
	ctx := context.Background()
	s := NewTLSStore(memKV{})
	got, err := s.Get(ctx)
	require.NoError(t, err)
	assert.True(t, equalTLS(got, &pb.CaddyTLSSettings{}))

	require.Error(t, s.Put(ctx, &pb.CaddyTLSSettings{Ca: CAZeroSSL}))
	want := &pb.CaddyTLSSettings{Email: "ops@example.com", Ca: CAZeroSSL}
	require.NoError(t, s.Put(ctx, want))
	got, err = s.Get(ctx)
	require.NoError(t, err)
	assert.True(t, equalTLS(got, want))
}
