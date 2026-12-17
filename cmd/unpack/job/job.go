// Package job is the 'unpack job' command: scheduled jobs, which run a container on a cron schedule.
package job

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/spf13/cobra"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/cli"
	"github.com/svnix-solutions/unpack/internal/cli/tui"
	"github.com/svnix-solutions/unpack/pkg/api"
	"github.com/svnix-solutions/unpack/pkg/client"
	"github.com/svnix-solutions/unpack/pkg/schedule"
)

func NewRootCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "job",
		Short: "Scheduled jobs: containers that run on a cron schedule, to completion.",
		Long: `Scheduled jobs: containers that run on a cron schedule, to completion.

A service in a Compose file becomes a job when it has x-schedule. 'unpack deploy' stores it for one machine, which
runs it: a new container for each run, removed when it ends. That machine keeps the job's runs and their output.

  services:
    report:
      image: example/report
      x-schedule: "0 3 * * *"     # five cron fields, or @hourly, @daily, @weekly, @monthly
      x-timezone: Europe/Berlin   # optional, UTC when not set
      x-timeout: 30m              # optional, 1h when not set, at most 24h
      x-catch-up: false           # optional: don't run once a time missed while the machine was down

A job runs one run at a time: a run due while the last one still goes is skipped. Failed, timed out and repeatedly
skipped runs raise the job_failed alert. Removing a job from the Compose file doesn't remove it: use 'unpack job rm'.`,
	}
	cmd.AddCommand(newListCommand(), newRunsCommand(), newLogsCommand(), newRunCommand(), newStopCommand(),
		newRmCommand())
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

// machineNames returns the cluster's machine names by ID.
func machineNames(ctx context.Context, c *client.Client) map[string]string {
	out := map[string]string{}
	machines, err := c.ListMachines(ctx, nil)
	if err != nil {
		return out
	}
	for _, m := range machines {
		out[m.Machine.Id] = m.Machine.Name
	}
	return out
}

func newListCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List the scheduled jobs, with their machine, next run and last run.",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			c, err := connect(ctx, cmd)
			if err != nil {
				return err
			}
			defer c.Close()
			jobs, err := c.ListJobs(ctx)
			if err != nil {
				return err
			}
			if len(jobs) == 0 {
				fmt.Println("No jobs. A service in a Compose file with x-schedule is deployed as one.")
				return nil
			}
			names := machineNames(ctx, c)
			t := tui.NewTable()
			t.Headers("NAME", "SCHEDULE", "MACHINE", "NEXT RUN", "LAST RUN", "IMAGE")
			for _, j := range jobs {
				spec := j.Spec.Job
				when := spec.Schedule
				if spec.TimeZone != "" {
					when += " (" + spec.TimeZone + ")"
				}
				next := "-"
				if cs, err := schedule.Parse(spec.Schedule, spec.TimeZone); err == nil {
					if runs := cs.NextRuns(time.Now(), 1); len(runs) > 0 {
						next = runs[0].Local().Format("2006-01-02 15:04")
					}
				}
				if j.Paused {
					next = "paused (machine draining)"
				}
				last := "-"
				if runs, err := c.ListJobRuns(ctx, j, 0, 1, false); err == nil && len(runs) > 0 {
					last = fmt.Sprintf("%s %s", runs[0].Started.AsTime().Local().Format("2006-01-02 15:04"),
						statusText(runs[0].Status))
				} else if err != nil {
					last = "? (machine unreachable)"
				}
				machine := names[j.MachineID]
				if machine == "" {
					machine = j.MachineID + " (gone)"
				}
				t.Row(j.Name, when, machine, next, last, j.Spec.Container.Image)
			}
			lipgloss.Println(t)
			return nil
		},
	}
}

func statusText(s pb.JobRunStatus) string {
	text := strings.ToLower(strings.TrimPrefix(s.String(), "JOB_RUN_"))
	text = strings.ReplaceAll(text, "_", " ")
	switch s {
	case pb.JobRunStatus_JOB_RUN_SUCCEEDED:
		return tui.Green.Render(text)
	case pb.JobRunStatus_JOB_RUN_FAILED, pb.JobRunStatus_JOB_RUN_TIMED_OUT:
		return tui.Red.Render(text)
	case pb.JobRunStatus_JOB_RUN_RUNNING:
		return tui.Bold.Render(text)
	default:
		return tui.Yellow.Render(text)
	}
}

func inspect(ctx context.Context, c *client.Client, name string) (api.Job, error) {
	j, err := c.InspectJob(ctx, name)
	if errors.Is(err, api.ErrNotFound) {
		return j, fmt.Errorf("job '%s' not found: 'unpack job ls' lists the jobs", name)
	}
	return j, err
}

