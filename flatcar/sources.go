package flatcar

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ulikunitz/xz"
)

// SigningKeyFingerprint is the primary key of Flatcar's image signing key, which signs the PXE kernel and initrd.
// The key itself is fetched from SigningKeyURL, so new subkeys need no change here.
const (
	SigningKeyFingerprint = "F88CFEDEFF29A5B4D9523864E25D9AED0593B34A"
	SigningKeyURL         = "https://www.flatcar.org/security/image-signing-key/Flatcar_Image_Signing_Key.asc"
	// IPXEURL is where iPXE's UEFI builds are, per iPXE platform (x86_64-efi or arm64-efi).
	IPXEURL = "https://boot.ipxe.org/%s/ipxe.efi"
)

// Pinned is a file that must match a SHA-256 checksum, from the first of its URLs that answers.
type Pinned struct {
	URLs   []string
	SHA256 string
	// Member is the file to take out of a Debian package (.deb), if it is one.
	Member string
}

// SystemdBoot is systemd-boot's UEFI binary, from Debian 13's systemd-boot-efi package, per architecture. The
// checksums are those of Debian's signed package index; snapshot.debian.org keeps the packages once newer ones
// replace them.
var SystemdBoot = map[string]Pinned{
	"amd64": debianPackage("systemd-boot-efi_257.13-1~deb13u1_amd64.deb",
		"390ecdcef9bbb753f51bb6d8f696bdae2f1dbedde7239c49ccb2512f137a8933", "systemd-bootx64.efi"),
	"arm64": debianPackage("systemd-boot-efi_257.13-1~deb13u1_arm64.deb",
		"0e4529d9a72b35c31f34151ef8a0df20f322cfef679f4f5439394e60505b91a2", "systemd-bootaa64.efi"),
}

func debianPackage(file, sum, efi string) Pinned {
	return Pinned{
		URLs: []string{
			"https://deb.debian.org/debian/pool/main/s/systemd/" + file,
			"https://snapshot.debian.org/archive/debian/20261220T000000Z/pool/main/s/systemd/" + file,
		},
		SHA256: sum,
		Member: "./usr/lib/systemd/boot/efi/" + efi,
	}
}

// Sources fetches and caches the files of installer images. The zero value is ready to use, with no cache.
type Sources struct {
	// CacheDir keeps the downloads between builds. Empty means a temporary directory per Sources.
	CacheDir string
	Client   *http.Client
	// Overrides, for tests. Empty means the public ones above.
	FlatcarURL   string // as FlatcarReleaseURL, with %s for the channel
	SigningKey   []byte // an armored key ring, instead of fetching SigningKeyURL
	SigningKeyFP string
	SystemdBoot  map[string]Pinned
	IPXEURL      string
	IPXEMaxAge   time.Duration // how long a cached iPXE is used; default 7 days
	// Progress, if set, is told about each download before it starts.
	Progress       func(msg string)
	mu             sync.Mutex
	tmp            string
	cachedVersions map[string]versionAt
}

type versionAt struct {
	version string
	at      time.Time
}

func (s *Sources) client() *http.Client {
	if s.Client != nil {
		return s.Client
	}
	return &http.Client{Timeout: 30 * time.Minute}
}

func (s *Sources) dir(parts ...string) (string, error) {
	s.mu.Lock()
	base := s.CacheDir
	if base == "" {
		if s.tmp == "" {
			t, err := os.MkdirTemp("", "unpack-installer-")
			if err != nil {
				s.mu.Unlock()
				return "", err
			}
			s.tmp = t
		}
		base = s.tmp
	}
	s.mu.Unlock()
	d := filepath.Join(append([]string{base}, parts...)...)
	return d, os.MkdirAll(d, 0o755)
}

func (s *Sources) flatcarBase(arch string) string {
	u := s.FlatcarURL
	if u == "" {
		u = FlatcarReleaseURL
	}
	return fmt.Sprintf(u, "stable") + "/" + arch + "-usr"
}

