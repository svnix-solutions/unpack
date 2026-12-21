package flatcar

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"

	diskfs "github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/disk"
	"github.com/diskfs/go-diskfs/filesystem"
	"github.com/diskfs/go-diskfs/partition/gpt"
)

// Kinds of installer image.
const (
	// ImageFull holds Flatcar's PXE kernel and initrd and boots them with systemd-boot. The machine needs the
	// network only once Linux runs.
	ImageFull = "full"
	// ImageNet holds iPXE, which chains the cluster's /boot/ipxe like netboot does.
	ImageNet = "net"
)

// Installer images' partition: its GPT name, and its FAT label, which is at most 11 characters. The installer never
// offers the disk that has it.
const (
	ImagePartName = "UNPACK-INSTALL"
	imageFSLabel  = "UNPACK-INST"
)

// ImageOptions say what an installer image boots.
type ImageOptions struct {
	Kind string // ImageFull (default) or ImageNet
	Arch string // amd64 or arm64
	// BootURL is where the cluster serves the boot files: https://<hook hostname>.
	BootURL string
	// Cluster is the name the boot menu shows.
	Cluster string
	// FlatcarVersion of the PXE image, from the stable channel. Empty means the current release.
	FlatcarVersion string
	// InstallerConfig replaces the installer's Ignition config, <BootURL>/boot/installer.ign, for example with one
	// that trusts a private CA. Full images only.
	InstallerConfig string
	// Serial makes the serial console the default, for machines without a screen.
	Serial  bool
	Sources *Sources
}

// Image describes a built installer image.
type Image struct {
	Kind, Arch     string
	FlatcarVersion string // full images only
	Size           int64
}

// ImageFileName is a file name for an image: unpack-installer-<cluster>-<arch>[-net].img.
func ImageFileName(cluster, arch, kind string) string {
	name := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			return r
		}
		return '-'
	}, cluster)
	if name != "" {
		name += "-"
	}
	suffix := ""
	if kind == ImageNet {
		suffix = "-net"
	}
	return "unpack-installer-" + name + arch + suffix + ".img"
}

func (o *ImageOptions) check() error {
	if o.Kind == "" {
		o.Kind = ImageFull
	}
	if o.Kind != ImageFull && o.Kind != ImageNet {
		return fmt.Errorf("image kind %q isn't known: full or net", o.Kind)
	}
	if err := checkArch(o.Arch); err != nil {
		return err
	}
	u, err := url.Parse(o.BootURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
		return fmt.Errorf("boot URL %q isn't https://<hostname>", o.BootURL)
	}
	o.BootURL = strings.TrimSuffix(o.BootURL, "/")
	if o.InstallerConfig != "" {
		if o.Kind == ImageNet {
			return errors.New("a net image boots the cluster's /boot/ipxe, which uses the cluster's installer config")
		}
		if u, err := url.Parse(o.InstallerConfig); err != nil || (u.Scheme != "https" && u.Scheme != "http") ||
			u.Host == "" {
			return fmt.Errorf("installer config %q isn't an http(s) URL", o.InstallerConfig)
		}
	}
	if strings.ContainsAny(o.BootURL+o.InstallerConfig, " \t\n\"'\\") {
		return errors.New("the URLs can't have spaces, quotes or backslashes")
	}
	if o.Sources == nil {
		o.Sources = &Sources{}
	}
	return nil
}

type imageFile struct {
	path string    // in the image
	src  string    // a file on disk, or
	data string    // contents
	r    io.Reader // set while writing
}

