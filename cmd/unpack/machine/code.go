package machine

import (
	"fmt"
	"os"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/spf13/cobra"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/cli"
	"github.com/svnix-solutions/unpack/internal/cli/tui"
	"github.com/svnix-solutions/unpack/pkg/client"
)

func NewCodeCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "code",
		Short: "Install codes: install Flatcar on bare machines that join the cluster, with no SSH.",
		Long: `Install codes install Flatcar on bare machines, which then join the cluster with a join key. Nobody SSHes in.

A code such as K7QM-2XRD stands for a join key, made on the machine running the join service, and the options of
the new machine's config. Once the hook hostname is set ('unpack hook host'), the cluster serves the boot files on
it, under /boot/. Boot a machine one of two ways:
  - netboot: from iPXE, 'chain https://<hostname>/boot/ipxe?code=CODE';
  - USB: the installer image ('unpack machine installer-image'), which asks for the code.

The installer runs in memory. It shows the cluster's name to confirm, and the disks to pick from. A disk that isn't
empty must be confirmed by typing 'wipe'. It then installs Flatcar, and the machine joins on its first boot.

A code works while its join key does: until it's used up, revoked or expired.`,
	}
	cmd.AddCommand(newCodeCreateCommand(), newCodeListCommand(), newCodeRmCommand())
	return cmd
}

func newCodeCreateCommand() *cobra.Command {
	var (
		opts             client.InstallCodeOptions
		sshKeyFile, mrg  string
		joinURL, joinSrv string
	)
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Make an install code.",
		Example: `  unpack machine code create --name node-4
  unpack machine code create --uses 5 --ttl 168h --ssh-key ~/.ssh/id_ed25519.pub
  unpack machine code create --disk /dev/nvme0n1 --wipe   # unattended netboot`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			if sshKeyFile != "" {
				b, err := os.ReadFile(sshKeyFile)
				if err != nil {
					return fmt.Errorf("read the SSH key: %w", err)
				}
				opts.SSHKey = strings.TrimSpace(string(b))
			}
			if mrg != "" {
				b, err := os.ReadFile(mrg)
				if err != nil {
					return fmt.Errorf("read the Ignition config to merge: %w", err)
				}
				opts.MergeIgnition = b
			}
			opts.JoinURL, opts.JoinMachine = joinURL, joinSrv
			if opts.Cluster == "" {
				opts.Cluster = uncli.ContextOverrideOrCurrent()
			}
			c, err := uncli.ConnectCluster(cmd.Context())
			if err != nil {
				return fmt.Errorf("connect to cluster: %w", err)
			}
			defer c.Close()
			created, err := c.CreateInstallCode(cmd.Context(), opts)
			if err != nil {
				return err
			}
			base := "https://" + created.Hostname
			fmt.Printf("Install code: %s\n\n", created.Value)
			fmt.Printf("It works until %s, for %d machine(s), and isn't shown again.\n\n",
				created.Code.Expires.AsTime().Local().Format("2006-01-02 15:04"), created.Code.Uses)
			fmt.Printf("Netboot, from iPXE:\n  chain %s/boot/ipxe?code=%s\n", base, created.Value)
			fmt.Printf("Or boot the USB installer image and type the code.\n")
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVarP(&opts.Name, "name", "n", "", "Name of the machine, only with one use. (default: its hostname)")
	f.IntVar(&opts.Uses, "uses", 1, "How many machines may install with the code, 1 to 100.")
	f.DurationVar(&opts.TTL, "ttl", 24*time.Hour, "How long the code works, 1m to 720h.")
	f.StringVar(&opts.Channel, "channel", "stable", "Flatcar channel: stable, beta, alpha or lts.")
	f.StringVar(&opts.Version, "version", "", "unpackd version to install. (default: the newest the cluster runs)")
	f.StringVar(&sshKeyFile, "ssh-key", "", "Public SSH key file for the core user. (default: none)")
	f.BoolVar(&opts.Ingress, "ingress", false, "Make the machine take ingress traffic on its public IP.")
	f.StringVar(&opts.Disk, "disk", "", "Disk to install to without asking, such as /dev/nvme0n1, for unattended "+
		"netboot. It must be empty, unless --wipe.")
	f.BoolVar(&opts.Wipe, "wipe", false, "Allow installing over a disk that isn't empty. Only with --disk.")
	f.StringVar(&mrg, "merge-ignition", "", "Ignition config (JSON, spec 3.x) to merge into the machine's, such as "+
		"a static network setup.")
	f.StringVar(&opts.Cluster, "cluster", "", "Cluster name the installer shows. (default: the context's name)")
	f.StringVar(&joinSrv, "join-machine", "", "Machine whose join service makes the key. "+
		"(default: the only one running it)")
	f.StringVar(&joinURL, "join-url", "", "Join service address the machines use. "+
		"(default: https://<its public IP>:8443)")
	return cmd
}

func codeState(c *pb.InstallCode) string {
	s := strings.ReplaceAll(c.State, "_", " ")
	if c.Uses > 1 {
		s += fmt.Sprintf(" (%d/%d)", len(c.MachineIds), c.Uses)
	}
	return s
}

func newCodeListCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List the install codes and how their installs went.",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			c, err := uncli.ConnectCluster(cmd.Context())
			if err != nil {
				return fmt.Errorf("connect to cluster: %w", err)
			}
			defer c.Close()
			list, err := c.ListInstallCodes(cmd.Context())
			if err != nil {
				return err
			}
			if len(list) == 0 {
				fmt.Println("No install codes. Make one with 'unpack machine code create'.")
				return nil
			}
			machines, _ := c.ListMachines(cmd.Context(), nil)
			names := map[string]string{}
			for _, m := range machines {
				if m.Machine != nil {
					names[m.Machine.Id] = m.Machine.Name
				}
			}
			t := tui.NewTable()
			t.Headers("ID", "NAME", "STATE", "EXPIRES", "LAST FETCH", "INSTALLER", "MACHINES")
			for _, code := range list {
				fetched := ""
				if code.Fetched != nil {
					fetched = code.Fetched.AsTime().Local().Format("01-02 15:04") + " " + code.FetchedFrom
				}
				report := code.Report
				if code.ReportMessage != "" {
					report += ": " + code.ReportMessage
				}
				var joined []string
				for _, id := range code.MachineIds {
					if n := names[id]; n != "" {
						joined = append(joined, n)
					} else {
						joined = append(joined, id)
					}
				}
				t.Row(code.Id, code.Name, codeState(code), code.Expires.AsTime().Local().Format("2006-01-02 15:04"),
					fetched, report, strings.Join(joined, ", "))
			}
			lipgloss.Println(t)
			return nil
		},
	}
}

func newCodeRmCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "rm ID...",
		Aliases: []string{"remove", "delete", "revoke"},
		Short:   "Delete install codes and revoke their join keys. Machines that joined stay.",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			c, err := uncli.ConnectCluster(cmd.Context())
			if err != nil {
				return fmt.Errorf("connect to cluster: %w", err)
			}
			defer c.Close()
			for _, id := range args {
				if err := c.DeleteInstallCode(cmd.Context(), id); err != nil {
					return err
				}
				fmt.Printf("Deleted install code %s.\n", id)
			}
			return nil
		},
	}
}
