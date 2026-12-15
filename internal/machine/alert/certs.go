package alert

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/pkg/api"
)

// Certificate is a certificate Caddy can serve, for the certificate expiry rule: one in Caddy's cluster storage,
// from the CA, or one uploaded to the cluster.
type Certificate struct {
	// Key identifies it between checks.
	Key   string
	Names []string
	// Uploaded is its name if it was uploaded, empty if it comes from the CA.
	Uploaded  string
	Issuer    string
	NotBefore time.Time
	NotAfter  time.Time
}

// shortLifetime is the lifetime below which the rule's days scale down: CAs renew short-lived certificates later.
const shortLifetime = 90 * 24 * time.Hour

// certConditions finds certificates that cover a hostname a service publishes over HTTPS and expire within the
// rule's days. Caddy serves an uploaded certificate over one from the CA, so a CA certificate for a hostname a valid
// uploaded one covers doesn't count. Of the CA certificates for one name, only the one valid longest does.
func certConditions(all []Container, certs []Certificate, rule *pb.CertificateExpiryRule, now time.Time) []condition {
	if !rule.GetEnabled() {
		return nil
	}
	served := servedHostnames(all)
	covered := map[string]bool{}
	for _, c := range certs {
		if c.Uploaded == "" || !c.NotAfter.After(now) {
			continue
		}
		for _, h := range served {
			if coversAny(c.Names, h) {
				covered[h] = true
			}
		}
	}
	latest := map[string]Certificate{}
	for _, c := range certs {
		if c.Uploaded != "" {
			continue
		}
		name := strings.Join(c.Names, ",")
		if prev, ok := latest[name]; !ok || c.NotAfter.After(prev.NotAfter) {
			latest[name] = c
		}
	}

	var conds []condition
	for _, c := range certs {
		if c.Uploaded == "" && latest[strings.Join(c.Names, ",")].Key != c.Key {
			continue
		}
		var hosts []string
		for _, h := range served {
			if coversAny(c.Names, h) && (c.Uploaded != "" || !covered[h]) {
				hosts = append(hosts, h)
			}
		}
		if len(hosts) == 0 {
			continue
		}
		scale := 1.0
		if life := c.NotAfter.Sub(c.NotBefore); life > 0 && life < shortLifetime {
			scale = float64(life) / float64(shortLifetime)
		}
		days := func(n int32) time.Duration { return time.Duration(float64(n) * 24 * float64(time.Hour) * scale) }
		left := c.NotAfter.Sub(now)
		sev := pb.AlertSeverity_ALERT_SEVERITY_UNSPECIFIED
		switch {
		case left <= days(rule.CriticalDays):
			sev = pb.AlertSeverity_ALERT_CRITICAL
		case left <= days(rule.WarningDays):
			sev = pb.AlertSeverity_ALERT_WARNING
		default:
			continue
		}
		source := "from " + c.Issuer
		if c.Issuer == "" {
			source = "from the CA"
		}
		if c.Uploaded != "" {
			source = "uploaded as " + c.Uploaded
		}
		when := "expires in " + untilText(left)
		if left <= 0 {
			when = "expired on " + c.NotAfter.UTC().Format(time.DateOnly)
		}
		conds = append(conds, condition{
			id: RuleCertExpiry + ":" + c.Key, rule: RuleCertExpiry, severity: sev,
			summary: fmt.Sprintf("Certificate for %s (%s) %s", strings.Join(hosts, ", "), source, when),
		})
	}
	return conds
}

// untilText is a duration in days, or hours under two days.
func untilText(d time.Duration) string {
	if d < 48*time.Hour {
		h := int(d.Hours())
		if h == 1 {
			return "1 hour"
		}
		return fmt.Sprintf("%d hours", h)
	}
	return fmt.Sprintf("%d days", int(d.Hours()/24))
}

// servedHostnames returns the hostnames services publish over HTTPS, sorted.
func servedHostnames(all []Container) []string {
	var hosts []string
	for _, c := range all {
		ctr := c.Container
		if ctr.ContainerJSONBase == nil || ctr.Config == nil || ctr.IsHook() {
			continue
		}
		ports, err := ctr.ServicePorts()
		if err != nil {
			continue
		}
		for _, p := range ports {
			if p.Mode != api.PortModeIngress || p.Protocol != api.ProtocolHTTPS || p.Hostname == "" {
				continue
			}
			h := strings.ToLower(p.Hostname)
			if !slices.Contains(hosts, h) {
				hosts = append(hosts, h)
			}
		}
	}
	slices.Sort(hosts)
	return hosts
}

// coversAny reports whether one of a certificate's names covers a hostname, which may be a wildcard itself.
func coversAny(names []string, host string) bool {
	for _, n := range names {
		n = strings.ToLower(n)
		if n == host {
			return true
		}
		suffix, ok := strings.CutPrefix(n, "*.")
		if !ok || strings.HasPrefix(host, "*.") {
			continue
		}
		if label, rest, ok := strings.Cut(host, "."); ok && label != "" && rest == suffix {
			return true
		}
	}
	return false
}