// BuildImage writes a UEFI-bootable installer image to path: a GPT disk with one FAT32 EFI system partition. It
// downloads what it needs through o.Sources. The image carries no code or key; the installer asks for the code.
func BuildImage(ctx context.Context, path string, o ImageOptions) (*Image, error) {
	if err := o.check(); err != nil {
		return nil, err
	}
	img := &Image{Kind: o.Kind, Arch: o.Arch}
	var files []imageFile
	var err error
	if o.Kind == ImageFull {
		files, err = fullImageFiles(ctx, &o, img)
	} else {
		files, err = netImageFiles(ctx, &o)
	}
	if err != nil {
		return nil, err
	}
	if err = writeImage(path, files); err != nil {
		_ = os.Remove(path)
		return nil, fmt.Errorf("write the image: %w", err)
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	img.Size = st.Size()
	return img, nil
}

func efiBootName(arch string) string {
	if arch == "arm64" {
		return "/EFI/BOOT/BOOTAA64.EFI"
	}
	return "/EFI/BOOT/BOOTX64.EFI"
}

func menuTitle(cluster string) string {
	title := "Install Flatcar and join the cluster"
	if c := strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return -1
		}
		return r
	}, cluster); c != "" {
		title += " " + c
	}
	return title
}

func fullImageFiles(ctx context.Context, o *ImageOptions, img *Image) ([]imageFile, error) {
	s := o.Sources
	version := o.FlatcarVersion
	if version == "" {
		v, err := s.FlatcarVersion(ctx, o.Arch)
		if err != nil {
			return nil, err
		}
		version = v
	}
	img.FlatcarVersion = version
	kernel, initrd, err := s.FlatcarPXE(ctx, o.Arch, version)
	if err != nil {
		return nil, err
	}
	boot, err := s.SystemdBootEFI(ctx, o.Arch)
	if err != nil {
		return nil, err
	}
	ign := o.InstallerConfig
	if ign == "" {
		ign = o.BootURL + "/boot/installer.ign"
	}
	title := menuTitle(o.Cluster)
	entry := func(serial bool, sortKey, console string) string {
		return "title " + title + " (" + console + ")\n" +
			"sort-key " + sortKey + "\n" +
			"version Flatcar " + version + "\n" +
			"linux /flatcar/vmlinuz\n" +
			"initrd /flatcar/initrd.cpio.gz\n" +
			// systemd-boot tells the kernel which disk it came from, and with no root= Flatcar's initrd would then
			// wait for a root partition on the stick. Like a netboot, the installer runs from memory instead.
			"options rd.systemd.gpt_auto=0 " + kernelArgs(ign, o.BootURL, "", o.Arch, serial) + "\n"
	}
	def := "unpack-1-screen.conf"
	if o.Serial {
		def = "unpack-2-serial.conf"
	}
	return []imageFile{
		{path: efiBootName(o.Arch), src: boot},
		{path: "/loader/loader.conf", data: "timeout 5\ndefault " + def + "\n"},
		{path: "/loader/entries/unpack-1-screen.conf", data: entry(false, "unpack-1", "screen")},
		{path: "/loader/entries/unpack-2-serial.conf", data: entry(true, "unpack-2", "serial console")},
		{path: "/flatcar/vmlinuz", src: kernel},
		{path: "/flatcar/initrd.cpio.gz", src: initrd},
		{path: "/README.txt", data: readme(o, version)},
	}, nil
}

func netImageFiles(ctx context.Context, o *ImageOptions) ([]imageFile, error) {
	ipxe, err := o.Sources.IPXE(ctx, o.Arch)
	if err != nil {
		return nil, err
	}
	// iPXE expands ${...} and splits on quotes, so the cluster's name keeps only plain characters.
	plain := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(" ._-", r) {
			return r
		}
		return -1
	}, o.Cluster)
	script := "#!ipxe\n" +
		"echo " + menuTitle(plain) + "\n" +
		":start\n" +
		"dhcp && chain --autofree " + o.BootURL + "/boot/ipxe && exit ||\n" +
		"echo\n" +
		"echo Failed to load " + o.BootURL + "/boot/ipxe: check the network, and that the cluster answers there.\n" +
		"prompt --timeout 30000 Press a key to try again (it tries again in 30 seconds) ||\n" +
		"goto start\n"
	return []imageFile{
		{path: efiBootName(o.Arch), src: ipxe},
		// iPXE runs autoexec.ipxe from the directory it was loaded from.
		{path: "/EFI/BOOT/autoexec.ipxe", data: script},
		{path: "/README.txt", data: readme(o, "")},
	}, nil
}

