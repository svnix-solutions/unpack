package machine

import (
	"context"
	"fmt"
	"strings"

	"github.com/docker/compose/v2/pkg/progress"
	"github.com/spf13/cobra"
	"github.com/svnix-solutions/unpack/internal/cli"
	"github.com/svnix-solutions/unpack/internal/cli/tui"
	"github.com/svnix-solutions/unpack/pkg/client/drain"
)

type drainOptions struct {
	stopPinned bool
	yes        bool
}

func NewDrainCommand() *cobra.Command {
	opts := drainOptions{}
	cmd := &cobra.Command{
		Use:   "drain MACHINE",
		Short: "Move containers and jobs off a machine before maintenance.",
		Long: `Move containers and jobs off a machine before maintenance.

The machine is marked as draining first, so deploys place no new containers or
jobs on it. Then a plan shows what happens to what's there:
  - replicated services' containers move to other machines;
  - jobs move to other machines;
  - global services, such as Caddy, keep running there;
  - services and jobs that can't move, such as ones with a volume on the machine,
    are pinned: --stop-pinned stops their containers there and pauses the jobs
    until the machine resumes. Without it, the drain is cancelled.

Resume the machine with 'unpack machine resume'. Nothing moves back on its own:
the next deploy spreads containers again.`,
		Example: `  # Drain a machine, confirming the plan.
  unpack machine drain node-1

  # Drain it without asking, stopping what can't move.
  unpack machine drain node-1 --stop-pinned --yes`,
		Args: cobra.ExactArgs(1),
		PreRun: func(cmd *cobra.Command, args []string) {
			cli.BindEnvToFlag(cmd, "yes", "UNPACK_AUTO_CONFIRM")
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			return drainMachine(cmd.Context(), uncli, args[0], opts)
		},
	}
	cmd.Flags().BoolVar(&opts.stopPinned, "stop-pinned", false,
		"Stop the containers of services that can't move, and pause the jobs that can't, until the machine resumes.")
	cmd.Flags().BoolVarP(&opts.yes, "yes", "y", false,
		"Auto-confirm the drain plan. Should be explicitly set when running non-interactively,\n"+
			"e.g., in CI/CD pipelines. [$UNPACK_AUTO_CONFIRM]")
	return cmd
}

func drainMachine(ctx context.Context, uncli *cli.CLI, nameOrID string, opts drainOptions) error {
	client, err := uncli.ConnectCluster(ctx)
	if err != nil {
		return fmt.Errorf("connect to cluster: %w", err)
	}
	defer client.Close()

	plan, err := drain.Start(ctx, client, nameOrID)
	if err != nil {
		return err
	}
	name := plan.Machine.Name
	cancel := func(msg string) error {
		if err := drain.Cancel(context.WithoutCancel(ctx), client, plan); err != nil {
			return fmt.Errorf("%s, but the machine is still draining: %w", msg, err)
		}
		if plan.AlreadyDraining {
			return cli.Cancelled(msg + ". The machine is still draining from before.")
		}
		return cli.Cancelled(msg + ". " + name + " is active again.")
	}

	fmt.Println(formatDrainPlan(plan))

	interactive := !opts.yes && tui.IsTerminalAvailable()
	if plan.HasPinned() && !opts.stopPinned {
		if !interactive {
			return cancel("Drain cancelled: some services or jobs can't move. Run it again with --stop-pinned to " +
				"stop them until the machine resumes")
		}
		ok, err := tui.ConfirmDanger(ctx, "Stop what can't move until "+name+" resumes?")
		if err != nil || !ok {
			return cancel("Drain cancelled")
		}
		opts.stopPinned = true
	} else if !opts.yes {
		if !interactive {
			return cancel("Drain cancelled: can't ask to confirm the plan in non-interactive mode. Use --yes or set " +
				"UNPACK_AUTO_CONFIRM=true")
		}
		ok, err := tui.Confirm(ctx, "Drain "+tui.NameStyle.Render(name)+"?")
		if err != nil || !ok {
			return cancel("Drain cancelled")
		}
	}

	err = progress.RunWithTitle(ctx, func(ctx context.Context) error {
		return plan.Execute(ctx, client, opts.stopPinned)
	}, uncli.ProgressOut(), "Draining "+tui.NameStyle.Render(name))
	if err != nil {
		fmt.Println()
		return fmt.Errorf("%w\n%s is draining, with the errors above. Run 'unpack machine drain %s' again to retry, "+
			"or 'unpack machine resume %s'", err, name, name, name)
	}

	fmt.Println()
	fmt.Printf("%s is draining. Resume it with 'unpack machine resume %s'.\n", tui.NameStyle.Render(name), name)
	return nil
}

