package flatcar

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	iofs "io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	diskfs "github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/partition/gpt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/ulikunitz/xz"
)

// fakeRelease serves what installer images are made from: Flatcar's release, its signing key, a Debian package
// with systemd-boot, and iPXE.
type fakeRelease struct {
	srv      *httptest.Server
	key      *openpgp.Entity
	armored  []byte
	files    map[string][]byte
	mu       sync.Mutex
	requests []string
}

func fakePE(machine uint16) []byte {
	b := make([]byte, 0x100)
	copy(b, "MZ")
	b[0x3c] = 0x80
	copy(b[0x80:], "PE\x00\x00")
	b[0x84], b[0x85] = byte(machine), byte(machine>>8)
	return b
}

func fakeDeb(t *testing.T, member string, content []byte) []byte {
	var data bytes.Buffer
	zw, err := xz.NewWriter(&data)
	require.NoError(t, err)
	tw := tar.NewWriter(zw)
	for _, f := range []struct {
		name string
		body []byte
	}{{"./usr/share/doc/x", []byte("doc")}, {member, content}} {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.body))}))
		_, err = tw.Write(f.body)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, zw.Close())
	var ar bytes.Buffer
	ar.WriteString("!<arch>\n")
	for _, m := range []struct {
		name string
		body []byte
	}{{"debian-binary", []byte("2.0\n")}, {"control.tar.xz", []byte("x")}, {"data.tar.xz", data.Bytes()}} {
		fmt.Fprintf(&ar, "%-16s%-12d%-6d%-6d%-8s%-10d`\n", m.name, 0, 0, 0, "100644", len(m.body))
		ar.Write(m.body)
		if len(m.body)%2 == 1 {
			ar.WriteByte('\n')
		}
	}
	return ar.Bytes()
}

func newFakeRelease(t *testing.T) *fakeRelease {
	key, err := openpgp.NewEntity("Flatcar test", "", "test@example.invalid", nil)
	require.NoError(t, err)
	var armored bytes.Buffer
	w, err := armor.Encode(&armored, openpgp.PublicKeyType, nil)
	require.NoError(t, err)
	require.NoError(t, key.Serialize(w))
	require.NoError(t, w.Close())

	f := &fakeRelease{key: key, armored: armored.Bytes(), files: map[string][]byte{}}
	for _, arch := range []string{"amd64", "arm64"} {
		base := "/stable/" + arch + "-usr/"
		f.files[base+"current/version.txt"] = []byte("FLATCAR_BUILD=4757\nFLATCAR_VERSION=4757.2.6\n")
		f.sign(base+"4757.2.6/"+pxeKernel, []byte("kernel-"+arch))
		// arm64's initrd is large enough to make the image FAT32; amd64's stays FAT16.
		n := map[string]int{"amd64": 1000, "arm64": 450000}[arch]
		f.sign(base+"4757.2.6/"+pxeInitrd, bytes.Repeat([]byte("initrd-"+arch), n))
	}
	f.files["/ipxe/x86_64-efi/ipxe.efi"] = fakePE(0x8664)
	f.files["/ipxe/arm64-efi/ipxe.efi"] = fakePE(0xaa64)
	f.files["/deb/boot-arm64.deb"] = fakeDeb(t, "./usr/lib/systemd/boot/efi/systemd-bootaa64.efi", fakePE(0xaa64))
	f.files["/deb/boot-amd64.deb"] = fakeDeb(t, "./usr/lib/systemd/boot/efi/systemd-bootx64.efi", fakePE(0x8664))
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests = append(f.requests, r.URL.Path)
		b, ok := f.files[r.URL.Path]
		f.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeRelease) sign(path string, content []byte) {
	var sig bytes.Buffer
	if err := openpgp.DetachSign(&sig, f.key, bytes.NewReader(content), nil); err != nil {
		panic(err)
	}
	f.files[path] = content
	f.files[path+".sig"] = sig.Bytes()
}

