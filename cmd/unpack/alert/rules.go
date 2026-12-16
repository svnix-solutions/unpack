package alert

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/spf13/cobra"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/cli/tui"
	"google.golang.org/protobuf/proto"
)

const settingsHelp = `Each rule takes 'on' or 'off' and settings as key=value:

  machine_down      for=2m
  cpu, memory       percent=90 for=10m
  disk              warning=85 critical=95
  restart_loop      restarts=3 window=10m
  container_down    for=5m
  service_degraded  for=5m
  certificate_expiry  warning=14 critical=3   (days)
  snapshot_failed, deploy_failed, build_failed, job_failed   (on or off only)`

func newRulesCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "rules",
		Short: "Show the alert rules, or change them with 'set'.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := connect(cmd.Context(), cmd)
			if err != nil {
				return err
			}
			defer c.Close()
			s, err := c.AlertSettings(cmd.Context())
			if err != nil {
				return err
			}
			if s.ClusterName != "" {
				fmt.Printf("Cluster name in notifications: %s\n", s.ClusterName)
			}
			t := tui.NewTable()
			t.Headers("RULE", "STATE", "SETTINGS")
			for _, r := range ruleRows(s) {
				t.Row(r[0], r[1], r[2])
			}
			lipgloss.Println(t)
			return nil
		},
	}

	set := &cobra.Command{
		Use:   "set RULE [on|off] [KEY=VALUE...]",
		Short: "Change a rule.",
		Long:  "Change a rule.\n\n" + settingsHelp + "\n\nExample:\n\n  unpack alert rules set cpu percent=95 for=15m",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect(cmd.Context(), cmd)
			if err != nil {
				return err
			}
			defer c.Close()
			s, err := c.AlertSettings(cmd.Context())
			if err != nil {
				return err
			}
			if err := applyRule(s, args[0], args[1:]); err != nil {
				return err
			}
			if _, err = c.SetAlertSettings(cmd.Context(), s); err != nil {
				return err
			}
			fmt.Printf("Rule %s saved.\n", args[0])
			return nil
		},
	}

	name := &cobra.Command{
		Use:   "cluster-name NAME",
		Short: "Set the cluster's name shown in notifications. An empty name removes it.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect(cmd.Context(), cmd)
			if err != nil {
				return err
			}
			defer c.Close()
			s, err := c.AlertSettings(cmd.Context())
			if err != nil {
				return err
			}
			s.ClusterName = args[0]
			_, err = c.SetAlertSettings(cmd.Context(), s)
			return err
		},
	}
	cmd.AddCommand(set, name)
	return cmd
}

func onOff(enabled bool) string {
	if enabled {
		return "on"
	}
	return "off"
}

func ruleRows(s *pb.AlertSettings) [][3]string {
	return [][3]string{
		{"machine_down", onOff(s.MachineDown.Enabled), "for=" + formatDuration(s.MachineDown.ForSeconds)},
		{"cpu", onOff(s.Cpu.Enabled), thresholdText(s.Cpu)},
		{"memory", onOff(s.Memory.Enabled), thresholdText(s.Memory)},
		{"disk", onOff(s.Disk.Enabled), diskText(s.Disk)},
		{"restart_loop", onOff(s.RestartLoop.Enabled), restartText(s.RestartLoop)},
		{"container_down", onOff(s.ContainerDown.Enabled), "for=" + formatDuration(s.ContainerDown.ForSeconds)},
		{"service_degraded", onOff(s.ServiceDegraded.Enabled), "for=" + formatDuration(s.ServiceDegraded.ForSeconds)},
		{"snapshot_failed", onOff(s.SnapshotFailed.Enabled), ""},
		{"deploy_failed", onOff(s.DeployFailed.Enabled), ""},
		{"build_failed", onOff(s.BuildFailed.Enabled), ""},
		{"job_failed", onOff(s.JobFailed.GetEnabled()), ""},
		{"certificate_expiry", onOff(s.CertificateExpiry.GetEnabled()), certText(s.CertificateExpiry)},
	}
}

func thresholdText(t *pb.AlertThreshold) string {
	return fmt.Sprintf("percent=%g for=%s", t.Percent, formatDuration(t.ForSeconds))
}

func diskText(d *pb.DiskAlertRule) string {
	return fmt.Sprintf("warning=%g critical=%g", d.WarningPercent, d.CriticalPercent)
}

