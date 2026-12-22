package machine

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/spf13/cobra"
	"github.com/svnix-solutions/unpack/internal/cli"
	"github.com/svnix-solutions/unpack/internal/cli/tui"
	"github.com/svnix-solutions/unpack/pkg/client/upgrade"
)

type upgradeOptions struct {
	all     bool
	check   bool
	version string
	yes     bool
}

func NewUpgradeCommand() *cobra.Command {
	opts := upgradeOptions{}
	cmd := &cobra.Command{
		Use:   "upgrade [MACHINE]",
		Short: "Upgrade unpackd on a machine, or on all of them, to a newer release.",
		Long: `Upgrade unpackd on a machine, or on all of them, to a newer release.

The machine downloads the release for its architecture from GitHub, checks it
against the release's checksums, then replaces unpackd and restarts it. On
Flatcar, it replaces unpackd's system extension image instead. If the new
unpackd doesn't come up, the machine goes back to the old one. Containers
keep running; the machine's cluster DNS and API pause for a few seconds.

With --all, machines upgrade one at a time, each once the one before is back,
and the machine this command connects through goes last. It stops at the first
failure. Machines that are down, already up to date, or can't upgrade
themselves (such as unpackd installed by a package manager) are skipped.

Upgrades only go to newer versions.`,
		Example: `  # Show each machine's version and the newer releases.
  unpack machine upgrade --check

  # Upgrade one machine to the newest release.
  unpack machine upgrade node-1

  # Upgrade all machines to a version, without asking.
  unpack machine upgrade --all --version 0.2.0 --yes`,
		Args: cobra.MaximumNArgs(1),
		PreRun: func(cmd *cobra.Command, args []string) {
			cli.BindEnvToFlag(cmd, "yes", "UNPACK_AUTO_CONFIRM")
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			switch {
			case opts.check && (opts.all || len(args) > 0):
				return errors.New("--check shows every machine: give no machine and no --all")
			case !opts.check && opts.all == (len(args) > 0):
				return errors.New("give a machine to upgrade, or --all")
			}
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			machine := ""
			if len(args) > 0 {
				machine = args[0]
			}
			return upgradeMachines(cmd.Context(), uncli, machine, opts)
		},
	}
	cmd.Flags().BoolVar(&opts.all, "all", false, "Upgrade every machine, one at a time.")
	cmd.Flags().BoolVar(&opts.check, "check", false, "Show each machine's version and the newer releases, and upgrade nothing.")
	cmd.Flags().StringVar(&opts.version, "version", "", "Version to upgrade to. Default is the newest release.")
	cmd.Flags().BoolVarP(&opts.yes, "yes", "y", false,
		"Auto-confirm the upgrade. Should be explicitly set when running non-interactively,\n"+
			"e.g., in CI/CD pipelines. [$UNPACK_AUTO_CONFIRM]")
	return cmd
}

func upgradeMachines(ctx context.Context, uncli *cli.CLI, nameOrID string, opts upgradeOptions) error {
	client, err := uncli.ConnectCluster(ctx)
	if err != nil {
		return fmt.Errorf("connect to cluster: %w", err)
	}
	defer client.Close()

	machines, err := upgrade.Machines(ctx, client)
	if err != nil {
		return err
	}
	if opts.check {
		printVersions(machines)
		return nil
	}

	if nameOrID != "" {
		var m *upgrade.Machine
		for i := range machines {
			if machines[i].ID == nameOrID || machines[i].Name == nameOrID {
				m = &machines[i]
			}
		}
		if m == nil {
			return fmt.Errorf("machine '%s' not found", nameOrID)
		}
		machines = []upgrade.Machine{*m}
		if !m.Up || !m.CanUpgrade {
			return errors.New(m.Reason)
		}
	}

	plan, err := upgrade.PlanAll(machines, opts.version)
	if err != nil {
		if nameOrID != "" && opts.version == "" {
			return fmt.Errorf("unpackd %s on %s is already the newest release", machines[0].Version, machines[0].Name)
		}
		return err
	}
	steps := plan.Upgrades()
	if len(steps) == 0 {
		if nameOrID != "" {
			return errors.New(plan.Steps[0].Skip)
		}
		fmt.Println(formatUpgradePlan(plan))
		fmt.Println("No machine to upgrade.")
		return nil
	}

	fmt.Println(formatUpgradePlan(plan))
	if !opts.yes {
		if !tui.IsTerminalAvailable() {
			return cli.Cancelled("Upgrade cancelled: can't ask to confirm in non-interactive mode. Use --yes or set " +
				"UNPACK_AUTO_CONFIRM=true")
		}
		title := fmt.Sprintf("Upgrade %d machines to %s?", len(steps), plan.Version)
		if len(steps) == 1 {
			title = fmt.Sprintf("Upgrade %s to %s?", tui.NameStyle.Render(steps[0].Machine.Name), plan.Version)
		}
		ok, err := tui.Confirm(ctx, title)
		if err != nil || !ok {
			return cli.Cancelled("Upgrade cancelled.")
		}
	}

	return plan.RunAll(ctx, client, upgrade.DefaultTimeout, func(e upgrade.Event) {
		name := tui.NameStyle.Render(e.Machine.Name)
		switch {
		case e.Status == nil && e.Err == nil:
			fmt.Printf("Upgrading %s from %s to %s...\n", name, e.Machine.Version, plan.Version)
		case e.Err == nil:
			fmt.Printf("%s runs unpackd %s.\n", name, e.Status.ToVersion)
		case e.Status != nil && e.Status.RolledBack:
			fmt.Printf("%s: %v\n", name, e.Err)
		default:
			fmt.Printf("%s didn't upgrade: %v\n", name, e.Err)
		}
	})
}

func formatUpgradePlan(p upgrade.Plan) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Upgrade unpackd to %s:\n", p.Version)
	for _, s := range p.Steps {
		if s.Skip == "" {
			fmt.Fprintf(&b, "  %s %s → %s\n", tui.NameStyle.Render(s.Machine.Name), s.Machine.Version, p.Version)
		} else {
			fmt.Fprintf(&b, "  %s %s\n", tui.Faint.Render(s.Machine.Name+" skipped:"), tui.Faint.Render(s.Skip))
		}
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func printVersions(machines []upgrade.Machine) {
	t := tui.NewTable()
	t.Headers("NAME", "VERSION", "NEWER RELEASES", "NOTE")
	for _, m := range machines {
		releases := make([]string, len(m.Releases))
		for i, r := range m.Releases {
			releases[i] = r.Version
		}
		newer := strings.Join(releases, ", ")
		if newer == "" && m.Reason == "" {
			newer = "up to date"
		}
		t.Row(m.Name, m.Version, newer, m.Reason)
	}
	lipgloss.Println(t)
}