func readme(o *ImageOptions, version string) string {
	var b strings.Builder
	b.WriteString("Unpack installer image\r\n\r\n")
	fmt.Fprintf(&b, "Boot a machine from this stick (UEFI, Secure Boot off) to install Flatcar Container Linux and\r\n"+
		"join it to the cluster at %s. The installer asks for an install code, made with\r\n"+
		"'unpack machine code create' or in the console. The stick carries no code or key.\r\n\r\n", o.BootURL)
	if o.Kind == ImageFull {
		fmt.Fprintf(&b, "Flatcar %s (stable, %s), booted by systemd-boot from Debian's systemd-boot-efi package.\r\n",
			version, o.Arch)
	} else {
		fmt.Fprintf(&b, "iPXE (%s), which loads %s/boot/ipxe over the network.\r\n", o.Arch, o.BootURL)
	}
	b.WriteString("\r\nSources and licenses:\r\n" +
		"  Flatcar Container Linux: https://github.com/flatcar/scripts (GPL-2.0 kernel, others)\r\n" +
		"  systemd-boot: https://github.com/systemd/systemd (LGPL-2.1)\r\n" +
		"  iPXE: https://github.com/ipxe/ipxe (GPL-2.0)\r\n" +
		"  Unpack: https://github.com/svnix-solutions/unpack\r\n")
	return b.String()
}

const mib = 1 << 20

func writeImage(path string, files []imageFile) error {
	var total int64
	for i := range files {
		if files[i].src == "" {
			total += int64(len(files[i].data))
			continue
		}
		st, err := os.Stat(files[i].src)
		if err != nil {
			return err
		}
		total += st.Size()
	}
	// Small images, such as net ones, are FAT16 in 8 MiB. FAT32 needs at least 65525 clusters, so 64 MiB or more,
	// with room for the file system and some slack.
	size, fsType := int64(8*mib), filesystem.TypeFat16
	if total > 4*mib {
		size, fsType = max(int64(64*mib), (total+total/20+16*mib+mib-1)/mib*mib), filesystem.TypeFat32
	}

	_ = os.Remove(path)
	d, err := diskfs.Create(path, size, diskfs.SectorSizeDefault)
	if err != nil {
		return err
	}
	defer d.Close()
	const sector = 512
	table := &gpt.Table{
		LogicalSectorSize: sector, PhysicalSectorSize: sector, ProtectiveMBR: true,
		Partitions: []*gpt.Partition{{
			Index: 1, Start: mib / sector, End: uint64(size/sector) - 34,
			Type: gpt.EFISystemPartition, Name: ImagePartName,
		}},
	}
	if err = d.Partition(table); err != nil {
		return fmt.Errorf("partition: %w", err)
	}
	fs, err := d.CreateFilesystem(disk.FilesystemSpec{Partition: 1, FSType: fsType, VolumeLabel: imageFSLabel,
		Reproducible: true})
	if err != nil {
		return fmt.Errorf("make the file system: %w", err)
	}
	made := map[string]bool{"/": true}
	for _, f := range files {
		parts := strings.Split(f.path, "/")
		for i := 2; i < len(parts); i++ {
			dir := strings.Join(parts[:i], "/")
			if !made[dir] {
				if err = fs.Mkdir(dir); err != nil {
					return fmt.Errorf("mkdir %s: %w", dir, err)
				}
				made[dir] = true
			}
		}
		if err = writeFile(fs, f); err != nil {
			return fmt.Errorf("write %s: %w", f.path, err)
		}
	}
	return nil
}

func writeFile(fs filesystem.FileSystem, f imageFile) error {
	r := io.Reader(strings.NewReader(f.data))
	if f.src != "" {
		in, err := os.Open(f.src)
		if err != nil {
			return err
		}
		defer in.Close()
		r = in
	}
	out, err := fs.OpenFile(f.path, os.O_CREATE|os.O_RDWR)
	if err != nil {
		return err
	}
	if _, err = io.Copy(out, r); err != nil {
		return err
	}
	return out.Close()
}
