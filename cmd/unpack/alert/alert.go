// Package alert is the 'unpack alert' command: alert rules, overrides, channels and the alerts themselves.
package alert

import (
	"context"
	"fmt"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/spf13/cobra"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/cli"
	"github.com/svnix-solutions/unpack/internal/cli/tui"
	"github.com/svnix-solutions/unpack/pkg/client"
)

func NewRootCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "alert",
		Short: "Alert rules, channels and alerts.",
		Long: `Alert rules, channels and alerts.

The machines check the rules themselves, so alerts keep coming with no client connected. Each machine checks its
own CPU, memory, disks, containers and scheduled snapshots; the up machine with the lowest ID checks for machines
that are down and services that are degraded. An alert sends one notification when it starts and one when it ends.

Every rule is on by default. Add a channel to get notifications:

  unpack alert channel add-slack ops --url https://hooks.slack.com/services/...`,
	}
	cmd.AddCommand(newListCommand(), newChannelCommand(), newRulesCommand(), newOverrideCommand())
	return cmd
}

func connect(ctx context.Context, cmd *cobra.Command) (*client.Client, error) {
	uncli := cmd.Context().Value("cli").(*cli.CLI)
	c, err := uncli.ConnectCluster(ctx)
	if err != nil {
		return nil, fmt.Errorf("connect to cluster: %w", err)
	}
	return c, nil
}

func newListCommand() *cobra.Command {
	var firing bool
	var limit int
	cmd := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List alerts: firing ones first, then the last 30 days.",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := connect(cmd.Context(), cmd)
			if err != nil {
				return err
			}
			defer c.Close()
			alerts, err := c.ListAlerts(cmd.Context(), &pb.ListAlertsRequest{FiringOnly: firing, Limit: int32(limit)})
			if err != nil {
				return err
			}
			if len(alerts) == 0 {
				fmt.Println("No alerts.")
				return nil
			}
			t := tui.NewTable()
			t.Headers("STATE", "SEVERITY", "STARTED", "ENDED", "SUMMARY", "SENT")
			for _, a := range alerts {
				ended := "-"
				if a.Resolved != nil {
					ended = a.Resolved.AsTime().Local().Format("2006-01-02 15:04")
				}
				t.Row(stateName(a.State), severityName(a.Severity), a.Started.AsTime().Local().Format("2006-01-02 15:04"),
					ended, a.Summary, deliveries(a))
			}
			lipgloss.Println(t)
			return nil
		},
	}
	cmd.Flags().BoolVar(&firing, "firing", false, "Only alerts that are firing.")
	cmd.Flags().IntVar(&limit, "limit", 50, "At most this many alerts.")
	return cmd
}

func stateName(s pb.Alert_State) string {
	switch s {
	case pb.Alert_ALERT_FIRING:
		return "firing"
	case pb.Alert_ALERT_RESOLVED:
		return "resolved"
	case pb.Alert_ALERT_EVENT:
		return "event"
	}
	return "-"
}

func severityName(s pb.AlertSeverity) string {
	switch s {
	case pb.AlertSeverity_ALERT_CRITICAL:
		return "critical"
	case pb.AlertSeverity_ALERT_WARNING:
		return "warning"
	}
	return "all"
}

// deliveries sums up an alert's notifications per channel: sent, pending or failed.
func deliveries(a *pb.Alert) string {
	if len(a.Notifications) == 0 {
		return "-"
	}
	last := map[string]pb.AlertNotification_Status{}
	var order []string
	for _, n := range a.Notifications {
		prev, seen := last[n.Channel]
		if !seen {
			order = append(order, n.Channel)
		}
		// A failure or a pending message matters more than an earlier success.
		if !seen || n.Status != pb.AlertNotification_DELIVERY_SENT || prev == pb.AlertNotification_DELIVERY_SENT {
			last[n.Channel] = n.Status
		}
	}
	parts := make([]string, 0, len(order))
	for _, ch := range order {
		s := "sent"
		switch last[ch] {
		case pb.AlertNotification_DELIVERY_PENDING:
			s = "pending"
		case pb.AlertNotification_DELIVERY_FAILED:
			s = "failed"
		}
		parts = append(parts, ch+" "+s)
	}
	return strings.Join(parts, ", ")
}

func formatDuration(seconds int64) string {
	d := time.Duration(seconds) * time.Second
	switch {
	case d == 0:
		return "0s"
	case d%time.Hour == 0:
		return fmt.Sprintf("%dh", d/time.Hour)
	case d%time.Minute == 0:
		return fmt.Sprintf("%dm", d/time.Minute)
	}
	return d.String()
}