func newRunsCommand() *cobra.Command {
	var limit int
	cmd := &cobra.Command{
		Use:   "runs JOB",
		Short: "List a job's runs, newest first.",
		Long: `List a job's runs, newest first. The job's machine keeps the last 200 runs of each job, for at most 90 days.
'unpack job logs JOB RUN' shows a run's output.`,
		Example: "  unpack job runs report",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			c, err := connect(ctx, cmd)
			if err != nil {
				return err
			}
			defer c.Close()
			j, err := inspect(ctx, c, args[0])
			if err != nil {
				return err
			}
			runs, err := c.ListJobRuns(ctx, j, 0, limit, false)
			if err != nil {
				return err
			}
			if len(runs) == 0 {
				fmt.Println("No runs yet.")
				return nil
			}
			t := tui.NewTable()
			t.Headers("RUN", "DUE", "STARTED", "TOOK", "STATUS", "EXIT", "NOTE")
			for _, r := range runs {
				took, exit := "-", "-"
				if r.Finished != nil {
					took = r.Finished.AsTime().Sub(r.Started.AsTime()).Round(time.Second).String()
				}
				if r.ExitCode >= 0 {
					exit = strconv.Itoa(int(r.ExitCode))
				}
				var notes []string
				if r.Manual {
					notes = append(notes, "run by hand")
				}
				if r.CatchUp {
					notes = append(notes, "catch-up")
				}
				// A failed run's exit code says enough; other errors are worth showing.
				if r.Error != "" && (r.Status != pb.JobRunStatus_JOB_RUN_FAILED || r.ExitCode <= 0) {
					notes = append(notes, r.Error)
				}
				t.Row(strconv.FormatInt(r.Id, 10), r.Due.AsTime().Local().Format("2006-01-02 15:04"),
					r.Started.AsTime().Local().Format("15:04:05"), took, statusText(r.Status), exit,
					strings.Join(notes, "; "))
			}
			lipgloss.Println(t)
			return nil
		},
	}
	cmd.Flags().IntVarP(&limit, "limit", "n", 20, "How many runs to show.")
	return cmd
}

func newLogsCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "logs JOB [RUN]",
		Short: "Show a run's output: the last run's, or a given one's.",
		Long: `Show a run's output, stdout and stderr together: the last run's, or the run with the number 'unpack job runs'
shows. The last 64 KiB of each run's output is kept.`,
		Example: "  unpack job logs report\n  unpack job logs report 42",
		Args:    cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			var runID int64
			if len(args) == 2 {
				var err error
				if runID, err = strconv.ParseInt(args[1], 10, 64); err != nil || runID <= 0 {
					return fmt.Errorf("%q isn't a run number", args[1])
				}
			}
			c, err := connect(ctx, cmd)
			if err != nil {
				return err
			}
			defer c.Close()
			j, err := inspect(ctx, c, args[0])
			if err != nil {
				return err
			}
			runs, err := c.ListJobRuns(ctx, j, runID, 1, true)
			if err != nil {
				return err
			}
			if len(runs) == 0 {
				if runID != 0 {
					return fmt.Errorf("job '%s' has no run %d", j.Name, runID)
				}
				fmt.Println("No runs yet.")
				return nil
			}
			r := runs[0]
			if r.Status == pb.JobRunStatus_JOB_RUN_RUNNING {
				fmt.Fprintln(cmd.ErrOrStderr(), "The run is still going: its output is kept when it ends.")
				return nil
			}
			fmt.Print(r.Log)
			if r.Error != "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "Run %d %s: %s\n", r.Id, statusText(r.Status), r.Error)
			}
			return nil
		},
	}
}

func newRunCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "run JOB",
		Short: "Run a job now, outside its schedule.",
		Long: `Run a job now, outside its schedule, on its machine. It returns once the run's container started; the run
doesn't change when the job runs next. A job runs one run at a time, so this fails while a run is going.`,
		Example: "  unpack job run report",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			c, err := connect(ctx, cmd)
			if err != nil {
				return err
			}
			defer c.Close()
			j, err := inspect(ctx, c, args[0])
			if err != nil {
				return err
			}
			r, err := c.RunJob(ctx, j)
			if err != nil {
				return err
			}
			fmt.Printf("Run %d of job %s started. 'unpack job logs %s %d' shows its output when it ends.\n",
				r.Id, j.Name, j.Name, r.Id)
			return nil
		},
	}
}

func newStopCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "stop JOB",
		Short:   "Stop a job's run that's going. The job stays scheduled.",
		Example: "  unpack job stop report",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			c, err := connect(ctx, cmd)
			if err != nil {
				return err
			}
			defer c.Close()
			j, err := inspect(ctx, c, args[0])
			if err != nil {
				return err
			}
			if err = c.StopJobRun(ctx, j); err != nil {
				return err
			}
			fmt.Printf("Stopping job %s's run.\n", j.Name)
			return nil
		},
	}
}

func newRmCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "rm JOB...",
		Aliases: []string{"remove", "delete"},
		Short:   "Remove jobs. A run going stops; the runs kept are forgotten.",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			c, err := connect(ctx, cmd)
			if err != nil {
				return err
			}
			defer c.Close()
			for _, name := range args {
				if err = c.RemoveJob(ctx, name); err != nil {
					if errors.Is(err, api.ErrNotFound) {
						return fmt.Errorf("job '%s' not found", name)
					}
					return err
				}
				fmt.Printf("Job %s removed.\n", name)
			}
			return nil
		},
	}
}