func certText(r *pb.CertificateExpiryRule) string {
	return fmt.Sprintf("warning=%dd critical=%dd", r.GetWarningDays(), r.GetCriticalDays())
}

func restartText(r *pb.RestartLoopRule) string {
	return fmt.Sprintf("restarts=%d window=%s", r.Restarts, formatDuration(r.WindowSeconds))
}

// applyRule changes one rule of s from 'on', 'off' and key=value arguments.
func applyRule(s *pb.AlertSettings, rule string, args []string) error {
	switch rule {
	case "machine_down":
		return applyArgs(args, s.MachineDown, ruleKeys(s.MachineDown))
	case "cpu":
		return applyArgs(args, s.Cpu, thresholdKeys(s.Cpu))
	case "memory":
		return applyArgs(args, s.Memory, thresholdKeys(s.Memory))
	case "disk":
		return applyArgs(args, s.Disk, diskKeys(s.Disk))
	case "restart_loop":
		return applyArgs(args, s.RestartLoop, restartKeys(s.RestartLoop))
	case "container_down":
		return applyArgs(args, s.ContainerDown, ruleKeys(s.ContainerDown))
	case "service_degraded":
		return applyArgs(args, s.ServiceDegraded, ruleKeys(s.ServiceDegraded))
	case "snapshot_failed":
		return applyArgs(args, s.SnapshotFailed, nil)
	case "deploy_failed":
		return applyArgs(args, s.DeployFailed, nil)
	case "build_failed":
		return applyArgs(args, s.BuildFailed, nil)
	case "job_failed":
		if s.JobFailed == nil {
			s.JobFailed = &pb.AlertRule{Enabled: true}
		}
		return applyArgs(args, s.JobFailed, nil)
	case "certificate_expiry":
		if s.CertificateExpiry == nil {
			s.CertificateExpiry = &pb.CertificateExpiryRule{}
		}
		r := s.CertificateExpiry
		return applyArgs(args, r, map[string]setter{"warning": days(&r.WarningDays), "critical": days(&r.CriticalDays)})
	}
	return fmt.Errorf("unknown rule %q\n\n%s", rule, settingsHelp)
}

// enabler is a rule with an on/off switch.
type enabler interface {
	proto.Message
	GetEnabled() bool
}

type setter func(string) error

func applyArgs(args []string, rule enabler, keys map[string]setter) error {
	for _, a := range args {
		switch a {
		case "on", "off":
			setEnabled(rule, a == "on")
			continue
		}
		k, v, ok := strings.Cut(a, "=")
		set, known := keys[k]
		if !ok || !known {
			return fmt.Errorf("unknown setting %q\n\n%s", a, settingsHelp)
		}
		if err := set(v); err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
	}
	return nil
}

func setEnabled(rule enabler, on bool) {
	switch r := rule.(type) {
	case *pb.AlertRule:
		r.Enabled = on
	case *pb.AlertThreshold:
		r.Enabled = on
	case *pb.DiskAlertRule:
		r.Enabled = on
	case *pb.RestartLoopRule:
		r.Enabled = on
	case *pb.CertificateExpiryRule:
		r.Enabled = on
	}
}

func seconds(dst *int64) setter {
	return func(v string) error {
		d, err := time.ParseDuration(v)
		if err != nil {
			return err
		}
		*dst = int64(d / time.Second)
		return nil
	}
}

func days(dst *int32) setter {
	return func(v string) error {
		n, err := strconv.ParseInt(strings.TrimSuffix(v, "d"), 10, 32)
		*dst = int32(n)
		return err
	}
}

func number(dst *float64) setter {
	return func(v string) error {
		f, err := strconv.ParseFloat(strings.TrimSuffix(v, "%"), 64)
		*dst = f
		return err
	}
}

func ruleKeys(r *pb.AlertRule) map[string]setter {
	return map[string]setter{"for": seconds(&r.ForSeconds)}
}

func thresholdKeys(t *pb.AlertThreshold) map[string]setter {
	return map[string]setter{"percent": number(&t.Percent), "for": seconds(&t.ForSeconds)}
}

func diskKeys(d *pb.DiskAlertRule) map[string]setter {
	return map[string]setter{"warning": number(&d.WarningPercent), "critical": number(&d.CriticalPercent)}
}

func restartKeys(r *pb.RestartLoopRule) map[string]setter {
	return map[string]setter{
		"restarts": func(v string) error {
			n, err := strconv.Atoi(v)
			r.Restarts = int32(n)
			return err
		},
		"window": seconds(&r.WindowSeconds),
	}
}
