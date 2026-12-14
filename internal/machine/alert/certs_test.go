package alert

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/pkg/api"
)

func webContainer(ports string) Container {
	c := ctr("c1", "web-1", "web", "running", 0, "")
	c.Config.Labels[api.LabelServicePorts] = ports
	return Container{MachineID: "m1", Container: c}
}

func TestCertConditions(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	rule := DefaultSettings().CertificateExpiry
	all := []Container{webContainer("shop.example.com:80/https,api.example.com:80/https,*.apps.example.com:80/https," +
		"plain.example.com:80/http")}
	ca := func(key, name string, left, life time.Duration) Certificate {
		return Certificate{Key: key, Names: []string{name}, Issuer: "Let's Encrypt",
			NotBefore: now.Add(left - life), NotAfter: now.Add(left)}
	}

	conds := certConditions(all, []Certificate{
		ca("ca:api:1", "api.example.com", 10*day, 90*day),    // warning
		ca("ca:wild:1", "*.apps.example.com", 2*day, 90*day), // critical
		ca("ca:plain:1", "plain.example.com", 2*day, 90*day), // http only: not served over https
		ca("ca:gone:1", "gone.example.com", 1*day, 90*day),   // no service publishes it
		ca("ca:ok:1", "shop.example.com", 40*day, 90*day),    // fine
		ca("ca:short:1", "shop.example.com", 2*day, 6*day),   // older, shorter: the latest one counts
	}, rule, now)
	require.Len(t, conds, 2)
	assert.Equal(t, "certificate_expiry:ca:api:1", conds[0].id)
	assert.Equal(t, pb.AlertSeverity_ALERT_WARNING, conds[0].severity)
	assert.Equal(t, "Certificate for api.example.com (from Let's Encrypt) expires in 10 days", conds[0].summary)
	assert.Equal(t, pb.AlertSeverity_ALERT_CRITICAL, conds[1].severity)
	assert.Equal(t, "Certificate for *.apps.example.com (from Let's Encrypt) expires in 2 days", conds[1].summary)

	// Short-lived certificates: the days scale with the lifetime, so a 6-day certificate with 2 days left is fine.
	assert.Empty(t, certConditions(all, []Certificate{ca("ca:s", "api.example.com", 2*day, 6*day)}, rule, now))
	assert.Len(t, certConditions(all, []Certificate{ca("ca:s", "api.example.com", 3*time.Hour, 6*day)}, rule, now), 1)

	// A valid uploaded certificate takes over its hostnames from the CA; an expired one is critical.
	up := Certificate{Key: "uploaded:wild", Names: []string{"*.example.com"}, Uploaded: "wild",
		NotBefore: now.Add(-300 * day), NotAfter: now.Add(5 * day)}
	conds = certConditions(all, []Certificate{up, ca("ca:api:1", "api.example.com", 10*day, 90*day)}, rule, now)
	require.Len(t, conds, 1)
	assert.Equal(t, "Certificate for api.example.com, shop.example.com (uploaded as wild) expires in 5 days",
		conds[0].summary)
	up.NotAfter = now.Add(-day)
	conds = certConditions(all, []Certificate{up}, rule, now)
	require.Len(t, conds, 1)
	assert.Equal(t, pb.AlertSeverity_ALERT_CRITICAL, conds[0].severity)
	assert.Contains(t, conds[0].summary, "expired on 2026-12-13")

	rule.Enabled = false
	assert.Empty(t, certConditions(all, []Certificate{up}, rule, now))
}

func TestCertExpiryOnlyOnTheLeader(t *testing.T) {
	now := time.Now()
	in := baseInputs(now)
	in.all = []Container{webContainer("shop.example.com:80/https")}
	in.certs = []Certificate{{Key: "uploaded:s", Names: []string{"shop.example.com"}, Uploaded: "s",
		NotBefore: now.Add(-100 * 24 * time.Hour), NotAfter: now.Add(time.Hour)}}
	conds, scopes := newEvaluator().conditions(in)
	assert.Len(t, filterRule(conds, RuleCertExpiry), 1)
	assert.True(t, hasScope(scopes, RuleCertExpiry))

	in.leader = false
	conds, scopes = newEvaluator().conditions(in)
	assert.Empty(t, filterRule(conds, RuleCertExpiry))
	assert.False(t, hasScope(scopes, RuleCertExpiry))

	// Certificates that couldn't be read leave the rule's alerts as they are.
	in.leader, in.certs = true, nil
	_, scopes = newEvaluator().conditions(in)
	assert.False(t, hasScope(scopes, RuleCertExpiry))
}

func filterRule(conds []condition, rule string) []condition {
	var out []condition
	for _, c := range conds {
		if c.rule == rule {
			out = append(out, c)
		}
	}
	return out
}

func hasScope(scopes []scope, rule string) bool {
	for _, s := range scopes {
		if s.rules[rule] {
			return true
		}
	}
	return false
}

func TestValidateCertExpiry(t *testing.T) {
	assert.NoError(t, validateCertExpiry(&pb.CertificateExpiryRule{WarningDays: 14, CriticalDays: 3}))
	assert.Error(t, validateCertExpiry(&pb.CertificateExpiryRule{WarningDays: 3, CriticalDays: 14}))
	assert.Error(t, validateCertExpiry(&pb.CertificateExpiryRule{WarningDays: 0, CriticalDays: 0}))
	assert.Error(t, validateCertExpiry(&pb.CertificateExpiryRule{WarningDays: 91, CriticalDays: 3}))
}
