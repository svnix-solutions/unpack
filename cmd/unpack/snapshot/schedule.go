package snapshot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/docker/go-units"
	"github.com/spf13/cobra"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/cli"
	"github.com/svnix-solutions/unpack/internal/cli/completion"
	"github.com/svnix-solutions/unpack/internal/cli/tui"
	"github.com/svnix-solutions/unpack/pkg/client"
	"google.golang.org/protobuf/types/known/durationpb"
)

type scheduleOptions struct {
	machine string
	target  string
	cron    string
	zone    string
	mode    string
	before  string
	after   string
	timeout time.Duration
	id      string
}

func newScheduleCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "schedule",
		Short: "Take snapshots on a schedule.",
		Long: `Take snapshots on a schedule.

The machine that holds a volume runs its schedules, so they keep running with no client connected. A run missed
while the machine was down runs once when it's back. Only one snapshot of a volume runs at a time: a run due while
another is going is skipped, and the skip is recorded. See the runs with 'unpack snapshot runs'.`,
	}

	opts := scheduleOptions{}
	add := &cobra.Command{
		Use:   "add VOLUME",
		Short: "Add a schedule, or change one with --id.",
		Long: `Add a schedule, or change one with --id.

--cron takes five fields (minute, hour, day of month, month, day of week) or @hourly, @daily, @weekly or @monthly,
in the --tz time zone:

  unpack snapshot schedule add pgdata --target s3 --cron '0 3 * * *' --tz Europe/Berlin --mode live \
    --before 'db: pg_dump -U postgres -f /var/lib/postgresql/data/dump.sql'`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			return addSchedule(cmd.Context(), uncli, args[0], opts)
		},
		ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]cobra.Completion,
			cobra.ShellCompDirective,
		) {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			return completion.Volumes(cmd.Context(), uncli, args, toComplete)
		},
	}
	add.Flags().StringVarP(&opts.machine, "machine", "m", "",
		"Machine that holds the volume. Needed when the name is on more than one machine.")
	add.Flags().StringVarP(&opts.target, "target", "t", "", "Target to upload the snapshots to.")
	add.Flags().StringVar(&opts.cron, "cron", "", "When to take a snapshot: five cron fields, or @daily and the like.")
	add.Flags().StringVar(&opts.zone, "tz", "UTC", "IANA time zone of the cron expression, such as Europe/Berlin.")
	add.Flags().StringVar(&opts.mode, "mode", "stop", "Consistency: stop or live.")
	add.Flags().StringVar(&opts.before, "before", "",
		"Run 'CONTAINER: COMMAND' before the copy. A failure aborts the snapshot.")
	add.Flags().StringVar(&opts.after, "after", "", "Run 'CONTAINER: COMMAND' after the copy.")
	add.Flags().DurationVar(&opts.timeout, "hook-timeout", 5*time.Minute, "How long each hook may run.")
	add.Flags().StringVar(&opts.id, "id", "", "ID of a schedule to change instead of adding one.")
	completion.MachinesFlag(add)

	ls := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List schedules and when they run next.",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			c, err := uncli.ConnectCluster(cmd.Context())
			if err != nil {
				return fmt.Errorf("connect to cluster: %w", err)
			}
			defer c.Close()
			schedules, err := c.ListSnapshotSchedules(cmd.Context())
			if err != nil {
				return err
			}
			if len(schedules) == 0 {
				fmt.Println("No schedules.")
				return nil
			}
			t := tui.NewTable()
			t.Headers("ID", "VOLUME", "MACHINE", "TARGET", "CRON", "TIME ZONE", "MODE", "NEXT RUN")
			for _, s := range schedules {
				next := "-"
				if len(s.NextRuns) > 0 {
					next = s.NextRuns[0].AsTime().Local().Format("2006-01-02 15:04 MST")
				}
				machine := s.MachineName
				if machine == "" {
					machine = s.MachineId
				}
				zone := s.TimeZone
				if zone == "" {
					zone = "UTC"
				}
				t.Row(s.Id, s.Volume, machine, s.Target, s.Cron, zone, modeName(s.Consistency)+hooksNote(s), next)
			}
			lipgloss.Println(t)
			return nil
		},
	}

	rm := &cobra.Command{
		Use:     "rm ID",
		Aliases: []string{"remove"},
		Short:   "Remove a schedule. Its snapshots and its runs' history stay.",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			c, err := uncli.ConnectCluster(cmd.Context())
			if err != nil {
				return fmt.Errorf("connect to cluster: %w", err)
			}
			defer c.Close()
			return c.DeleteSnapshotSchedule(cmd.Context(), args[0])
		},
	}
	cmd.AddCommand(add, ls, rm)
	return cmd
}

