package cert

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/docker/go-units"
	"github.com/spf13/cobra"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/cli"
	"github.com/svnix-solutions/unpack/internal/cli/completion"
	"github.com/svnix-solutions/unpack/internal/cli/tui"
)

type statusOptions struct {
	machines []string
	output   string
}

func NewStatusCommand() *cobra.Command {
	opts := statusOptions{}
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show the certificate each machine's Caddy serves for each hostname, and the last error.",
		Long: `Show, for each hostname Caddy serves over HTTPS, the certificate each machine serves for it and the
machine's last attempt to obtain or renew one, with its error.

Machines check what they serve with a TLS handshake to their own Caddy. Attempts come from the logs of
their Caddy container since it started: a machine that loaded the certificate from cluster storage has
none.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			return status(cmd.Context(), uncli, opts)
		},
	}
	cmd.Flags().StringSliceVarP(&opts.machines, "machine", "m", nil,
		"Names or IDs of the machines to ask. Can be repeated. (default is every machine)")
	cmd.Flags().StringVarP(&opts.output, "output", "o", "",
		"Output format: 'json' or empty for a human-readable table.")
	completion.MachinesFlag(cmd)
	return cmd
}

func status(ctx context.Context, uncli *cli.CLI, opts statusOptions) error {
	if opts.output != "" && opts.output != "json" {
		return fmt.Errorf("unsupported output format '%s' (supported: json)", opts.output)
	}
	c, err := uncli.ConnectCluster(ctx)
	if err != nil {
		return fmt.Errorf("connect to cluster: %w", err)
	}
	defer c.Close()
	machines, err := c.Caddy.CertificateStatus(ctx, opts.machines)
	if err != nil {
		return err
	}
	return printStatus(os.Stdout, machines, opts.output, time.Now())
}

// statusRow is one hostname on one machine.
type statusRow struct {
	Hostname string `json:"hostname"`
	Machine  string `json:"machine"`
	// Error is the machine's own error, such as when it couldn't be reached.
	Error       string       `json:"error,omitempty"`
	Served      *servedCert  `json:"served,omitempty"`
	ServeError  string       `json:"serveError,omitempty"`
	LastAttempt *certAttempt `json:"lastAttempt,omitempty"`
	// Uploaded is the name of the uploaded certificate the machine serves for the hostname, if any.
	Uploaded string `json:"uploaded,omitempty"`
}

type servedCert struct {
	Subject   string    `json:"subject"`
	Names     []string  `json:"names"`
	Issuer    string    `json:"issuer"`
	NotBefore time.Time `json:"notBefore"`
	NotAfter  time.Time `json:"notAfter"`
	SHA256    string    `json:"sha256"`
}

type certAttempt struct {
	Time       time.Time  `json:"time"`
	Renewal    bool       `json:"renewal"`
	InProgress bool       `json:"inProgress"`
	Succeeded  bool       `json:"succeeded"`
	Error      string     `json:"error,omitempty"`
	Issuer     string     `json:"issuer,omitempty"`
	NextRetry  *time.Time `json:"nextRetry,omitempty"`
}

func servedView(s *pb.ServedCertificate) *servedCert {
	if s == nil {
		return nil
	}
	return &servedCert{Subject: s.Subject, Names: s.Names, Issuer: s.Issuer, NotBefore: s.NotBefore.AsTime(),
		NotAfter: s.NotAfter.AsTime(), SHA256: s.Sha256}
}

func attemptView(a *pb.CertificateAttempt) *certAttempt {
	if a == nil {
		return nil
	}
	v := &certAttempt{Time: a.Time.AsTime(), Renewal: a.Renewal, InProgress: a.InProgress, Succeeded: a.Succeeded,
		Error: a.Error, Issuer: a.Issuer}
	if a.NextRetry != nil {
		t := a.NextRetry.AsTime()
		v.NextRetry = &t
	}
	return v
}

func statusRows(machines []*pb.MachineCertificateStatus) []statusRow {
	var rows []statusRow
	for _, m := range machines {
		name := m.GetMetadata().GetMachineName()
		if e := m.GetMetadata().GetError(); e != "" {
			rows = append(rows, statusRow{Machine: name, Error: e})
			continue
		}
		if m.Unavailable != "" {
			rows = append(rows, statusRow{Machine: name, Error: m.Unavailable})
			continue
		}
		for _, h := range m.Hostnames {
			rows = append(rows, statusRow{Hostname: h.Hostname, Machine: name, Served: servedView(h.Served),
				ServeError: h.ServeError, LastAttempt: attemptView(h.LastAttempt), Uploaded: h.Uploaded})
		}
	}
	slices.SortFunc(rows, func(a, b statusRow) int {
		return strings.Compare(a.Hostname+"\x00"+a.Machine, b.Hostname+"\x00"+b.Machine)
	})
	return rows
}

func printStatus(out io.Writer, machines []*pb.MachineCertificateStatus, output string, now time.Time) error {
	rows := statusRows(machines)
	if output == "json" {
		if rows == nil {
			rows = []statusRow{}
		}
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(rows)
	}
	if len(rows) == 0 {
		_, err := fmt.Fprintln(out, "No machine runs Caddy, or no hostname is served over HTTPS.")
		return err
	}
	t := tui.NewTable()
	t.Headers("HOSTNAME", "MACHINE", "SERVING", "ISSUER", "EXPIRES", "LAST ATTEMPT")
	for _, r := range rows {
		if r.Error != "" {
			t.Row("-", r.Machine, "-", "-", "-", r.Error)
			continue
		}
		serving, issuer, expires := "no", "-", "-"
		if r.Served != nil {
			serving, issuer = shortFingerprint(r.Served.SHA256), r.Served.Issuer
			if r.Uploaded != "" {
				issuer += " (uploaded " + r.Uploaded + ")"
			}
			expires = formatExpiryAt(r.Served.NotAfter, now)
		} else if r.ServeError != "" {
			serving = "no: " + r.ServeError
		}
		t.Row(r.Hostname, r.Machine, serving, issuer, expires, formatAttempt(r.LastAttempt, now))
	}
	_, err := lipgloss.Fprintln(out, t)
	return err
}

func shortFingerprint(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func formatExpiryAt(expires, now time.Time) string {
	delta := expires.Sub(now)
	if delta <= 0 {
		return fmt.Sprintf("%s (expired %s ago)", expires.UTC().Format(time.DateOnly),
			strings.ToLower(units.HumanDuration(-delta)))
	}
	return fmt.Sprintf("%s (%s)", expires.UTC().Format(time.DateOnly), strings.ToLower(units.HumanDuration(delta)))
}

// formatAttempt describes the last attempt in one line, such as "failed 5 minutes ago, retrying in 2 minutes: ...".
func formatAttempt(a *certAttempt, now time.Time) string {
	if a == nil {
		return "-"
	}
	what := "obtain"
	if a.Renewal {
		what = "renewal"
	}
	ago := strings.ToLower(units.HumanDuration(now.Sub(a.Time))) + " ago"
	switch {
	case a.Succeeded:
		return fmt.Sprintf("%s succeeded %s", what, ago)
	case a.InProgress && a.Error == "":
		return fmt.Sprintf("%s started %s", what, ago)
	}
	s := fmt.Sprintf("%s failed %s", what, ago)
	if a.InProgress {
		s = fmt.Sprintf("%s in progress, failed %s", what, ago)
	}
	if a.NextRetry != nil {
		if d := a.NextRetry.Sub(now); d > 0 {
			s += ", retrying in " + strings.ToLower(units.HumanDuration(d))
		}
	}
	return s + ": " + a.Error
}
