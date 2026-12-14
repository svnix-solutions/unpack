package caddy

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/cli"
)

func NewTLSCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "tls",
		Short: "Show or change the cluster's TLS settings for Caddy: ACME email and CA.",
	}
	cmd.AddCommand(newTLSShowCommand(), newTLSSetCommand())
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
	if len(st.OverriddenBy) > 0 {
		fmt.Fprintf(out, "\nNot applied: the caddy service's own Caddy config sets %s, which wins.\n",
			strings.Join(st.OverriddenBy, ", "))
	}
}