func addSchedule(ctx context.Context, uncli *cli.CLI, volume string, opts scheduleOptions) error {
	if opts.target == "" || opts.cron == "" {
		return errors.New("give --target and --cron")
	}
	s := &pb.SnapshotSchedule{Id: opts.id, Volume: volume, Target: opts.target, Cron: opts.cron}
	if opts.zone != "UTC" {
		s.TimeZone = opts.zone
	}
	switch opts.mode {
	case "stop":
		s.Consistency = pb.SnapshotConsistency_STOP
	case "live":
		s.Consistency = pb.SnapshotConsistency_LIVE
	default:
		return fmt.Errorf("--mode is stop or live, not %q", opts.mode)
	}
	var err error
	if s.Before, err = parseHook(opts.before); err != nil {
		return err
	}
	if s.After, err = parseHook(opts.after); err != nil {
		return err
	}
	for _, h := range []*pb.SnapshotHook{s.Before, s.After} {
		if h != nil {
			h.Timeout = durationpb.New(opts.timeout)
		}
	}

	c, err := uncli.ConnectCluster(ctx)
	if err != nil {
		return fmt.Errorf("connect to cluster: %w", err)
	}
	defer c.Close()
	if s.MachineName, err = findMachine(ctx, c, volume, opts.machine); err != nil {
		return err
	}
	s, err = c.PutSnapshotSchedule(ctx, s)
	if err != nil {
		return err
	}
	fmt.Printf("Schedule %s saved for %s on %s.\n", s.Id, s.Volume, s.MachineName)
	for i, t := range s.NextRuns {
		if i == 3 {
			break
		}
		fmt.Printf("  next: %s\n", t.AsTime().Local().Format("Mon 2006-01-02 15:04 MST"))
	}
	return nil
}

func modeName(c pb.SnapshotConsistency) string {
	if c == pb.SnapshotConsistency_LIVE {
		return "live"
	}
	return "stop"
}

func hooksNote(s *pb.SnapshotSchedule) string {
	if s.Before != nil || s.After != nil {
		return " + commands"
	}
	return ""
}

type runsOptions struct {
	machine  string
	schedule string
	limit    uint32
	logs     bool
}

func newRunsCommand() *cobra.Command {
	opts := runsOptions{}
	cmd := &cobra.Command{
		Use:   "runs [VOLUME]",
		Short: "List scheduled snapshot runs, newest first.",
		Long: `List scheduled snapshot runs, newest first.

Each machine keeps the runs of its own volumes' schedules. Without VOLUME or --machine, every machine that's up is
asked.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			volume := ""
			if len(args) == 1 {
				volume = args[0]
			}
			return listRuns(cmd.Context(), uncli, volume, opts)
		},
		ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]cobra.Completion,
			cobra.ShellCompDirective,
		) {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			return completion.Volumes(cmd.Context(), uncli, args, toComplete)
		},
	}
	cmd.Flags().StringVarP(&opts.machine, "machine", "m", "", "Only this machine's runs.")
	cmd.Flags().StringVar(&opts.schedule, "schedule", "", "Only this schedule's runs.")
	cmd.Flags().Uint32VarP(&opts.limit, "limit", "n", 20, "At most this many runs from each machine.")
	cmd.Flags().BoolVar(&opts.logs, "logs", false, "Print each run's log.")
	completion.MachinesFlag(cmd)
	return cmd
}

func listRuns(ctx context.Context, uncli *cli.CLI, volume string, opts runsOptions) error {
	c, err := uncli.ConnectCluster(ctx)
	if err != nil {
		return fmt.Errorf("connect to cluster: %w", err)
	}
	defer c.Close()

	var machines []string
	switch {
	case volume != "":
		m, err := findMachine(ctx, c, volume, opts.machine)
		if err != nil {
			return err
		}
		machines = []string{m}
	case opts.machine != "":
		machines = []string{opts.machine}
	default:
		if machines, err = upMachines(ctx, c); err != nil {
			return err
		}
	}

	req := &pb.ListSnapshotRunsRequest{Volume: volume, ScheduleId: opts.schedule, Limit: opts.limit, Logs: opts.logs}
	type machineRun struct {
		machine string
		run     *pb.SnapshotRun
	}
	var all []machineRun
	for _, m := range machines {
		runs, err := c.ListSnapshotRuns(ctx, m, req)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", m, err)
			continue
		}
		for _, r := range runs {
			all = append(all, machineRun{m, r})
		}
	}
	if len(all) == 0 {
		fmt.Println("No runs.")
		return nil
	}
	if opts.logs {
		for _, mr := range all {
			r := mr.run
			fmt.Printf("== %s  %s  %s on %s to %s\n", r.Started.AsTime().Local().Format("2006-01-02 15:04:05"),
				runStatus(r), r.Volume, mr.machine, r.Target)
			fmt.Print(r.Log)
			if r.Log == "" && r.Error != "" {
				fmt.Println(r.Error)
			}
		}
		return nil
	}
	t := tui.NewTable()
	t.Headers("STARTED", "STATUS", "VOLUME", "MACHINE", "TARGET", "SIZE", "NOTE")
	for _, mr := range all {
		r := mr.run
		size := "-"
		if r.Size > 0 {
			size = units.HumanSize(float64(r.Size))
		}
		var note []string
		if r.CatchUp {
			note = append(note, "catch-up, due "+r.Due.AsTime().Local().Format("01-02 15:04"))
		}
		if r.Error != "" {
			note = append(note, r.Error)
		}
		t.Row(r.Started.AsTime().Local().Format("2006-01-02 15:04"), runStatus(r), r.Volume, mr.machine, r.Target,
			size, strings.Join(note, "; "))
	}
	lipgloss.Println(t)
	return nil
}

func runStatus(r *pb.SnapshotRun) string {
	return strings.ToLower(strings.TrimPrefix(r.Status.String(), "SNAPSHOT_RUN_STATUS_"))
}

// upMachines returns the names of the machines that are up.
func upMachines(ctx context.Context, c *client.Client) ([]string, error) {
	members, err := c.ListMachines(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("list machines: %w", err)
	}
	var names []string
	for _, m := range members {
		if m.Machine != nil && m.State == pb.MachineMember_UP {
			names = append(names, m.Machine.Name)
		}
	}
	return names, nil
}
