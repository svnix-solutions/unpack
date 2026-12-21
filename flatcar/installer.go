package flatcar

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
)

//go:embed installer.sh
var installerScript []byte

// FlatcarReleaseURL is where Flatcar's images are published: <url>/<board>/<version>/<file>, per channel.
const FlatcarReleaseURL = "https://%s.release.flatcar-linux.net"

const installerUnit = `[Unit]
Description=Unpack: install Flatcar and join a cluster
After=network-online.target systemd-user-sessions.service
Wants=network-online.target
Conflicts=getty@tty1.service serial-getty@ttyS0.service serial-getty@ttyAMA0.service
Before=getty.target

[Service]
Type=idle
ExecStart=/opt/unpack/installer
StandardInput=tty-force
StandardOutput=tty
StandardError=tty
TTYPath=/dev/console
TTYReset=yes
TTYVHangup=yes

[Install]
WantedBy=multi-user.target
`

// InstallerConfig returns the Ignition config of Flatcar's PXE image that runs the installer on the primary
// console. It's the same for every machine and cluster: the kernel command line says where the boot files are.
func InstallerConfig() []byte {
	enabled := true
	c := ignitionConfig{Ignition: ignitionSection{Version: IgnitionVersion}}
	c.Storage.Files = []ignitionFile{{
		Path: "/opt/unpack/installer", Mode: 0o755, Contents: ignitionResource{Source: dataURL(installerScript)},
	}}
	c.Systemd.Units = []ignitionUnit{{Name: "unpack-installer.service", Enabled: &enabled, Contents: installerUnit}}
	b, _ := json.Marshal(c)
	return b
}

// KernelArgs are the kernel command line of Flatcar's PXE image for the installer, booted by iPXE: the installer's
// Ignition config at bootURL, and the code if there is one. The serial console comes first, so the screen is the
// primary one.
func KernelArgs(bootURL, code, arch string) string {
	return "initrd=" + pxeInitrd + " " + kernelArgs(bootURL+"/boot/installer.ign", bootURL, code, arch, false)
}

// kernelArgs are the installer's kernel command line, without the initrd. The installer runs on the primary
// console: the screen, or the serial console if serial.
func kernelArgs(ignitionURL, bootURL, code, arch string, serial bool) string {
	ttyS := "ttyS0"
	if arch == "arm64" {
		ttyS = "ttyAMA0"
	}
	args := []string{
		"flatcar.first_boot=1",
		"ignition.config.url=" + ignitionURL,
		"unpack.boot=" + bootURL,
	}
	if code != "" {
		args = append(args, "unpack.code="+code)
	}
	consoles := []string{"console=" + ttyS + ",115200n8", "console=tty0"}
	if serial {
		consoles[0], consoles[1] = consoles[1], consoles[0]
	}
	return strings.Join(append(args, consoles...), " ")
}

// IPXEScript boots Flatcar's PXE image, from the stable channel, with the installer. The code may be empty; the
// installer then asks for it.
func IPXEScript(bootURL, code string) string {
	base := fmt.Sprintf(FlatcarReleaseURL, "stable")
	var b strings.Builder
	b.WriteString("#!ipxe\n")
	b.WriteString("# Unpack: install Flatcar and join the cluster at " + bootURL + "\n")
	for _, arch := range []struct{ ipxe, arch string }{{"x86_64", "amd64"}, {"arm64", "arm64"}} {
		fmt.Fprintf(&b, "iseq ${buildarch} %s && goto %s ||\n", arch.ipxe, arch.arch)
	}
	b.WriteString("echo This machine's architecture (${buildarch}) isn't supported: amd64 or arm64.\nexit 1\n")
	for _, arch := range []string{"amd64", "arm64"} {
		dir := base + "/" + arch + "-usr/current/"
		fmt.Fprintf(&b, ":%s\n", arch)
		fmt.Fprintf(&b, "kernel %s%s %s\n", dir, pxeKernel, KernelArgs(bootURL, code, arch))
		fmt.Fprintf(&b, "initrd %s%s\n", dir, pxeInitrd)
		b.WriteString("boot\n")
	}
	return b.String()
}