func (f *fakeRelease) sources(t *testing.T) *Sources {
	pins := map[string]Pinned{}
	for _, arch := range []string{"amd64", "arm64"} {
		deb := f.files["/deb/boot-"+arch+".deb"]
		sum := sha256.Sum256(deb)
		efi := map[string]string{"amd64": "systemd-bootx64.efi", "arm64": "systemd-bootaa64.efi"}[arch]
		pins[arch] = Pinned{
			URLs:   []string{f.srv.URL + "/gone/boot.deb", f.srv.URL + "/deb/boot-" + arch + ".deb"},
			SHA256: hex.EncodeToString(sum[:]), Member: "./usr/lib/systemd/boot/efi/" + efi,
		}
	}
	return &Sources{
		CacheDir: t.TempDir(), FlatcarURL: f.srv.URL + "/%s", SigningKey: f.armored,
		SigningKeyFP: hex.EncodeToString(f.key.PrimaryKey.Fingerprint[:]),
		SystemdBoot:  pins, IPXEURL: f.srv.URL + "/ipxe/%s/ipxe.efi",
	}
}

func (f *fakeRelease) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, p := range f.requests {
		if strings.HasSuffix(p, path) {
			n++
		}
	}
	return n
}

// readImage returns the files of an image's partition, and checks its GPT.
func readImage(t *testing.T, path string) map[string]string {
	d, err := diskfs.Open(path, diskfs.WithOpenMode(diskfs.ReadOnly))
	require.NoError(t, err)
	defer d.Close()
	table, err := d.GetPartitionTable()
	require.NoError(t, err)
	parts := table.(*gpt.Table).Partitions
	require.Len(t, parts, 1)
	assert.Equal(t, ImagePartName, parts[0].Name)
	assert.Equal(t, gpt.EFISystemPartition, parts[0].Type)
	fs, err := d.GetFilesystem(1)
	require.NoError(t, err)
	assert.Equal(t, imageFSLabel, fs.Label())
	out := map[string]string{}
	require.NoError(t, iofs.WalkDir(fs, ".", func(p string, e iofs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		b, err := iofs.ReadFile(fs, p)
		out["/"+p] = string(b)
		return err
	}))
	return out
}

func TestBuildFullImage(t *testing.T) {
	f := newFakeRelease(t)
	src := f.sources(t)
	path := filepath.Join(t.TempDir(), "usb.img")
	img, err := BuildImage(context.Background(), path, ImageOptions{
		Arch: "arm64", BootURL: "https://boot.example.com/", Cluster: "prod", Sources: src,
	})
	require.NoError(t, err)
	assert.Equal(t, &Image{Kind: ImageFull, Arch: "arm64", FlatcarVersion: "4757.2.6", Size: 64 << 20}, img)

	files := readImage(t, path)
	assert.Equal(t, string(fakePE(0xaa64)), files["/EFI/BOOT/BOOTAA64.EFI"])
	assert.Equal(t, "kernel-arm64", files["/flatcar/vmlinuz"])
	assert.Equal(t, string(f.files["/stable/arm64-usr/4757.2.6/"+pxeInitrd]), files["/flatcar/initrd.cpio.gz"])
	assert.Equal(t, "timeout 5\ndefault unpack-1-screen.conf\n", files["/loader/loader.conf"])
	assert.Equal(t, "title Install Flatcar and join the cluster prod (screen)\nsort-key unpack-1\n"+
		"version Flatcar 4757.2.6\nlinux /flatcar/vmlinuz\ninitrd /flatcar/initrd.cpio.gz\n"+
		"options rd.systemd.gpt_auto=0 flatcar.first_boot=1 ignition.config.url=https://boot.example.com/boot/installer.ign "+
		"unpack.boot=https://boot.example.com console=ttyAMA0,115200n8 console=tty0\n",
		files["/loader/entries/unpack-1-screen.conf"])
	assert.Contains(t, files["/loader/entries/unpack-2-serial.conf"],
		"unpack.boot=https://boot.example.com console=tty0 console=ttyAMA0,115200n8\n")
	assert.Contains(t, files["/README.txt"], "Flatcar 4757.2.6 (stable, arm64)")
	assert.NotContains(t, strings.Join(mapValues(files), ""), "unpack.code")

	// A second image comes from the cache: no more downloads, except the remembered version.
	_, err = BuildImage(context.Background(), path, ImageOptions{
		Arch: "arm64", BootURL: "https://boot.example.com", Serial: true, Sources: src,
		InstallerConfig: "http://10.0.2.2:8000/installer.ign",
	})
	require.NoError(t, err)
	assert.Equal(t, 1, f.count(pxeInitrd))
	assert.Equal(t, 1, f.count("/deb/boot-arm64.deb"))
	assert.Equal(t, 1, f.count("version.txt"))
	files = readImage(t, path)
	assert.Equal(t, "timeout 5\ndefault unpack-2-serial.conf\n", files["/loader/loader.conf"])
	assert.Contains(t, files["/loader/entries/unpack-2-serial.conf"],
		"ignition.config.url=http://10.0.2.2:8000/installer.ign unpack.boot=https://boot.example.com ")

	// amd64 uses its own loader name and serial port.
	_, err = BuildImage(context.Background(), path, ImageOptions{Arch: "amd64", BootURL: "https://b.example.com",
		Sources: src})
	require.NoError(t, err)
	files = readImage(t, path)
	assert.Equal(t, string(fakePE(0x8664)), files["/EFI/BOOT/BOOTX64.EFI"])
	assert.Contains(t, files["/loader/entries/unpack-1-screen.conf"], "console=ttyS0,115200n8 console=tty0\n")
}

