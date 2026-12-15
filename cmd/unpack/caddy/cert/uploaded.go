package cert

import (
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"github.com/svnix-solutions/unpack/internal/cli"
)

// NewAddCommand uploads a certificate and its key.
func NewAddCommand() *cobra.Command {
	var certFile, keyFile string
	cmd := &cobra.Command{
		Use:   "add NAME --cert FILE --key FILE",
		Short: "Upload a certificate and its key for Caddy to serve instead of one from the CA.",
		Long: `Upload a certificate chain and its private key under NAME, replacing one with that name. The key is
sealed with the cluster key. Caddy serves the certificate for the hostnames it covers, wildcards included,
instead of getting one from the CA, until it expires; then it goes back to the CA.`,
		Example: `  unpack caddy cert add shop --cert fullchain.pem --key privkey.pem`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			chain, err := os.ReadFile(certFile)
			if err != nil {
				return fmt.Errorf("read the certificate: %w", err)
			}
			key, err := os.ReadFile(keyFile)
			if err != nil {
				return fmt.Errorf("read the key: %w", err)
			}
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			c, err := uncli.ConnectCluster(cmd.Context())
			if err != nil {
				return fmt.Errorf("connect to cluster: %w", err)
			}
			defer c.Close()
			info, err := c.Caddy.PutUploadedCertificate(cmd.Context(), args[0], string(chain), string(key))
			if err != nil {
				return fmt.Errorf("upload the certificate: %w", err)
			}
			fmt.Printf("Certificate %s uploaded for %s, valid until %s. Machines serve it within seconds.\n",
				info.Name, strings.Join(info.Names, ", "), info.NotAfter.AsTime().Format(time.DateOnly))
			return nil
		},
	}
	cmd.Flags().StringVar(&certFile, "cert", "", "File with the PEM certificate chain, leaf first.")
	cmd.Flags().StringVar(&keyFile, "key", "", "File with the PEM private key.")
	_ = cmd.MarkFlagRequired("cert")
	_ = cmd.MarkFlagRequired("key")
	return cmd
}

// NewRmCommand removes an uploaded certificate.
func NewRmCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "rm NAME",
		Short: "Remove an uploaded certificate. Caddy goes back to the CA for its hostnames.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			c, err := uncli.ConnectCluster(cmd.Context())
			if err != nil {
				return fmt.Errorf("connect to cluster: %w", err)
			}
			defer c.Close()
			if err = c.Caddy.RemoveUploadedCertificate(cmd.Context(), args[0]); err != nil {
				return fmt.Errorf("remove the certificate: %w", err)
			}
			fmt.Printf("Certificate %s removed.\n", args[0])
			return nil
		},
	}
}

// NewUploadedCommand lists the uploaded certificates.
func NewUploadedCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "uploaded",
		Short: "List the uploaded certificates.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			c, err := uncli.ConnectCluster(cmd.Context())
			if err != nil {
				return fmt.Errorf("connect to cluster: %w", err)
			}
			defer c.Close()
			certs, err := c.Caddy.UploadedCertificates(cmd.Context())
			if err != nil {
				return fmt.Errorf("list uploaded certificates: %w", err)
			}
			if len(certs) == 0 {
				fmt.Println("No uploaded certificates.")
				return nil
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
			fmt.Fprintln(w, "NAME\tHOSTNAMES\tISSUER\tEXPIRES")
			for _, ct := range certs {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", ct.Name, strings.Join(ct.Names, ", "), ct.Issuer,
					ct.NotAfter.AsTime().Format(time.DateOnly))
			}
			return w.Flush()
		},
	}
}