func formatDrainPlan(p *drain.Plan) string {
	var b strings.Builder
	name := tui.NameStyle.Render(p.Machine.Name)
	fmt.Fprintf(&b, "Drain plan for %s %s\n", name, tui.Faint.Render("(draining, deploys place nothing new on it)"))
	if p.Empty() && len(p.Stays) == 0 {
		b.WriteString(tui.Faint.Render("Nothing runs on it.") + "\n")
	}
	for _, sp := range p.Moves {
		fmt.Fprintf(&b, "%s move service %s\n", tui.BoldYellow.Render("~"), tui.NameStyle.Render(sp.ServiceName))
		for _, op := range sp.Operations {
			b.WriteString("    " + op.Format() + "\n")
		}
	}
	for _, j := range p.Jobs {
		fmt.Fprintf(&b, "%s move job %s %s %s\n", tui.BoldYellow.Render("~"), tui.NameStyle.Render(j.Job.Name),
			tui.Faint.Render("to"), j.MachineName)
	}
	for _, s := range p.Stays {
		fmt.Fprintf(&b, "%s keep global service %s %s\n", tui.Faint.Render("="), tui.NameStyle.Render(s.Name),
			tui.Faint.Render("running on "+p.Machine.Name))
	}
	for _, s := range p.Pinned {
		n := len(s.Containers)
		what := "container"
		if n != 1 {
			what = "containers"
		}
		fmt.Fprintf(&b, "%s can't move service %s: %s. Stopping it stops its %d %s there\n",
			tui.BoldRed.Render("!"), tui.NameStyle.Render(s.Name), s.Reason, n, what)
	}
	for _, j := range p.PinnedJobs {
		fmt.Fprintf(&b, "%s can't move job %s: %s. Stopping it pauses the job\n", tui.BoldRed.Render("!"),
			tui.NameStyle.Render(j.Name), j.Reason)
	}
	for _, w := range p.Warnings {
		fmt.Fprintf(&b, "%s %s\n", tui.BoldYellow.Render("Warning:"), w)
	}
	return b.String()
}

func NewResumeCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "resume MACHINE",
		Short: "Make a draining machine active again.",
		Long: `Make a draining machine active again.

Starts the containers the drain stopped and unpauses the jobs it paused. Nothing
else moves back: the next deploy spreads containers again.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			return resumeMachine(cmd.Context(), uncli, args[0])
		},
	}
	return cmd
}

func resumeMachine(ctx context.Context, uncli *cli.CLI, nameOrID string) error {
	client, err := uncli.ConnectCluster(ctx)
	if err != nil {
		return fmt.Errorf("connect to cluster: %w", err)
	}
	defer client.Close()

	r, err := drain.Resume(ctx, client, nameOrID)
	if r != nil {
		for _, c := range r.Started {
			fmt.Printf("Started container %s of service %s.\n", shortID(c.ContainerId),
				tui.NameStyle.Render(c.ServiceName))
		}
		for _, j := range r.Unpaused {
			fmt.Printf("Unpaused job %s.\n", tui.NameStyle.Render(j))
		}
	}
	if err != nil {
		return err
	}
	fmt.Printf("%s is active again.\n", tui.NameStyle.Render(r.Machine.Name))
	return nil
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}
