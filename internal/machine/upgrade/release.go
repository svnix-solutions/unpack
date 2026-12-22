// Package upgrade replaces a machine's unpackd with a newer release.
//
// The daemon downloads the release for its architecture, checks it against the release's checksums.txt and copies
// itself aside. Then it starts a transient systemd unit running that copy with 'unpackd upgrade apply'. Outside the
// daemon's unit and its sandbox, the copy replaces the binary, restarts the daemon's unit and waits for the new
// unpackd to answer with the new version. If it doesn't, the copy puts itself back and restarts it. It records each
// step in a status file in the data directory, which the daemon reads back after its restart.
package upgrade

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Masterminds/semver"
	"github.com/svnix-solutions/unpack/flatcar"
)

const (
	// DefaultReleaseURL is where unpackd releases are published. A release's files are at
	// <url>/download/v<version>/<file>.
	DefaultReleaseURL = "https://github.com/svnix-solutions/unpack/releases"
	// githubReleasesAPI lists the releases at DefaultReleaseURL.
	githubReleasesAPI = "https://api.github.com/repos/svnix-solutions/unpack/releases?per_page=100"
	// ReleasesIndex is the file at another release URL that lists its releases, in the GitHub API's format: a JSON
	// array of objects with tag_name, draft, prerelease, published_at and html_url.
	ReleasesIndex = "releases.json"
	// ChecksumsFile is the release file with the SHA-256 of each of its other files, as sha256sum writes them.
	ChecksumsFile = "checksums.txt"

	// maxArchiveSize caps a downloaded release archive.
	maxArchiveSize = 512 << 20
)

// Release is a published unpackd release.
type Release struct {
	Version     *semver.Version
	PublishedAt time.Time
	URL         string
}

// Source is where releases are listed and downloaded from.
type Source struct {
	// URL is DefaultReleaseURL or another location laid out like it, such as a mirror or a test server.
	URL  string
	HTTP *http.Client
}

func (s Source) url() string {
	if s.URL == "" {
		return DefaultReleaseURL
	}
	return strings.TrimSuffix(s.URL, "/")
}

func (s Source) client() *http.Client {
	if s.HTTP != nil {
		return s.HTTP
	}
	return &http.Client{Timeout: 5 * time.Minute}
}

// BaseURL is where the releases are: DefaultReleaseURL or the configured location.
func (s Source) BaseURL() string { return s.url() }

// Checksum returns the SHA-256 of a release's file, from the release's checksums.
func (s Source) Checksum(ctx context.Context, version *semver.Version, name string) (string, error) {
	sums, err := s.get(ctx, fmt.Sprintf("%s/download/v%s/%s", s.url(), version, ChecksumsFile), 1<<20)
	if err != nil {
		return "", fmt.Errorf("download the release's checksums: %w", err)
	}
	return checksumOf(sums, name)
}

// ArchiveName is the release file with unpackd for an architecture.
func ArchiveName(arch string) string {
	return "unpackd_linux_" + arch + ".tar.gz"
}

// List returns the published releases, newest first. Drafts, pre-releases and tags that aren't versions are left out.
func (s Source) List(ctx context.Context) ([]Release, error) {
	u := s.url() + "/" + ReleasesIndex
	if s.url() == DefaultReleaseURL {
		u = githubReleasesAPI
	}
	body, err := s.get(ctx, u, 16<<20)
	if err != nil {
		return nil, fmt.Errorf("list releases: %w", err)
	}

	var raw []struct {
		TagName     string    `json:"tag_name"`
		Draft       bool      `json:"draft"`
		Prerelease  bool      `json:"prerelease"`
		PublishedAt time.Time `json:"published_at"`
		HTMLURL     string    `json:"html_url"`
	}
	if err = json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("list releases: read %s: %w", u, err)
	}
	var out []Release
	for _, r := range raw {
		if r.Draft || r.Prerelease || !strings.HasPrefix(r.TagName, "v") {
			continue
		}
		v, err := semver.NewVersion(r.TagName)
		if err != nil || v.Prerelease() != "" {
			continue
		}
		out = append(out, Release{Version: v, PublishedAt: r.PublishedAt, URL: r.HTMLURL})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version.GreaterThan(out[j].Version) })
	return out, nil
}