func mapValues(m map[string]string) []string {
	var out []string
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

func TestBuildNetImage(t *testing.T) {
	f := newFakeRelease(t)
	path := filepath.Join(t.TempDir(), "usb.img")
	img, err := BuildImage(context.Background(), path, ImageOptions{
		Kind: ImageNet, Arch: "amd64", BootURL: "https://boot.example.com", Cluster: "prod ${x}'", Sources: f.sources(t),
	})
	require.NoError(t, err)
	assert.Equal(t, &Image{Kind: ImageNet, Arch: "amd64", Size: 8 << 20}, img)
	files := readImage(t, path)
	assert.Equal(t, string(fakePE(0x8664)), files["/EFI/BOOT/BOOTX64.EFI"])
	script := files["/EFI/BOOT/autoexec.ipxe"]
	assert.True(t, strings.HasPrefix(script, "#!ipxe\necho Install Flatcar and join the cluster prod x\n"), script)
	assert.Contains(t, script, "dhcp && chain --autofree https://boot.example.com/boot/ipxe && exit ||\n")
	assert.Zero(t, f.count(pxeKernel), "a net image has no Flatcar")
	assert.Zero(t, f.count(".deb"))
}

func TestBuildImageRefuses(t *testing.T) {
	f := newFakeRelease(t)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "usb.img")
	for _, tc := range []struct {
		name string
		o    ImageOptions
		err  string
	}{
		{"kind", ImageOptions{Kind: "iso", Arch: "amd64", BootURL: "https://b"}, `image kind "iso"`},
		{"arch", ImageOptions{Arch: "riscv64", BootURL: "https://b"}, `architecture "riscv64"`},
		{"http", ImageOptions{Arch: "amd64", BootURL: "http://b"}, "isn't https://<hostname>"},
		{"path", ImageOptions{Arch: "amd64", BootURL: "https://b/x"}, "isn't https://<hostname>"},
		{"net config", ImageOptions{Kind: ImageNet, Arch: "amd64", BootURL: "https://b",
			InstallerConfig: "https://c/i.ign"}, "net image"},
		{"bad config", ImageOptions{Arch: "amd64", BootURL: "https://b", InstallerConfig: "file:///i.ign"},
			"isn't an http(s) URL"},
		{"space", ImageOptions{Arch: "amd64", BootURL: "https://b", InstallerConfig: "https://c/a b"},
			"spaces"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.o.Sources = f.sources(t)
			_, err := BuildImage(ctx, path, tc.o)
			require.ErrorContains(t, err, tc.err)
		})
	}

	t.Run("a bad signature", func(t *testing.T) {
		src := f.sources(t)
		f.mu.Lock()
		f.files["/stable/arm64-usr/4757.2.6/"+pxeKernel] = []byte("tampered")
		f.mu.Unlock()
		defer f.sign("/stable/arm64-usr/4757.2.6/"+pxeKernel, []byte("kernel-arm64"))
		_, err := BuildImage(ctx, path, ImageOptions{Arch: "arm64", BootURL: "https://b", Sources: src})
		require.ErrorContains(t, err, "doesn't match Flatcar's signature")
		assert.NoFileExists(t, filepath.Join(src.CacheDir, "flatcar", "arm64", "4757.2.6", pxeKernel))
	})
	t.Run("another signing key", func(t *testing.T) {
		src := f.sources(t)
		src.SigningKeyFP = SigningKeyFingerprint
		_, err := BuildImage(ctx, path, ImageOptions{Arch: "arm64", BootURL: "https://b", Sources: src})
		require.ErrorContains(t, err, "signing key isn't the expected one")
	})
	t.Run("a wrong checksum", func(t *testing.T) {
		src := f.sources(t)
		p := src.SystemdBoot["arm64"]
		p.SHA256 = strings.Repeat("0", 64)
		src.SystemdBoot = map[string]Pinned{"arm64": p}
		_, err := BuildImage(ctx, path, ImageOptions{Arch: "arm64", BootURL: "https://b", Sources: src})
		require.ErrorContains(t, err, "download systemd-boot")
		require.ErrorContains(t, err, "checksum")
	})
	t.Run("iPXE for another machine", func(t *testing.T) {
		src := f.sources(t)
		f.mu.Lock()
		f.files["/ipxe/arm64-efi/ipxe.efi"] = fakePE(0x8664)
		f.mu.Unlock()
		defer func() { f.files["/ipxe/arm64-efi/ipxe.efi"] = fakePE(0xaa64) }()
		_, err := BuildImage(ctx, path, ImageOptions{Kind: ImageNet, Arch: "arm64", BootURL: "https://b", Sources: src})
		require.ErrorContains(t, err, "not arm64")
	})
}

