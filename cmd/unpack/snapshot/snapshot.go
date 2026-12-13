// Package snapshot is the "unpack snapshot" command group: volume snapshots and restores.
package snapshot

import (
	"context"
	"errors"
	"fmt"
	"io"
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
	"github.com/svnix-solutions/unpack/pkg/api"
	"github.com/svnix-solutions/unpack/pkg/client"
	"google.golang.org/protobuf/types/known/durationpb"
)

func NewRootCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "snapshot",
		Short: "Snapshot volumes and restore them.",
		Long: `Snapshot volumes and restore them.

A snapshot is one file: the volume's contents as a tar, compressed with zstd and encrypted with age to the
cluster's public key. Machines hold only the public key, so they can take snapshots but not read them. Keep the
private key safe: without it no snapshot can be restored. A snapshot restores without Unpack too:

  age -d -i key.txt FILE | zstd -d | tar -x -C DIR`,
	}
	cmd.AddCommand(
		newCreateCommand(),
		newListCommand(),
		newRemoveCommand(),
		newRestoreCommand(),
		newKeyCommand(),
		newTargetCommand(),
		newScheduleCommand(),
		newRunsCommand(),
	)
	return cmd
}

// findMachine returns the machine that holds the volume, when machine is empty and only one does.
func findMachine(ctx context.Context, c *client.Client, volume, machine string) (string, error) {
	if machine != "" {
		return machine, nil
	}
	vols, err := c.ListVolumes(ctx, &api.VolumeFilter{Names: []string{volume}})
	if err != nil {
		return "", fmt.Errorf("find volume: %w", err)
	}
	switch len(vols) {
	case 0:
		return "", fmt.Errorf("volume '%s' not found", volume)
	case 1:
		return vols[0].MachineName, nil
	default:
		return "", fmt.Errorf("volume '%s' is on %d machines: pick one with --machine", volume, len(vols))
	}
}

// parseHook reads "CONTAINER: COMMAND". The command runs with sh -c.
func parseHook(s string) (*pb.SnapshotHook, error) {
	if s == "" {
		return nil, nil
	}
	ctr, command, ok := strings.Cut(s, ":")
	ctr, command = strings.TrimSpace(ctr), strings.TrimSpace(command)
	if !ok || ctr == "" || command == "" {
		return nil, fmt.Errorf("hook %q: use 'CONTAINER: COMMAND'", s)
	}
	return &pb.SnapshotHook{Container: ctr, Command: []string{"sh", "-c", command}}, nil
}

// progress prints log lines, and a running byte count when stderr is a terminal.
func progress(verb string) func(client.SnapshotProgress) {
	return func(p client.SnapshotProgress) {
		if p.Log != "" {
			fmt.Fprintln(os.Stderr, p.Log)
			return
		}
		fmt.Fprintf(os.Stderr, "%s %s, wrote %s\n", verb, units.HumanSize(float64(p.Read)),
			units.HumanSize(float64(p.Written)))
	}
}

type createOptions struct {
	machine string
	target  string
	output  string
	mode    string
	before  string
	after   string
	timeout time.Duration
}

func newCreateCommand() *cobra.Command {
	opts := createOptions{}
	cmd := &cobra.Command{
		Use:   "create VOLUME",
		Short: "Take a snapshot of a volume, to a target or a file.",
		Long: `Take a snapshot of a volume, to a target or a file.

--mode stop stops the volume's running containers on its machine while it's copied, and starts them again
afterwards, even if the copy fails. --mode live copies while they run: use --before for anything that isn't
safe to copy live, such as a database:

  unpack snapshot create pgdata --target s3 --mode live \
    --before 'db: pg_dump -U postgres -f /var/lib/postgresql/data/dump.sql'`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			return create(cmd.Context(), uncli, args[0], opts)
		},
		ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]cobra.Completion,
			cobra.ShellCompDirective,
		) {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			return completion.Volumes(cmd.Context(), uncli, args, toComplete)
		},
	}
	cmd.Flags().StringVarP(&opts.machine, "machine", "m", "",
		"Machine that holds the volume. Needed when the name is on more than one machine.")
	cmd.Flags().StringVarP(&opts.target, "target", "t", "", "Target to upload the snapshot to.")
	cmd.Flags().StringVarP(&opts.output, "output", "o", "",
		"File to write the snapshot to instead, or - for stdout.")
	cmd.Flags().StringVar(&opts.mode, "mode", "stop", "Consistency: stop or live.")
	cmd.Flags().StringVar(&opts.before, "before", "",
		"Run 'CONTAINER: COMMAND' before the copy. A failure aborts the snapshot.")
	cmd.Flags().StringVar(&opts.after, "after", "", "Run 'CONTAINER: COMMAND' after the copy.")
	cmd.Flags().DurationVar(&opts.timeout, "hook-timeout", 5*time.Minute, "How long each hook may run.")
	completion.MachinesFlag(cmd)
	return cmd
}