// Newer returns the releases newer than current, keeping their order.
func Newer(releases []Release, current *semver.Version) []Release {
	var out []Release
	for _, r := range releases {
		if r.Version.GreaterThan(current) {
			out = append(out, r)
		}
	}
	return out
}

// Download downloads unpackd of a release for an architecture, checks the archive against the release's checksums
// and extracts the binary to path.
func (s Source) Download(ctx context.Context, version *semver.Version, arch, path string) error {
	base := fmt.Sprintf("%s/download/v%s/", s.url(), version)
	name := ArchiveName(arch)

	sums, err := s.get(ctx, base+ChecksumsFile, 1<<20)
	if err != nil {
		return fmt.Errorf("download the release's checksums: %w", err)
	}
	want, err := checksumOf(sums, name)
	if err != nil {
		return err
	}

	archive, err := s.get(ctx, base+name, maxArchiveSize)
	if err != nil {
		return fmt.Errorf("download unpackd: %w", err)
	}
	sum := sha256.Sum256(archive)
	if got := hex.EncodeToString(sum[:]); got != want {
		return fmt.Errorf("%s doesn't match the release's checksum: got %s, want %s", name, got, want)
	}
	return extractBinary(archive, "unpackd", path)
}

// squashfsMagic starts a squashfs file system, which is what unpackd's system extension images are.
var squashfsMagic = []byte("hsqs")

// DownloadSysext downloads unpackd's system extension image of a release for an architecture to path, checked
// against the release's checksums.
func (s Source) DownloadSysext(ctx context.Context, version *semver.Version, arch, path string) error {
	base := fmt.Sprintf("%s/download/v%s/", s.url(), version)
	name := flatcar.SysextName(version.String(), arch)

	sums, err := s.get(ctx, base+ChecksumsFile, 1<<20)
	if err != nil {
		return fmt.Errorf("download the release's checksums: %w", err)
	}
	want, err := checksumOf(sums, name)
	if err != nil {
		return err
	}
	image, err := s.get(ctx, base+name, maxArchiveSize)
	if err != nil {
		return fmt.Errorf("download unpackd's system extension image: %w", err)
	}
	sum := sha256.Sum256(image)
	if got := hex.EncodeToString(sum[:]); got != want {
		return fmt.Errorf("%s doesn't match the release's checksum: got %s, want %s", name, got, want)
	}
	if !bytes.HasPrefix(image, squashfsMagic) {
		return fmt.Errorf("%s isn't a system extension image", name)
	}
	return writeFile(path, bytes.NewReader(image), 0o644)
}

func (s Source) get(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%s: not found", url)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", url, err)
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s: larger than %d MiB", url, limit>>20)
	}
	return b, nil
}

// checksumOf finds a file's SHA-256 in a checksums file written by sha256sum.
func checksumOf(sums []byte, name string) (string, error) {
	sc := bufio.NewScanner(bytes.NewReader(sums))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == name {
			sum := strings.ToLower(fields[0])
			if _, err := hex.DecodeString(sum); err != nil || len(sum) != 64 {
				return "", fmt.Errorf("the release's checksum of %s isn't a SHA-256: %q", name, fields[0])
			}
			return sum, nil
		}
	}
	return "", fmt.Errorf("the release's %s has no checksum for %s", ChecksumsFile, name)
}

// extractBinary writes the file called name from a .tar.gz archive to path, executable.
func extractBinary(archive []byte, name, path string) error {
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return fmt.Errorf("read the archive: %w", err)
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("the archive has no %s", name)
		}
		if err != nil {
			return fmt.Errorf("read the archive: %w", err)
		}
		if h.Typeflag != tar.TypeReg || filepath.Base(h.Name) != name || filepath.Dir(filepath.Clean(h.Name)) != "." {
			continue
		}
		return writeFile(path, io.LimitReader(tr, maxArchiveSize), 0o755)
	}
}

// writeFile writes a file through a temporary file in the same directory, so path is either the old file or the
// whole new one.
func writeFile(path string, r io.Reader, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = io.Copy(tmp, r); err != nil {
		tmp.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err = tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err = tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// copyFile copies src to dst through writeFile.
func copyFile(src, dst string, mode os.FileMode) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	return writeFile(dst, f, mode)
}
