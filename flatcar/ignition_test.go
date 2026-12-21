package flatcar

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sum = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func node(t *testing.T, o NodeOptions) ignitionConfig {
	t.Helper()
	b, err := NodeConfig(o)
	require.NoError(t, err)
	var c ignitionConfig
	require.NoError(t, json.Unmarshal(b, &c))
	return c
}

func decode(t *testing.T, src string) string {
	t.Helper()
	b64, ok := strings.CutPrefix(src, "data:;base64,")
	require.True(t, ok, src)
	b, err := base64.StdEncoding.DecodeString(b64)
	require.NoError(t, err)
	return string(b)
}

func file(c ignitionConfig, path string) *ignitionFile {
	for i := range c.Storage.Files {
		if c.Storage.Files[i].Path == path {
			return &c.Storage.Files[i]
		}
	}
	return nil
}

func unit(c ignitionConfig, name string) *ignitionUnit {
	for i := range c.Systemd.Units {
		if c.Systemd.Units[i].Name == name {
			return &c.Systemd.Units[i]
		}
	}
	return nil
}

func TestNodeConfig(t *testing.T) {
	join := "https://203.0.113.10:8443#PIN.SECRET"
	c := node(t, NodeOptions{JoinString: join, Version: "1.4.2", Arch: "arm64", SysextSHA256: sum})

	assert.Equal(t, IgnitionVersion, c.Ignition.Version)
	assert.Nil(t, c.Passwd, "no SSH key, no user")
	assert.Nil(t, c.Ignition.Config)

	j := file(c, "/etc/unpack/join")
	require.NotNil(t, j)
	assert.Equal(t, 0o600, j.Mode)
	assert.Equal(t, join, decode(t, j.Contents.Source))

	raw := file(c, "/opt/extensions/unpack/unpack-1.4.2-arm64.raw")
	require.NotNil(t, raw, "the sysext image of the version and architecture")
	assert.Equal(t, "https://github.com/svnix-solutions/unpack/releases/download/v1.4.2/unpack-1.4.2-arm64.raw",
		raw.Contents.Source)
	require.NotNil(t, raw.Contents.Verification)
	assert.Equal(t, "sha256-"+sum, raw.Contents.Verification.Hash)

	require.Len(t, c.Storage.Links, 1)
	assert.Equal(t, "/etc/extensions/unpack.raw", c.Storage.Links[0].Path)
	assert.Equal(t, "/opt/extensions/unpack/unpack-1.4.2-arm64.raw", c.Storage.Links[0].Target)

	upd := file(c, "/etc/flatcar/update.conf")
	require.NotNil(t, upd)
	require.NotNil(t, upd.Overwrite)
	assert.True(t, *upd.Overwrite)
	assert.Contains(t, decode(t, upd.Contents.Source), "REBOOT_STRATEGY=off")

	for _, name := range []string{"docker.service", "unpack-user.service", "unpack.socket", "unpack.service"} {
		u := unit(c, name)
		require.NotNil(t, u, name)
		require.NotNil(t, u.Enabled, name)
		assert.True(t, *u.Enabled, name)
	}
	agent := unit(c, "unpack-join.service")
	require.NotNil(t, agent)
	assert.Contains(t, agent.Contents, "ExecStart=/usr/bin/unpackd join agent\n")
	assert.NotContains(t, agent.Contents, "--public-ip")
}

func TestNodeConfigOptions(t *testing.T) {
	merge := []byte(`{"ignition":{"version":"3.3.0"},"storage":{"files":[{"path":"/etc/x"}]}}`)
	c := node(t, NodeOptions{
		JoinString: "https://h:8443#P.S", Version: "2.0.0", Arch: "amd64", SysextSHA256: sum,
		ReleaseURL: "http://10.0.2.2:8790/", SSHKey: "ssh-ed25519 AAAA me", Ingress: true, Merge: merge,
	})
	require.NotNil(t, c.Passwd)
	require.Len(t, c.Passwd.Users, 1)
	assert.Equal(t, "core", c.Passwd.Users[0].Name)
	assert.Equal(t, []string{"ssh-ed25519 AAAA me"}, c.Passwd.Users[0].SSHAuthorizedKeys)

	raw := file(c, "/opt/extensions/unpack/unpack-2.0.0-amd64.raw")
	require.NotNil(t, raw)
	assert.Equal(t, "http://10.0.2.2:8790/download/v2.0.0/unpack-2.0.0-amd64.raw", raw.Contents.Source)

	assert.Contains(t, unit(c, "unpack-join.service").Contents,
		"ExecStart=/usr/bin/unpackd join agent --public-ip auto\n")

	require.NotNil(t, c.Ignition.Config)
	require.Len(t, c.Ignition.Config.Merge, 1)
	assert.JSONEq(t, string(merge), decode(t, c.Ignition.Config.Merge[0].Source))
}

func TestNodeConfigRefuses(t *testing.T) {
	ok := NodeOptions{JoinString: "https://h:8443#P.S", Version: "1.0.0", Arch: "amd64", SysextSHA256: sum}
	for name, change := range map[string]func(*NodeOptions){
		"architecture":   func(o *NodeOptions) { o.Arch = "riscv64" },
		"version":        func(o *NodeOptions) { o.Version = "latest" },
		"checksum":       func(o *NodeOptions) { o.SysextSHA256 = "" },
		"join string":    func(o *NodeOptions) { o.JoinString = "" },
		"two-line join":  func(o *NodeOptions) { o.JoinString = "a\nb" },
		"two-line key":   func(o *NodeOptions) { o.SSHKey = "ssh-ed25519 A\nx" },
		"merge not JSON": func(o *NodeOptions) { o.Merge = []byte("variant: flatcar") },
		"merge spec 2":   func(o *NodeOptions) { o.Merge = []byte(`{"ignition":{"version":"2.3.0"}}`) },
	} {
		t.Run(name, func(t *testing.T) {
			o := ok
			change(&o)
			_, err := NodeConfig(o)
			assert.Error(t, err)
		})
	}
	_, err := NodeConfig(ok)
	assert.NoError(t, err)
}

func TestInstaller(t *testing.T) {
	var c ignitionConfig
	require.NoError(t, json.Unmarshal(InstallerConfig(), &c))
	require.Len(t, c.Storage.Files, 1)
	assert.Equal(t, 0o755, c.Storage.Files[0].Mode)
	assert.Equal(t, string(installerScript), decode(t, c.Storage.Files[0].Contents.Source))
	require.Len(t, c.Systemd.Units, 1)
	assert.Contains(t, c.Systemd.Units[0].Contents, "TTYPath=/dev/console")

	s := IPXEScript("https://boot.example.com", "K7QM-2XRD")
	assert.True(t, strings.HasPrefix(s, "#!ipxe\n"))
	for _, want := range []string{
		"kernel https://stable.release.flatcar-linux.net/amd64-usr/current/flatcar_production_pxe.vmlinuz ",
		"initrd https://stable.release.flatcar-linux.net/arm64-usr/current/flatcar_production_pxe_image.cpio.gz",
		"ignition.config.url=https://boot.example.com/boot/installer.ign",
		"unpack.boot=https://boot.example.com unpack.code=K7QM-2XRD",
		"console=ttyS0,115200n8 console=tty0",
		"console=ttyAMA0,115200n8 console=tty0",
	} {
		assert.Contains(t, s, want)
	}
	assert.NotContains(t, KernelArgs("https://b.example.com", "", "amd64"), "unpack.code")
}
