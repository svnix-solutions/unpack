package machine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"github.com/svnix-solutions/unpack/flatcar"
	"github.com/svnix-solutions/unpack/internal/cli"
)

func NewInstallerImageCommand() *cobra.Command {
	var (
		opts                   flatcar.ImageOptions
		output, cacheDir, host string
	)
	cmd := &cobra.Command{
		Use:   "installer-image",
		Short: "Write a USB installer image that installs Flatcar on bare machines with an install code.",
		Long: `Write a USB installer image for the cluster: a UEFI disk image to write to a USB stick, the same for every
machine. Boot a machine from it, type an install code ('unpack machine code create'), and the installer installs
Flatcar and the machine joins the cluster. The image carries no code or key.

Two kinds:
  full  Flatcar's PXE kernel and initrd, from the stable channel and checked against Flatcar's signatures, booted
        by systemd-boot. About 450 MB. The machine needs the network only once Linux runs. (default)
  net   iPXE, which loads https://<hostname>/boot/ipxe over the network, like netboot. 8 MB. iPXE must be able to
        use the machine's network card.

Both boot only with UEFI, and Secure Boot turned off. The boot menu has an entry for the screen and one for the
serial console. Rebuild the image when the cluster's hook hostname changes; a full one may also be rebuilt for a
newer Flatcar, though an older one still installs the newest Flatcar of the code's channel.

Write it to a stick with, for example, 'sudo dd if=FILE of=/dev/sdX bs=4M conv=fsync' on Linux, or balenaEtcher.`,
		Example: `  unpack machine installer-image --arch amd64
  unpack machine installer-image --arch arm64 --kind net -o installer.img`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			uncli := cmd.Context().Value("cli").(*cli.CLI)
			ctx := cmd.Context()
			if opts.Cluster == "" {
				opts.Cluster = uncli.ContextOverrideOrCurrent()
			}
			if host == "" {
				c, err := uncli.ConnectCluster(ctx)
				if err != nil {
					return fmt.Errorf("connect to cluster: %w", err)
				}
				host, err = c.HookHostname(ctx)
				c.Close()
				if err != nil {
					return fmt.Errorf("get the hook hostname: %w", err)
				}
				if host == "" {
					return errors.New("the cluster has no hook hostname, which serves the boot files: " +
						"set one with 'unpack hook host HOSTNAME'")
				}
			}
			opts.BootURL = "https://" + strings.TrimSuffix(strings.TrimPrefix(host, "https://"), "/")
			if cacheDir == "" {
				dir, err := os.UserCacheDir()
				if err != nil {
					return fmt.Errorf("find a cache directory: %w (give --cache-dir)", err)
				}
				cacheDir = filepath.Join(dir, "unpack", "installer")
			}
			opts.Sources = &flatcar.Sources{CacheDir: cacheDir, Progress: func(msg string) {
				fmt.Fprintln(os.Stderr, msg)
			}}
			if output == "" {
				output = flatcar.ImageFileName(opts.Cluster, opts.Arch, opts.Kind)
			}
			img, err := flatcar.BuildImage(ctx, output, opts)
			if err != nil {
				return err
			}
			what := "iPXE, booting " + opts.BootURL + "/boot/ipxe"
			if img.Kind == flatcar.ImageFull {
				what = "Flatcar " + img.FlatcarVersion + ", with the boot files at " + opts.BootURL
			}
			fmt.Printf("Wrote %s (%d MB): %s installer image for %s, %s.\n", output, img.Size>>20, img.Kind,
				img.Arch, what)
			fmt.Println("Write it to a USB stick, boot a machine from it with UEFI (Secure Boot off), and type an " +
				"install code from 'unpack machine code create'.")
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&opts.Arch, "arch", "amd64", "Architecture of the machines: amd64 or arm64.")
	f.StringVar(&opts.Kind, "kind", flatcar.ImageFull, "Kind of image: full (Flatcar on the stick) or net (iPXE).")
	f.StringVarP(&output, "output", "o", "", "File to write. (default: unpack-installer-<cluster>-<arch>.img)")
	f.BoolVar(&opts.Serial, "serial", false, "Boot the serial console entry by default, for machines without a "+
		"screen.")
	f.StringVar(&opts.Cluster, "cluster", "", "Cluster name the boot menu shows. (default: the context's name)")
	f.StringVar(&host, "hostname", "", "Hostname that serves the boot files. (default: the cluster's hook hostname)")
	f.StringVar(&opts.InstallerConfig, "installer-config", "", "URL of an Ignition config for the installer, "+
		"instead of the cluster's /boot/installer.ign, for example one that trusts a private CA. Full images only.")
	f.StringVar(&cacheDir, "cache-dir", "", "Directory that keeps the downloads. (default: unpack/installer in "+
		"the user's cache directory)")
	return cmd
}
