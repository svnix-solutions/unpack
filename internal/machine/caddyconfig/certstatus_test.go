package caddyconfig

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Log lines as Caddy writes them, from certmagic's obtain and renew loggers.
const (
	logObtaining = `{"level":"info","ts":1765700000.5,"logger":"tls.obtain","msg":"obtaining certificate","identifier":"a.example.com"}`
	logIssuerErr = `{"level":"error","ts":1765700001,"logger":"tls.obtain","msg":"could not get certificate from issuer","identifier":"a.example.com","issuer":"acme-v02.api.letsencrypt.org-directory","error":"HTTP 400 urn:ietf:params:acme:error:connection - Connection refused"}`
	logWillRetry = `{"level":"error","ts":1765700002,"logger":"tls.obtain","msg":"will retry","error":"[a.example.com] Obtain: [a.example.com] solving challenge: connection refused","attempt":1,"retrying_in":60,"elapsed":1.5,"max_duration":2592000}`
	logObtained  = `{"level":"info","ts":1765700100,"logger":"tls.obtain","msg":"certificate obtained successfully","identifier":"a.example.com","issuer":"acme-v02.api.letsencrypt.org-directory"}`
	logRenewing  = `{"level":"info","ts":1765800000,"logger":"tls.renew","msg":"renewing certificate","identifier":"a.example.com","remaining":100}`
	logGaveUp    = `{"level":"error","ts":1765800005,"logger":"tls.renew","msg":"final attempt; giving up","error":"[a.example.com] Renew: rate limited"}`
	logOther     = `{"level":"info","ts":1765700000,"logger":"http","msg":"server running","name":"srv0"}`
)

func observeAll(lines ...string) *attempts {
	a := &attempts{byHost: map[string]*attempt{}}
	for _, l := range lines {
		a.observe([]byte(l + "\n"))
	}
	return a
}

func TestAttempts(t *testing.T) {
	a := observeAll(logOther, "not json", logObtaining)
	got := a.get("a.example.com")
	require.NotNil(t, got)
	assert.True(t, got.inProgress)
	assert.False(t, got.renewal)
	assert.Equal(t, time.Unix(1765700000, 500_000_000).UTC(), got.time)
	assert.Nil(t, a.get("srv0"))

	a = observeAll(logObtaining, logIssuerErr)
	got = a.get("a.example.com")
	assert.True(t, got.inProgress)
	assert.Contains(t, got.err, "Connection refused")
	assert.Equal(t, "acme-v02.api.letsencrypt.org-directory", got.issuer)

	// The issuer's error is kept: it says more than the job's.
	a = observeAll(logObtaining, logIssuerErr, logWillRetry)
	got = a.get("a.example.com")
	assert.False(t, got.inProgress)
	assert.False(t, got.succeeded)
	assert.Contains(t, got.err, "Connection refused")
	assert.Equal(t, time.Unix(1765700002+60, 0).UTC(), got.nextRetry)

	// A retry with no issuer error keeps the job's.
	a = observeAll(logWillRetry)
	assert.Contains(t, a.get("a.example.com").err, "solving challenge")

	a = observeAll(logObtaining, logIssuerErr, logWillRetry, logObtaining, logObtained)
	got = a.get("a.example.com")
	assert.True(t, got.succeeded)
	assert.Empty(t, got.err)
	assert.True(t, got.nextRetry.IsZero())

	a = observeAll(logObtained, logRenewing, logGaveUp)
	got = a.get("a.example.com")
	assert.True(t, got.renewal)
	assert.False(t, got.succeeded)
	assert.Equal(t, "[a.example.com] Renew: rate limited", got.err)
	assert.True(t, got.nextRetry.IsZero())
}

func TestHTTPSHostnames(t *testing.T) {
	config := `{"apps":{"http":{"servers":{
		"srv0":{"listen":[":443"],"routes":[
			{"match":[{"host":["b.example.com","A.example.com"]}],"handle":[{"handler":"subroute","routes":[
				{"match":[{"host":["nested.example.com"]}]}]}]},
			{"match":[{"host":["*.wild.example.com","10.0.0.1","localhost","{env.HOST}"]}]}]},
		"srv1":{"listen":[":80"],"routes":[{"match":[{"host":["plain.example.com"]}]}]}}}}}`
	hosts, err := httpsHostnames([]byte(config))
	require.NoError(t, err)
	assert.Equal(t, []string{"*.wild.example.com", "a.example.com", "b.example.com", "nested.example.com"}, hosts)

	hosts, err = httpsHostnames([]byte(`{}`))
	require.NoError(t, err)
	assert.Empty(t, hosts)
}

func TestServedCertificate(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	var sni []string
	srv.TLS = &tls.Config{GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
		sni = append(sni, h.ServerName)
		return nil, nil
	}}
	srv.StartTLS()
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "https://")

	got, err := servedCertificate(context.Background(), addr, "a.example.com")
	require.NoError(t, err)
	leaf := srv.Certificate()
	sum := sha256.Sum256(leaf.Raw)
	assert.Equal(t, hex.EncodeToString(sum[:]), got.Sha256)
	assert.Equal(t, leaf.NotAfter.UTC(), got.NotAfter.AsTime())
	assert.Equal(t, "Acme Co", got.Issuer)

	_, err = servedCertificate(context.Background(), addr, "*.wild.example.com")
	require.NoError(t, err)
	assert.Equal(t, []string{"a.example.com", "unpack-check.wild.example.com"}, sni)

	srv.Close()
	_, err = servedCertificate(context.Background(), addr, "a.example.com")
	assert.Error(t, err)
}