func create(ctx context.Context, uncli *cli.CLI, volume string, opts createOptions) error {
	if (opts.target == "") == (opts.output == "") {
		return errors.New("give --target or --output")
	}
	req := &pb.SnapshotRequest{Volume: volume, Target: opts.target}
	switch opts.mode {
	case "stop":
		req.Consistency = pb.SnapshotConsistency_STOP
	case "live":
		req.Consistency = pb.SnapshotConsistency_LIVE
	default:
		return fmt.Errorf("--mode is stop or live, not %q", opts.mode)
	}
	var err error
	if req.Before, err = parseHook(opts.before); err != nil {
		return err
	}
	if req.After, err = parseHook(opts.after); err != nil {
		return err
	}
	for _, h := range []*pb.SnapshotHook{req.Before, req.After} {
		if h != nil {
			h.Timeout = durationpb.New(opts.timeout)
		}
	}

	c, err := uncli.ConnectCluster(ctx)
	if err != nil {
		return fmt.Errorf("connect to cluster: %w", err)
	}
	defer c.Close()
	machine, err := findMachine(ctx, c, volume, opts.machine)
	if err != nil {
		return err
	}

	var out io.Writer
	if opts.output != "" {
		if opts.output == "-" {
			out = os.Stdout
		} else {
			f, err := os.OpenFile(opts.output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			defer f.Close()
			out = f
		}
	}
	m, err := c.SnapshotVolume(ctx, machine, req, out, progress("Read"))
	if err != nil {
		if opts.output != "" && opts.output != "-" {
			os.Remove(opts.output)
		}
		return err
	}
	where := m.Key
	if where == "" {
		where = opts.output
	}
	fmt.Fprintf(os.Stderr, "Snapshot of '%s' on '%s': %s (%s of files), SHA-256 %s\n", volume, m.MachineName,
		where, units.HumanSize(float64(m.VolumeBytes)), m.Sha256)
	return nil
}

type listOptions struct {
	target  string
	machine string
}

func newListCommand() *cobra.Command {
	opts := listOptions{}
	cmd := &cobra.Command{
		Use:     "ls [VOLUME]",
		Aliases: []string{"list"},
		Short:   "List the snapshots on a target.",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			volume := ""
			if len(args) == 1 {
				volume = args[0]
			}
			return list(cmd.Context(), uncli, volume, opts)
		},
	}
	cmd.Flags().StringVarP(&opts.target, "target", "t", "", "Target to list.")
	cmd.Flags().StringVarP(&opts.machine, "machine", "m", "", "Only this machine's snapshots.")
	_ = cmd.MarkFlagRequired("target")
	return cmd
}

func list(ctx context.Context, uncli *cli.CLI, volume string, opts listOptions) error {
	c, err := uncli.ConnectCluster(ctx)
	if err != nil {
		return fmt.Errorf("connect to cluster: %w", err)
	}
	defer c.Close()
	snaps, err := c.ListSnapshots(ctx, opts.target, opts.machine, volume)
	if err != nil {
		return err
	}
	if len(snaps) == 0 {
		fmt.Println("No snapshots found.")
		return nil
	}
	t := tui.NewTable()
	t.Headers("VOLUME", "MACHINE", "CREATED", "SIZE", "MODE", "KEY")
	for _, s := range snaps {
		t.Row(s.Volume, s.MachineName, units.HumanDuration(time.Since(s.Created.AsTime()))+" ago",
			units.HumanSize(float64(s.Size)), strings.ToLower(s.Consistency.String()), s.Key)
	}
	lipgloss.Println(t)
	return nil
}

func newRemoveCommand() *cobra.Command {
	var target string
	var yes bool
	cmd := &cobra.Command{
		Use:     "rm KEY",
		Aliases: []string{"remove", "delete"},
		Short:   "Delete a snapshot from a target.",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			ctx := cmd.Context()
			if !yes {
				fmt.Printf("Delete snapshot '%s' from '%s'? It can't be undone.\n", args[0], target)
				ok, err := tui.Confirm(ctx, "")
				if err != nil {
					return err
				}
				if !ok {
					return cli.Cancelled("Cancelled. Nothing was deleted.")
				}
			}
			c, err := uncli.ConnectCluster(ctx)
			if err != nil {
				return fmt.Errorf("connect to cluster: %w", err)
			}
			defer c.Close()
			if err = c.DeleteSnapshot(ctx, target, args[0]); err != nil {
				return err
			}
			fmt.Printf("Deleted '%s'.\n", args[0])
			return nil
		},
	}
	cmd.Flags().StringVarP(&target, "target", "t", "", "Target the snapshot is on.")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Don't ask for confirmation.")
	_ = cmd.MarkFlagRequired("target")
	return cmd
}