var versionRe = regexp.MustCompile(`(?m)^FLATCAR_VERSION=([0-9][0-9.]*)$`)

// FlatcarVersion returns the current release of Flatcar's stable channel for arch, which installer images boot.
// It's remembered for 10 minutes.
func (s *Sources) FlatcarVersion(ctx context.Context, arch string) (string, error) {
	if err := checkArch(arch); err != nil {
		return "", err
	}
	s.mu.Lock()
	if v, ok := s.cachedVersions[arch]; ok && time.Since(v.at) < 10*time.Minute {
		s.mu.Unlock()
		return v.version, nil
	}
	s.mu.Unlock()
	b, err := s.get(ctx, s.flatcarBase(arch)+"/current/version.txt", 1<<16)
	if err != nil {
		return "", fmt.Errorf("find Flatcar's current stable release: %w", err)
	}
	m := versionRe.FindSubmatch(b)
	if m == nil {
		return "", errors.New("find Flatcar's current stable release: no FLATCAR_VERSION in version.txt")
	}
	s.mu.Lock()
	if s.cachedVersions == nil {
		s.cachedVersions = map[string]versionAt{}
	}
	s.cachedVersions[arch] = versionAt{string(m[1]), time.Now()}
	s.mu.Unlock()
	return string(m[1]), nil
}

func checkArch(arch string) error {
	if arch != "amd64" && arch != "arm64" {
		return fmt.Errorf("architecture %q isn't supported: amd64 or arm64", arch)
	}
	return nil
}

// get reads a small file.
func (s *Sources) get(ctx context.Context, url string, limit int64) ([]byte, error) {
	var b []byte
	err := s.retry(ctx, func() error {
		resp, err := s.open(ctx, url)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if b, err = io.ReadAll(io.LimitReader(resp.Body, limit+1)); err != nil {
			return transient{fmt.Errorf("read %s: %w", url, err)}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", url, limit)
	}
	return b, nil
}

// transient is an error worth trying again: the network, or the server's own (5xx, 429).
type transient struct{ error }

func (t transient) Unwrap() error { return t.error }

// retryWaits are the pauses between tries of a download that failed for a transient reason.
var retryWaits = []time.Duration{2 * time.Second, 5 * time.Second}

func (s *Sources) retry(ctx context.Context, try func() error) error {
	for i := 0; ; i++ {
		err := try()
		var t transient
		if err == nil || !errors.As(err, &t) || i == len(retryWaits) {
			return err
		}
		select {
		case <-time.After(retryWaits[i]):
		case <-ctx.Done():
			return err
		}
	}
}

func (s *Sources) open(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.client().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		return nil, transient{err}
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		err = fmt.Errorf("GET %s: %s", url, resp.Status)
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
			return nil, transient{err}
		}
		return nil, err
	}
	return resp, nil
}

// download writes url to path through a temporary file, checking it with check before it takes path's place. A
// download that fails for a transient reason is tried again from the start.
func (s *Sources) download(ctx context.Context, url, path string, check func(tmp string) error) error {
	if s.Progress != nil {
		s.Progress("Downloading " + url)
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".download-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = s.retry(ctx, func() error {
		resp, err := s.open(ctx, url)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err = f.Truncate(0); err != nil {
			return err
		}
		if _, err = f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		if _, err = io.Copy(f, resp.Body); err != nil {
			if ctx.Err() != nil {
				return err
			}
			return transient{fmt.Errorf("download %s: %w", url, err)}
		}
		return nil
	})
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if check != nil {
		if err = check(f.Name()); err != nil {
			return err
		}
	}
	return os.Rename(f.Name(), path)
}

func exists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular() && st.Size() > 0
}

// PXE files of a Flatcar release.
const (
	pxeKernel = "flatcar_production_pxe.vmlinuz"
	pxeInitrd = "flatcar_production_pxe_image.cpio.gz"
)

