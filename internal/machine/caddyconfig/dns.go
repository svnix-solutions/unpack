package caddyconfig

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/pkg/api"
)

const (
	// dnsCredentialsDir is the directory, in the Caddy config directory, with the DNS provider's credentials, one file
	// per parameter. Caddy reads them through {file.*} placeholders, so they're in neither the Caddyfile nor its config.
	dnsCredentialsDir = "dns"
	// dnsCredentialsContainerDir is where the Caddy container sees dnsCredentialsDir.
	dnsCredentialsContainerDir = "/etc/caddy/" + dnsCredentialsDir
)

// dnsProvider describes a DNS provider's parameters in Caddy's config.
type dnsProvider struct {
	// secrets are the parameters that hold credentials, required first, then optional.
	secrets, optionalSecrets []string
	// options are the other parameters, required first, then optional.
	options, optionalOptions []string
}

// DNSProviders are the DNS providers machines can configure, by the name of their Caddy module (dns.providers.NAME).
// The svnix-solutions/unpack-apps Caddy recipe builds them in.
var DNSProviders = map[string]dnsProvider{
	"cloudflare":   {secrets: []string{"api_token"}, optionalSecrets: []string{"zone_token"}},
	"route53":      {secrets: []string{"access_key_id", "secret_access_key"}, optionalSecrets: []string{"session_token"}, optionalOptions: []string{"region"}},
	"digitalocean": {secrets: []string{"api_token"}},
	"hetzner":      {secrets: []string{"api_token"}},
	"rfc2136":      {secrets: []string{"key"}, options: []string{"server", "key_name", "key_alg"}},
}

// DNSProviderNames returns the names of DNSProviders, sorted.
func DNSProviderNames() []string {
	names := make([]string, 0, len(DNSProviders))
	for n := range DNSProviders {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

var (
	// dnsOptionPattern keeps option values a single Caddyfile token without placeholders.
	dnsOptionPattern = regexp.MustCompile(`^[A-Za-z0-9._:/@+=\[\]-]{1,253}$`)
	resolverPattern  = regexp.MustCompile(`^([A-Za-z0-9.-]{1,253}|\[[0-9A-Fa-f:.]+\])(:[0-9]{1,5})?$`)
)

// validateDNSChallenge checks the DNS challenge settings: a known provider, its required parameters, and no others.
func validateDNSChallenge(d *pb.CaddyDNSChallenge) error {
	if d == nil {
		return nil
	}
	p, ok := DNSProviders[d.Provider]
	if !ok {
		return fmt.Errorf("DNS provider %q must be one of %s", d.Provider, strings.Join(DNSProviderNames(), ", "))
	}
	for _, name := range p.secrets {
		if d.Secrets[name] == "" {
			return fmt.Errorf("DNS provider %s needs the secret %s", d.Provider, name)
		}
	}
	for name, secret := range d.Secrets {
		if !slices.Contains(p.secrets, name) && !slices.Contains(p.optionalSecrets, name) {
			return fmt.Errorf("DNS provider %s has no secret %s: use %s", d.Provider, name,
				strings.Join(append(slices.Clone(p.secrets), p.optionalSecrets...), ", "))
		}
		if err := api.ValidateSecretName(secret); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	for _, name := range p.options {
		if d.Options[name] == "" {
			return fmt.Errorf("DNS provider %s needs the option %s", d.Provider, name)
		}
	}
	if len(d.Resolvers) > 4 {
		return errors.New("at most 4 DNS resolvers")
	}
	for _, r := range d.Resolvers {
		if !resolverPattern.MatchString(r) {
			return fmt.Errorf("resolver %q must be a host or host:port", r)
		}
	}
	for name, v := range d.Options {
		if !slices.Contains(p.options, name) && !slices.Contains(p.optionalOptions, name) {
			allowed := append(slices.Clone(p.options), p.optionalOptions...)
			if len(allowed) == 0 {
				return fmt.Errorf("DNS provider %s takes no options", d.Provider)
			}
			return fmt.Errorf("DNS provider %s has no option %s: use %s", d.Provider, name, strings.Join(allowed, ", "))
		}
		if !dnsOptionPattern.MatchString(v) {
			return fmt.Errorf("the value of %s isn't valid", name)
		}
	}
	return nil
}

// dnsDirective is the Caddyfile `dns` directive for the challenge, for the global acme_dns option (with name
// "acme_dns") or a site's tls block (with name "dns"), indented by indent. The credentials come from files.
func dnsDirective(name string, d *pb.CaddyDNSChallenge, indent string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s%s %s {\n", indent, name, d.Provider)
	for _, k := range slices.Sorted(maps.Keys(d.Secrets)) {
		fmt.Fprintf(&b, "%s\t%s {file.%s}\n", indent, k, dnsCredentialPath(k))
	}
	for _, k := range slices.Sorted(maps.Keys(d.Options)) {
		fmt.Fprintf(&b, "%s\t%s %s\n", indent, k, d.Options[k])
	}
	fmt.Fprintf(&b, "%s}", indent)
	return b.String()
}

// siteTLSDNS is a site's tls block that uses the DNS challenge, with the resolvers if there are any.
func siteTLSDNS(d *pb.CaddyDNSChallenge) string {
	b := "tls {\n" + dnsDirective("dns", d, "\t\t")
	if len(d.Resolvers) > 0 {
		b += "\n\t\tresolvers " + strings.Join(d.Resolvers, " ")
	}
	return b + "\n\t}"
}

// dnsCredentialPath is where the Caddy container reads the credential for parameter param.
func dnsCredentialPath(param string) string {
	return dnsCredentialsContainerDir + "/" + param
}

// usesDNS reports whether the settings have a DNS challenge.
func usesDNS(s *pb.CaddyTLSSettings) bool {
	return s != nil && s.Dns != nil && s.Dns.Provider != ""
}