type restoreOptions struct {
	machine  string
	target   string
	key      string
	input    string
	identity string
	replace  bool
	sha256   string
}

func newRestoreCommand() *cobra.Command {
	opts := restoreOptions{}
	cmd := &cobra.Command{
		Use:   "restore VOLUME",
		Short: "Restore a snapshot into a new volume, or over an existing one.",
		Long: `Restore a snapshot into a new volume, or over an existing one.

Without --replace, VOLUME must not exist: it's created on --machine. With --replace, the snapshot is unpacked
into a temporary volume first; then the running containers that mount VOLUME are stopped, its contents are
swapped, and they're started again. If anything fails, VOLUME is left as it was.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			return restore(cmd.Context(), uncli, args[0], opts)
		},
	}
	cmd.Flags().StringVarP(&opts.machine, "machine", "m", "",
		"Machine to restore on. With --replace, the volume's machine is found when it's on only one.")
	cmd.Flags().StringVarP(&opts.target, "target", "t", "", "Target the snapshot is on.")
	cmd.Flags().StringVarP(&opts.key, "key", "k", "", "Key of the snapshot on the target, from 'snapshot ls'.")
	cmd.Flags().StringVarP(&opts.input, "input", "i", "", "Snapshot file to restore instead, or - for stdin.")
	cmd.Flags().StringVar(&opts.identity, "identity", "", "File with the cluster's private key (AGE-SECRET-KEY-1...).")
	cmd.Flags().BoolVar(&opts.replace, "replace", false, "Replace the contents of an existing volume.")
	cmd.Flags().StringVar(&opts.sha256, "sha256", "", "SHA-256 the snapshot file must have.")
	_ = cmd.MarkFlagRequired("identity")
	completion.MachinesFlag(cmd)
	return cmd
}

func restore(ctx context.Context, uncli *cli.CLI, volume string, opts restoreOptions) error {
	fromTarget := opts.target != "" || opts.key != ""
	if fromTarget == (opts.input != "") {
		return errors.New("give --target and --key, or --input")
	}
	if fromTarget && (opts.target == "" || opts.key == "") {
		return errors.New("a snapshot on a target needs --target and --key")
	}
	keyFile, err := os.ReadFile(opts.identity)
	if err != nil {
		return fmt.Errorf("read identity: %w", err)
	}
	start := &pb.RestoreStart{Volume: volume, Replace: opts.replace, Sha256: opts.sha256,
		Identity: identityLine(string(keyFile))}
	var in io.Reader
	if fromTarget {
		start.Source = &pb.RestoreStart_Object{Object: &pb.SnapshotRef{Target: opts.target, Key: opts.key}}
	} else {
		start.Source = &pb.RestoreStart_Stream{Stream: true}
		if opts.input == "-" {
			in = os.Stdin
		} else {
			f, err := os.Open(opts.input)
			if err != nil {
				return err
			}
			defer f.Close()
			in = f
		}
	}

	c, err := uncli.ConnectCluster(ctx)
	if err != nil {
		return fmt.Errorf("connect to cluster: %w", err)
	}
	defer c.Close()
	machine := opts.machine
	if opts.replace {
		if machine, err = findMachine(ctx, c, volume, machine); err != nil {
			return err
		}
	} else if machine == "" {
		return errors.New("give the --machine to create the volume on")
	}
	res, err := c.RestoreVolume(ctx, machine, start, in, progress("Read"))
	if err != nil {
		return err
	}
	if res.Created {
		fmt.Printf("Restored into new volume '%s' on '%s' (%s of files).\n", res.Volume, machine,
			units.HumanSize(float64(res.VolumeBytes)))
	} else {
		fmt.Printf("Replaced the contents of '%s' on '%s' (%s of files).\n", res.Volume, machine,
			units.HumanSize(float64(res.VolumeBytes)))
	}
	return nil
}

// identityLine finds the secret key in an age key file, which also has comment lines.
func identityLine(file string) string {
	for _, line := range strings.Split(file, "\n") {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "AGE-SECRET-KEY-") {
			return line
		}
	}
	return strings.TrimSpace(file)
}
