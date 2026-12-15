package caddyconfig

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/machine/store"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestValidateDNSChallenge(t *testing.T) {
	ok := []*pb.CaddyDNSChallenge{
		nil,
		{Provider: "cloudflare", Secrets: map[string]string{"api_token": "dns/cf"}},
		{Provider: "cloudflare", Secrets: map[string]string{"api_token": "dns/cf", "zone_token": "dns/zone"}},
		{Provider: "route53", Secrets: map[string]string{"access_key_id": "aws/id", "secret_access_key": "aws/key"},
			Options: map[string]string{"region": "eu-west-1"}},
		{Provider: "digitalocean", Secrets: map[string]string{"api_token": "do"}},
		{Provider: "hetzner", Secrets: map[string]string{"api_token": "hz"}},
		{Provider: "rfc2136", Secrets: map[string]string{"key": "tsig"},
			Options:   map[string]string{"server": "[fd00::53]:53", "key_name": "acme.", "key_alg": "hmac-sha256"},
			Resolvers: []string{"10.0.0.53", "ns.example.com:5353", "[fd00::53]:53"}},
	}
	for _, d := range ok {
		assert.NoError(t, validateDNSChallenge(d), "%v", d)
	}
	bad := map[string]*pb.CaddyDNSChallenge{
		"must be one of":          {Provider: "godaddy"},
		"needs the secret":        {Provider: "cloudflare"},
		"has no secret":           {Provider: "hetzner", Secrets: map[string]string{"api_token": "a", "key": "b"}},
		"invalid secret name":     {Provider: "hetzner", Secrets: map[string]string{"api_token": "../x y"}},
		"needs the option":        {Provider: "rfc2136", Secrets: map[string]string{"key": "k"}},
		"takes no options":        {Provider: "hetzner", Secrets: map[string]string{"api_token": "a"}, Options: map[string]string{"x": "y"}},
		"has no option":           {Provider: "route53", Secrets: map[string]string{"access_key_id": "a", "secret_access_key": "b"}, Options: map[string]string{"profile": "p"}},
		"the value of server":     {Provider: "rfc2136", Secrets: map[string]string{"key": "k"}, Options: map[string]string{"server": "a b", "key_name": "n", "key_alg": "a"}},
		"at most 4 DNS resolvers": {Provider: "hetzner", Secrets: map[string]string{"api_token": "a"}, Resolvers: []string{"a", "b", "c", "d", "e"}},
		"must be a host":          {Provider: "hetzner", Secrets: map[string]string{"api_token": "a"}, Resolvers: []string{"a b"}},
		"the value of key_name ":  {Provider: "rfc2136", Secrets: map[string]string{"key": "k"}, Options: map[string]string{"server": "s", "key_name": "{env.X}", "key_alg": "a"}},
	}
	for want, d := range bad {
		err := validateDNSChallenge(d)
		require.Error(t, err, want)
		assert.Contains(t, err.Error()+" ", want)
	}
}

func TestApplyTLSSettingsDNS(t *testing.T) {
	s := &pb.CaddyTLSSettings{Email: "ops@example.com", Dns: &pb.CaddyDNSChallenge{
		Provider: "cloudflare", Secrets: map[string]string{"api_token": "dns/cf"}, AllHostnames: true,
	}}
	require.NoError(t, ValidateTLSSettings(s))
	assert.Equal(t, "# TLS settings of the cluster.\n{\n\temail ops@example.com\n"+
		"\tacme_dns cloudflare {\n\t\tapi_token {file./etc/caddy/dns/api_token}\n\t}\n}\n", applyTLSSettings("", s))
	assert.Equal(t, "{\n\tstorage uncloud\n\n\temail ops@example.com\n"+
		"\tacme_dns cloudflare {\n\t\tapi_token {file./etc/caddy/dns/api_token}\n\t}\n}",
		applyTLSSettings("{\n\tstorage uncloud\n}", s))

	// The caddy service's own acme_dns wins, like its other issuer options.
	global := "{\n\tacme_dns hetzner {env.HETZNER}\n}"
	assert.Equal(t, []string{"acme_dns"}, IssuerOverrides(global))
	assert.Equal(t, global, applyTLSSettings(global, s))

	// Without all_hostnames, the global options leave DNS to the wildcard sites.
	s.Dns.AllHostnames = false
	assert.NotContains(t, applyTLSSettings("", s), "acme_dns")
}

func TestServiceDNSProviders(t *testing.T) {
	ctx := context.Background()
	s := NewService(t.TempDir())
	_, known := s.DNSProviders(ctx)
	assert.False(t, known, "no module lister")

	calls := 0
	s.SetModuleLister(func(_ context.Context, id string) ([]string, error) {
		calls++
		return []string{"caddy.storage.uncloud", "dns.providers.rfc2136", "dns.providers.cloudflare", "layer4"}, nil
	})
	_, known = s.DNSProviders(ctx)
	assert.False(t, known, "no Caddy container")

	s.mu.Lock()
	s.caddyContainer = "c1"
	s.mu.Unlock()
	got, known := s.DNSProviders(ctx)
	assert.True(t, known)
	assert.Equal(t, []string{"rfc2136", "cloudflare"}, got)
	_, _ = s.DNSProviders(ctx)
	assert.Equal(t, 1, calls, "modules are cached per container")
}

func TestServerSetTLSSettingsDNS(t *testing.T) {
	ctx := context.Background()
	svc := NewService(t.TempDir())
	svc.SetModuleLister(func(context.Context, string) ([]string, error) {
		return []string{"dns.providers.rfc2136"}, nil
	})
	svc.mu.Lock()
	svc.caddyContainer = "c1"
	svc.mu.Unlock()
	srv := NewServer(svc)
	srv.SetTLS(NewTLSStore(memKV{}), nil)
	srv.SetCertificates(nil, nil, func(_ context.Context, name string) ([]byte, string, error) {
		if name == "dns/tsig" || name == "dns/cf" {
			return []byte("x"), "1", nil
		}
		return nil, "", store.ErrKeyNotFound
	})

	rfc := &pb.CaddyDNSChallenge{Provider: "rfc2136", Secrets: map[string]string{"key": "dns/tsig"},
		Options: map[string]string{"server": "10.0.0.53:53", "key_name": "acme", "key_alg": "hmac-sha256"}}
	st, err := srv.SetTLSSettings(ctx, &pb.CaddyTLSSettings{Dns: rfc})
	require.NoError(t, err)
	assert.Equal(t, "rfc2136", st.Settings.Dns.Provider)
	assert.True(t, st.DnsProvidersKnown)
	assert.Equal(t, []string{"rfc2136"}, st.DnsProviders)

	_, err = srv.SetTLSSettings(ctx, &pb.CaddyTLSSettings{Dns: &pb.CaddyDNSChallenge{Provider: "cloudflare",
		Secrets: map[string]string{"api_token": "dns/cf"}}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "has no cloudflare DNS provider")

	rfc.Secrets["key"] = "dns/missing"
	_, err = srv.SetTLSSettings(ctx, &pb.CaddyTLSSettings{Dns: rfc})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "isn't stored")

	// An empty DNS message clears it.
	st, err = srv.SetTLSSettings(ctx, &pb.CaddyTLSSettings{Dns: &pb.CaddyDNSChallenge{}})
	require.NoError(t, err)
	assert.Nil(t, st.Settings.Dns)
}