// FlatcarPXE returns the paths of the PXE kernel and initrd of a stable Flatcar release, downloaded once and
// checked against Flatcar's signatures.
func (s *Sources) FlatcarPXE(ctx context.Context, arch, version string) (kernel, initrd string, err error) {
	if err = checkArch(arch); err != nil {
		return "", "", err
	}
	if !regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`).MatchString(version) {
		return "", "", fmt.Errorf("Flatcar version %q isn't valid", version)
	}
	dir, err := s.dir("flatcar", arch, version)
	if err != nil {
		return "", "", err
	}
	var keys openpgp.EntityList
	paths := make([]string, 2)
	for i, name := range []string{pxeKernel, pxeInitrd} {
		paths[i] = filepath.Join(dir, name)
		if exists(paths[i]) {
			continue
		}
		if keys == nil {
			if keys, err = s.signingKey(ctx); err != nil {
				return "", "", err
			}
		}
		url := s.flatcarBase(arch) + "/" + version + "/" + name
		sig, err := s.get(ctx, url+".sig", 1<<16)
		if err != nil {
			return "", "", fmt.Errorf("download Flatcar's signature: %w", err)
		}
		err = s.download(ctx, url, paths[i], func(tmp string) error { return verify(keys, tmp, sig, name) })
		if err != nil {
			return "", "", err
		}
	}
	return paths[0], paths[1], nil
}

func (s *Sources) signingKey(ctx context.Context) (openpgp.EntityList, error) {
	armored, fp := s.SigningKey, s.SigningKeyFP
	if armored == nil {
		b, err := s.get(ctx, SigningKeyURL, 1<<20)
		if err != nil {
			return nil, fmt.Errorf("download Flatcar's signing key: %w", err)
		}
		armored = b
	}
	if fp == "" {
		fp = SigningKeyFingerprint
	}
	keys, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(armored))
	if err != nil {
		return nil, fmt.Errorf("read Flatcar's signing key: %w", err)
	}
	for _, k := range keys {
		if strings.EqualFold(hex.EncodeToString(k.PrimaryKey.Fingerprint), fp) {
			return openpgp.EntityList{k}, nil
		}
	}
	return nil, fmt.Errorf("Flatcar's signing key isn't the expected one (%s)", fp)
}

func verify(keys openpgp.EntityList, path string, sig []byte, name string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if bytes.HasPrefix(sig, []byte("-----BEGIN")) {
		_, err = openpgp.CheckArmoredDetachedSignature(keys, f, bytes.NewReader(sig), nil)
	} else {
		_, err = openpgp.CheckDetachedSignature(keys, f, bytes.NewReader(sig), nil)
	}
	if err != nil {
		return fmt.Errorf("%s doesn't match Flatcar's signature: %w", name, err)
	}
	return nil
}

// SystemdBootEFI returns the path of systemd-boot's UEFI binary for arch, checked against its pinned checksum.
func (s *Sources) SystemdBootEFI(ctx context.Context, arch string) (string, error) {
	if err := checkArch(arch); err != nil {
		return "", err
	}
	pins := s.SystemdBoot
	if pins == nil {
		pins = SystemdBoot
	}
	pin, ok := pins[arch]
	if !ok {
		return "", fmt.Errorf("no systemd-boot for %s", arch)
	}
	dir, err := s.dir("systemd-boot")
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, pin.SHA256+".efi")
	if exists(path) {
		return path, nil
	}
	var errs []error
	for _, url := range pin.URLs {
		err = s.download(ctx, url, path, func(tmp string) error {
			if err := checkSum(tmp, pin.SHA256); err != nil {
				return fmt.Errorf("%s: %w", url, err)
			}
			if pin.Member == "" {
				return nil
			}
			return extractDeb(tmp, pin.Member)
		})
		if err == nil {
			return path, nil
		}
		errs = append(errs, err)
	}
	return "", fmt.Errorf("download systemd-boot: %w", errors.Join(errs...))
}

func checkSum(path, want string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("checksum %s, expected %s", got, want)
	}
	return nil
}

// extractDeb replaces the Debian package at path with one of its files.
func extractDeb(path, member string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	data, err := debData(f)
	if err != nil {
		f.Close()
		return fmt.Errorf("read the package: %w", err)
	}
	zr, err := xz.NewReader(bufio.NewReader(data))
	if err != nil {
		f.Close()
		return fmt.Errorf("read the package's data: %w", err)
	}
	tr := tar.NewReader(zr)
	var out []byte
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			f.Close()
			return fmt.Errorf("read the package's data: %w", err)
		}
		if h.Name == member {
			if out, err = io.ReadAll(io.LimitReader(tr, 16<<20)); err != nil {
				f.Close()
				return err
			}
			break
		}
	}
	f.Close()
	if out == nil {
		return fmt.Errorf("the package has no %s", member)
	}
	return os.WriteFile(path, out, 0o644)
}

// debData returns the data.tar.xz member of a Debian package, an ar archive.
func debData(r io.Reader) (io.Reader, error) {
	br := bufio.NewReader(r)
	magic := make([]byte, 8)
	if _, err := io.ReadFull(br, magic); err != nil || string(magic) != "!<arch>\n" {
		return nil, errors.New("not an ar archive")
	}
	for {
		h := make([]byte, 60)
		if _, err := io.ReadFull(br, h); err != nil {
			return nil, errors.New("no data.tar.xz")
		}
		name := strings.TrimRight(strings.TrimSpace(string(h[0:16])), "/")
		var size int64
		if _, err := fmt.Sscan(strings.TrimSpace(string(h[48:58])), &size); err != nil || size < 0 {
			return nil, errors.New("bad ar header")
		}
		if name == "data.tar.xz" {
			return io.LimitReader(br, size), nil
		}
		if _, err := br.Discard(int(size + size%2)); err != nil {
			return nil, errors.New("no data.tar.xz")
		}
	}
}

// IPXE returns the path of iPXE's UEFI build for arch. iPXE publishes rolling builds, so it can't be pinned: it's
// fetched over HTTPS and kept for IPXEMaxAge.
func (s *Sources) IPXE(ctx context.Context, arch string) (string, error) {
	if err := checkArch(arch); err != nil {
		return "", err
	}
	platform := map[string]string{"amd64": "x86_64-efi", "arm64": "arm64-efi"}[arch]
	dir, err := s.dir("ipxe", arch)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "ipxe.efi")
	maxAge := s.IPXEMaxAge
	if maxAge == 0 {
		maxAge = 7 * 24 * time.Hour
	}
	if st, err := os.Stat(path); err == nil && time.Since(st.ModTime()) < maxAge {
		return path, nil
	}
	u := s.IPXEURL
	if u == "" {
		u = IPXEURL
	}
	err = s.download(ctx, fmt.Sprintf(u, platform), path, func(tmp string) error { return checkEFI(tmp, arch) })
	if err != nil {
		if exists(path) { // an older copy still works
			return path, nil
		}
		return "", fmt.Errorf("download iPXE: %w", err)
	}
	return path, nil
}

// checkEFI checks that path is a UEFI application for arch.
func checkEFI(path, arch string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if len(b) < 0x40 || len(b) > 16<<20 || string(b[:2]) != "MZ" {
		return errors.New("not a UEFI application")
	}
	pe := int(b[0x3c]) | int(b[0x3d])<<8 | int(b[0x3e])<<16 | int(b[0x3f])<<24
	if pe < 0 || pe+6 > len(b) || string(b[pe:pe+4]) != "PE\x00\x00" {
		return errors.New("not a UEFI application")
	}
	machine := int(b[pe+4]) | int(b[pe+5])<<8
	if want := map[string]int{"amd64": 0x8664, "arm64": 0xaa64}[arch]; machine != want {
		return fmt.Errorf("a UEFI application for machine type %#x, not %s", machine, arch)
	}
	return nil
}