func TestImageFileName(t *testing.T) {
	assert.Equal(t, "unpack-installer-prod-eu-amd64.img", ImageFileName("prod eu", "amd64", ImageFull))
	assert.Equal(t, "unpack-installer-arm64-net.img", ImageFileName("", "arm64", ImageNet))
}

func TestInstallerSkipsTheStick(t *testing.T) {
	assert.Contains(t, string(installerScript), "STICK="+ImagePartName+" ")
}

func TestDebianPins(t *testing.T) {
	for arch, p := range SystemdBoot {
		assert.Len(t, p.SHA256, 64, arch)
		assert.Len(t, p.URLs, 2, arch)
		assert.True(t, strings.HasSuffix(p.URLs[0], "_"+arch+".deb"), arch)
	}
}

func TestDownloadsRetry(t *testing.T) {
	waits := retryWaits
	retryWaits = []time.Duration{time.Millisecond, time.Millisecond}
	defer func() { retryWaits = waits }()

	f := newFakeRelease(t)
	inner := f.srv.Config.Handler
	var mu sync.Mutex
	failed := map[string]bool{}
	// The version answers 503 once, and the initrd's first download is cut off halfway.
	f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		first := !failed[r.URL.Path]
		failed[r.URL.Path] = true
		mu.Unlock()
		switch {
		case first && strings.HasSuffix(r.URL.Path, "version.txt"):
			http.Error(w, "busy", http.StatusServiceUnavailable)
		case first && strings.HasSuffix(r.URL.Path, pxeInitrd):
			w.Header().Set("Content-Length", "1000000")
			_, _ = w.Write([]byte("partial"))
			conn, _, _ := http.NewResponseController(w).Hijack()
			conn.Close()
		default:
			inner.ServeHTTP(w, r)
		}
	})
	path := filepath.Join(t.TempDir(), "usb.img")
	_, err := BuildImage(context.Background(), path, ImageOptions{Arch: "amd64", BootURL: "https://b", Sources: f.sources(t)})
	require.NoError(t, err)
	assert.Equal(t, string(f.files["/stable/amd64-usr/4757.2.6/"+pxeInitrd]), readImage(t, path)["/flatcar/initrd.cpio.gz"])
	// Each failed once, then was served on the next try.
	assert.True(t, failed["/stable/amd64-usr/current/version.txt"] && failed["/stable/amd64-usr/4757.2.6/"+pxeInitrd])
	assert.Equal(t, 1, f.count("version.txt"))
	assert.Equal(t, 1, f.count("amd64-usr/4757.2.6/"+pxeInitrd))

	// A missing file isn't tried again.
	src := f.sources(t)
	src.IPXEURL = f.srv.URL + "/missing/%s"
	_, err = BuildImage(context.Background(), path, ImageOptions{Kind: ImageNet, Arch: "amd64", BootURL: "https://b", Sources: src})
	require.ErrorContains(t, err, "404")
	assert.Equal(t, 1, f.count("/missing/x86_64-efi"))
}
