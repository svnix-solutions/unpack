package alert

import (
	"fmt"

	"charm.land/lipgloss/v2"
	"github.com/spf13/cobra"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/cli/tui"
	"google.golang.org/protobuf/proto"
)

func newOverrideCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "override",
		Short: "Give a machine or a service its own alert rules.",
		Long: `Give a machine or a service its own alert rules.

A machine can have its own cpu, memory and disk limits. A service can have its own restart_loop, container_down
and service_degraded rules, or turn them off. A rule without an override uses the cluster's.`,
	}

	ls := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List overrides.",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := connect(cmd.Context(), cmd)
			if err != nil {
				return err
			}
			defer c.Close()
			o, err := c.AlertOverrides(cmd.Context())
			if err != nil {
				return err
			}
			if len(o.Machines)+len(o.Services) == 0 {
				fmt.Println("No overrides.")
				return nil
			}
			t := tui.NewTable()
			t.Headers("FOR", "RULE", "STATE", "SETTINGS")
			for _, m := range o.Machines {
				who := "machine " + m.MachineName
				if m.Cpu != nil {
					t.Row(who, "cpu", onOff(m.Cpu.Enabled), thresholdText(m.Cpu))
				}
				if m.Memory != nil {
					t.Row(who, "memory", onOff(m.Memory.Enabled), thresholdText(m.Memory))
				}
				if m.Disk != nil {
					t.Row(who, "disk", onOff(m.Disk.Enabled), diskText(m.Disk))
				}
			}
			for _, s := range o.Services {
				who := "service " + s.Service
				if s.RestartLoop != nil {
					t.Row(who, "restart_loop", onOff(s.RestartLoop.Enabled), restartText(s.RestartLoop))
				}
				if s.ContainerDown != nil {
					t.Row(who, "container_down", onOff(s.ContainerDown.Enabled),
						"for="+formatDuration(s.ContainerDown.ForSeconds))
				}
				if s.ServiceDegraded != nil {
					t.Row(who, "service_degraded", onOff(s.ServiceDegraded.Enabled),
						"for="+formatDuration(s.ServiceDegraded.ForSeconds))
				}
				if s.JobFailed != nil {
					t.Row(who, "job_failed", onOff(s.JobFailed.Enabled), "")
				}
			}
			lipgloss.Println(t)
			return nil
		},
	}

	machine := &cobra.Command{
		Use:   "machine MACHINE RULE [on|off] [KEY=VALUE...|clear]",
		Short: "Set a machine's own cpu, memory or disk rule. 'clear' goes back to the cluster's.",
		Long: "Set a machine's own cpu, memory or disk rule. 'clear' goes back to the cluster's.\n\n" +
			"Example:\n\n  unpack alert override machine db-1 disk warning=90 critical=97",
		Args: cobra.MinimumNArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect(cmd.Context(), cmd)
			if err != nil {
				return err
			}
			defer c.Close()
			settings, err := c.AlertSettings(cmd.Context())
			if err != nil {
				return err
			}
			all, err := c.AlertOverrides(cmd.Context())
			if err != nil {
				return err
			}
			o := &pb.MachineAlertOverride{Machine: args[0]}
			for _, m := range all.Machines {
				if m.MachineName == args[0] || m.MachineId == args[0] {
					o = proto.Clone(m).(*pb.MachineAlertOverride)
					o.Machine = args[0]
				}
			}
			clear := len(args) == 3 && args[2] == "clear"
			switch args[1] {
			case "cpu":
				o.Cpu = overrideOf(o.Cpu, settings.Cpu, clear)
				err = applyArgsUnless(clear, args[2:], o.Cpu, thresholdKeysOf(o.Cpu))
			case "memory":
				o.Memory = overrideOf(o.Memory, settings.Memory, clear)
				err = applyArgsUnless(clear, args[2:], o.Memory, thresholdKeysOf(o.Memory))
			case "disk":
				o.Disk = overrideOf(o.Disk, settings.Disk, clear)
				err = applyArgsUnless(clear, args[2:], o.Disk, diskKeysOf(o.Disk))
			default:
				return fmt.Errorf("a machine can override cpu, memory or disk, not %q", args[1])
			}
			if err != nil {
				return err
			}
			_, err = c.SetMachineAlertOverride(cmd.Context(), o)
			return err
		},
	}

	service := &cobra.Command{
		Use:   "service SERVICE RULE [on|off] [KEY=VALUE...|clear]",
		Short: "Set a service's own restart_loop, container_down or service_degraded rule, or a job's job_failed. 'clear' goes back to the cluster's.",
		Long: "Set a service's own restart_loop, container_down or service_degraded rule, or a scheduled job's " +
			"job_failed. 'clear' goes back to the cluster's.\n\nExamples: a batch service whose containers exit when " +
			"they're done, and a job whose failures don't matter:\n\n" +
			"  unpack alert override service batch container_down off\n" +
			"  unpack alert override service cache-warm job_failed off",
		Args: cobra.MinimumNArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect(cmd.Context(), cmd)
			if err != nil {
				return err
			}
			defer c.Close()
			settings, err := c.AlertSettings(cmd.Context())
			if err != nil {
				return err
			}
			all, err := c.AlertOverrides(cmd.Context())
			if err != nil {
				return err
			}
			o := &pb.ServiceAlertOverride{Service: args[0]}
			for _, s := range all.Services {
				if s.Service == args[0] {
					o = proto.Clone(s).(*pb.ServiceAlertOverride)
				}
			}
			clear := len(args) == 3 && args[2] == "clear"
			switch args[1] {
			case "restart_loop":
				o.RestartLoop = overrideOf(o.RestartLoop, settings.RestartLoop, clear)
				err = applyArgsUnless(clear, args[2:], o.RestartLoop, restartKeysOf(o.RestartLoop))
			case "container_down":
				o.ContainerDown = overrideOf(o.ContainerDown, settings.ContainerDown, clear)
				err = applyArgsUnless(clear, args[2:], o.ContainerDown, ruleKeysOf(o.ContainerDown))
			case "service_degraded":
				o.ServiceDegraded = overrideOf(o.ServiceDegraded, settings.ServiceDegraded, clear)
				err = applyArgsUnless(clear, args[2:], o.ServiceDegraded, ruleKeysOf(o.ServiceDegraded))
			case "job_failed":
				o.JobFailed = overrideOf(o.JobFailed, settings.JobFailed, clear)
				err = applyArgsUnless(clear, args[2:], o.JobFailed, nil)
			default:
				return fmt.Errorf("a service can override restart_loop, container_down or service_degraded, and a "+
					"job job_failed, not %q", args[1])
			}
			if err != nil {
				return err
			}
			_, err = c.SetServiceAlertOverride(cmd.Context(), o)
			return err
		},
	}
	cmd.AddCommand(ls, machine, service)
	return cmd
}

// overrideOf is the rule to change: the existing override, else a copy of the cluster's rule. Nil when clearing.
func overrideOf[T proto.Message](current, cluster T, clear bool) T {
	var zero T
	if clear {
		return zero
	}
	if !isNil(current) {
		return current
	}
	return proto.Clone(cluster).(T)
}

func isNil[T proto.Message](m T) bool {
	return !m.ProtoReflect().IsValid()
}

func applyArgsUnless(clear bool, args []string, rule enabler, keys map[string]setter) error {
	if clear {
		return nil
	}
	return applyArgs(args, rule, keys)
}

// The *Of variants accept a nil rule, which only happens when clearing, when they aren't used.

func thresholdKeysOf(t *pb.AlertThreshold) map[string]setter {
	if t == nil {
		return nil
	}
	return thresholdKeys(t)
}

func diskKeysOf(d *pb.DiskAlertRule) map[string]setter {
	if d == nil {
		return nil
	}
	return diskKeys(d)
}

func restartKeysOf(r *pb.RestartLoopRule) map[string]setter {
	if r == nil {
		return nil
	}
	return restartKeys(r)
}

func ruleKeysOf(r *pb.AlertRule) map[string]setter {
	if r == nil {
		return nil
	}
	return ruleKeys(r)
}
