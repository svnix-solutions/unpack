package caddy

import (
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/cli"
)

func NewTLSCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "tls",
		Short: "Show or change the cluster's TLS settings for Caddy: ACME email, CA and DNS challenge.",
	}
	cmd.AddCommand(newTLSShowCommand(), newTLSSetCommand(), newTLSDNSCommand())
	return cmd
}

func newTLSShowCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "show",
		Short: "Show the cluster's TLS settings.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			c, err := uncli.ConnectCluster(cmd.Context())
			if err != nil {
				return fmt.Errorf("connect to cluster: %w", err)
			}
			defer c.Close()
			st, err := c.Caddy.TLSSettings(cmd.Context())
			if err != nil {
				return fmt.Errorf("get TLS settings: %w", err)
			}
			printTLS(os.Stdout, st)
			return nil
		},
	}
}

func newTLSSetCommand() *cobra.Command {
	var email, ca, caRoot string
	var clear bool
	cmd := &cobra.Command{
		Use:   "set",
		Short: "Change the cluster's TLS settings. Flags left out keep their value.",
		Long: `Change the cluster's TLS settings. Flags left out keep their value; an empty value clears one.

The settings go into the global options of every machine's Caddyfile within seconds, unless the
caddy service's own Caddy config sets email, acme_ca, acme_ca_root, acme_eab, cert_issuer or
local_certs: then that config wins.

A new CA applies to certificates Caddy obtains from then on. Caddy keeps serving the certificates
it has until they're due for renewal.`,
		Example: `  unpack caddy tls set --email ops@example.com --ca letsencrypt
  unpack caddy tls set --ca https://ca.internal:14000/dir --ca-root root.pem
  unpack caddy tls set --clear`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			c, err := uncli.ConnectCluster(cmd.Context())
			if err != nil {
				return fmt.Errorf("connect to cluster: %w", err)
			}
			defer c.Close()
			s := &pb.CaddyTLSSettings{}
			if !clear {
				cur, err := c.Caddy.TLSSettings(cmd.Context())
				if err != nil {
					return fmt.Errorf("get TLS settings: %w", err)
				}
				if cur.Settings != nil {
					s = cur.Settings
				}
			}
			f := cmd.Flags()
			if f.Changed("email") {
				s.Email = email
			}
			if f.Changed("ca") {
				s.Ca = ca
				if !f.Changed("ca-root") {
					// A root belongs to the directory it was given for.
					s.CaRoot = ""
				}
			}
			if f.Changed("ca-root") {
				s.CaRoot = ""
				if caRoot != "" {
					b, err := readFile(caRoot)
					if err != nil {
						return err
					}
					s.CaRoot = string(b)
				}
			}
			st, err := c.Caddy.SetTLSSettings(cmd.Context(), s)
			if err != nil {
				return fmt.Errorf("set TLS settings: %w", err)
			}
			fmt.Println("TLS settings saved. Machines apply them within seconds.")
			printTLS(os.Stdout, st)
			return nil
		},
	}
	cmd.Flags().StringVar(&email, "email", "", "Email for the ACME account. Required for ZeroSSL.")
	cmd.Flags().StringVar(&ca, "ca", "",
		"CA: 'letsencrypt', 'letsencrypt-staging', 'zerossl', an https ACME directory URL, or empty for Caddy's default.")
	cmd.Flags().StringVar(&caRoot, "ca-root", "",
		"File with the PEM root certificates to trust for an ACME directory URL. Empty clears it.")
	cmd.Flags().BoolVar(&clear, "clear", false, "Start from empty settings rather than the current ones.")
	return cmd
}

func readFile(path string) ([]byte, error) {
	if path == "-" {
		return io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read CA root: %w", err)
	}
	return b, nil
}

func printTLS(out io.Writer, st *pb.CaddyTLSStatus) {
	s := st.GetSettings()
	val := func(v, empty string) string {
		if v == "" {
			return empty
		}
		return v
	}
	ca := val(s.GetCa(), "Caddy's default (Let's Encrypt, then ZeroSSL)")
	if st.Directory != "" && st.Directory != s.GetCa() {
		ca += " (" + st.Directory + ")"
	}
	fmt.Fprintf(out, "Email:    %s\n", val(s.GetEmail(), "none"))
	fmt.Fprintf(out, "CA:       %s\n", ca)
	if s.GetCaRoot() != "" {
		fmt.Fprintf(out, "CA root:  %d certificate(s)\n", strings.Count(s.CaRoot, "-----BEGIN CERTIFICATE-----"))
	}
	if d := s.GetDns(); d != nil && d.Provider != "" {
		scope := "wildcard hostnames"
		if d.AllHostnames {
			scope = "every hostname"
		}
		fmt.Fprintf(out, "DNS:      %s, for %s\n", d.Provider, scope)
		for _, k := range slices.Sorted(maps.Keys(d.Secrets)) {
			fmt.Fprintf(out, "          %s from the secret %s\n", k, d.Secrets[k])
		}
		for _, k := range slices.Sorted(maps.Keys(d.Options)) {
			fmt.Fprintf(out, "          %s %s\n", k, d.Options[k])
		}
		if len(d.Resolvers) > 0 {
			fmt.Fprintf(out, "          resolvers %s\n", strings.Join(d.Resolvers, " "))
		}
		if st.DnsProvidersKnown && !slices.Contains(st.DnsProviders, d.Provider) {
			fmt.Fprintf(out, "\nThe running Caddy has no %s DNS provider: build Caddy from svnix-solutions/unpack-apps "+
				"(caddy/) with it.\n", d.Provider)
		}
	} else {
		fmt.Fprintf(out, "DNS:      none\n")
	}
	if st.DnsProvidersKnown {
		providers := "none"
		if len(st.DnsProviders) > 0 {
			providers = strings.Join(st.DnsProviders, ", ")
		}
		fmt.Fprintf(out, "Caddy's DNS providers: %s\n", providers)
	}
	if len(st.OverriddenBy) > 0 {
		fmt.Fprintf(out, "\nNot applied: the caddy service's own Caddy config sets %s, which wins.\n",
			strings.Join(st.OverriddenBy, ", "))
	}
}

func newTLSDNSCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "dns",
		Short: "Set or clear the DNS challenge, for wildcard hostnames and hostnames the CA can't reach.",
	}
	var secrets, options, resolvers []string
	var all bool
	set := &cobra.Command{
		Use:   "set PROVIDER",
		Short: "Use a DNS provider for the ACME DNS challenge.",
		Long: `Use a DNS provider for the ACME DNS challenge: Caddy creates the challenge's TXT records with it.
It's needed for wildcard hostnames such as *.example.com, and works for hostnames the CA can't reach.

PROVIDER is cloudflare, route53, digitalocean, hetzner or rfc2136. The running Caddy image must
include it: build Caddy from svnix-solutions/unpack-apps (caddy/) with DNS_PROVIDERS set.

Credentials come from cluster secrets (see 'unpack secret set'), by parameter:
  cloudflare, digitalocean, hetzner  api_token (cloudflare also takes zone_token)
  route53                            access_key_id, secret_access_key (and session_token)
  rfc2136                            key
Other parameters are options: region for route53; server, key_name and key_alg (such as hmac-sha256)
for rfc2136.

For a zone public DNS doesn't serve, --resolver names the DNS servers Caddy asks for it.`,
		Example: `  printf %s "$CF_TOKEN" | unpack secret set dns/cloudflare
  unpack caddy tls dns set cloudflare --secret api_token=dns/cloudflare
  unpack caddy tls dns set rfc2136 --secret key=dns/tsig --option server=10.0.0.53:53 \
    --option key_name=acme --option key_alg=hmac-sha256 --all-hostnames`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			d := &pb.CaddyDNSChallenge{Provider: args[0], AllHostnames: all, Secrets: map[string]string{},
				Options: map[string]string{}, Resolvers: resolvers}
			for _, kv := range secrets {
				k, v, ok := strings.Cut(kv, "=")
				if !ok {
					return fmt.Errorf("--secret %q must be PARAM=SECRET_NAME", kv)
				}
				d.Secrets[k] = v
			}
			for _, kv := range options {
				k, v, ok := strings.Cut(kv, "=")
				if !ok {
					return fmt.Errorf("--option %q must be PARAM=VALUE", kv)
				}
				d.Options[k] = v
			}
			return updateDNS(cmd, d)
		},
	}
	set.Flags().StringArrayVar(&secrets, "secret", nil, "A credential, as PARAM=SECRET_NAME. Repeat for each.")
	set.Flags().StringArrayVar(&options, "option", nil, "Another parameter, as PARAM=VALUE. Repeat for each.")
	set.Flags().StringArrayVar(&resolvers, "resolver", nil,
		"A DNS server, as host or host:port, to find the zone and check the record with, for zones public DNS "+
			"doesn't serve. Repeat for each.")
	set.Flags().BoolVar(&all, "all-hostnames", false,
		"Use the DNS challenge for every hostname, not only wildcard ones.")
	clear := &cobra.Command{
		Use:   "clear",
		Short: "Stop using the DNS challenge.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return updateDNS(cmd, nil)
		},
	}
	cmd.AddCommand(set, clear)
	return cmd
}

// updateDNS replaces the DNS challenge in the current TLS settings.
func updateDNS(cmd *cobra.Command, d *pb.CaddyDNSChallenge) error {
	uncli := cmd.Context().Value("cli").(*cli.CLI)
	c, err := uncli.ConnectCluster(cmd.Context())
	if err != nil {
		return fmt.Errorf("connect to cluster: %w", err)
	}
	defer c.Close()
	cur, err := c.Caddy.TLSSettings(cmd.Context())
	if err != nil {
		return fmt.Errorf("get TLS settings: %w", err)
	}
	s := &pb.CaddyTLSSettings{}
	if cur.Settings != nil {
		s = cur.Settings
	}
	s.Dns = d
	st, err := c.Caddy.SetTLSSettings(cmd.Context(), s)
	if err != nil {
		return fmt.Errorf("set TLS settings: %w", err)
	}
	fmt.Println("TLS settings saved. Machines apply them within seconds.")
	printTLS(os.Stdout, st)
	return nil
}
