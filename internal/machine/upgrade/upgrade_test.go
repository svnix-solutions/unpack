package upgrade

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Masterminds/semver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/api/pb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func tarGz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, content := range files {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(content)),
			Typeflag: tar.TypeReg}))
		_, err := tw.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return buf.Bytes()
}

// releaseServer serves releases laid out like GitHub's: files maps a release-relative path to its content.
func releaseServer(t *testing.T, index string, files map[string][]byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/"+ReleasesIndex {
			_, _ = w.Write([]byte(index))
			return
		}
		if b, ok := files[strings.TrimPrefix(r.URL.Path, "/download/")]; ok {
			_, _ = w.Write(b)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// release returns the files of a release with an unpackd archive holding binary, and its checksums.
func release(t *testing.T, version, binary string) map[string][]byte {
	archive := tarGz(t, map[string]string{"unpackd": binary})
	sum := sha256.Sum256(archive)
	other := sha256.Sum256([]byte("other"))
	sums := fmt.Sprintf("%s  unpack_linux_amd64.tar.gz\n%s  %s\n", hex.EncodeToString(other[:]),
		hex.EncodeToString(sum[:]), ArchiveName("amd64"))
	return map[string][]byte{
		"v" + version + "/" + ArchiveName("amd64"): archive,
		"v" + version + "/" + ChecksumsFile:        []byte(sums),
	}
}

const index = `[
  {"tag_name": "v0.1.0", "published_at": "2026-12-01T10:00:00Z", "html_url": "https://example.com/v0.1.0"},
  {"tag_name": "v0.3.0", "published_at": "2026-12-15T10:00:00Z", "html_url": "https://example.com/v0.3.0"},
  {"tag_name": "v0.4.0", "draft": true},
  {"tag_name": "v0.4.0-rc.1", "prerelease": true},
  {"tag_name": "nightly"},
  {"tag_name": "v0.2.0", "published_at": "2026-12-09T10:00:00Z", "html_url": "https://example.com/v0.2.0"}
]`

func TestListAndNewer(t *testing.T) {
	t.Parallel()
	srv := releaseServer(t, index, nil)

	releases, err := Source{URL: srv.URL}.List(context.Background())
	require.NoError(t, err)
	var versions []string
	for _, r := range releases {
		versions = append(versions, r.Version.String())
	}
	assert.Equal(t, []string{"0.3.0", "0.2.0", "0.1.0"}, versions, "newest first, without drafts, pre-releases, other tags")
	assert.Equal(t, "https://example.com/v0.3.0", releases[0].URL)

	newer := Newer(releases, semver.MustParse("0.1.0"))
	require.Len(t, newer, 2)
	assert.Equal(t, "0.3.0", newer[0].Version.String())
	assert.Empty(t, Newer(releases, semver.MustParse("0.3.0")))
	assert.Len(t, Newer(releases, semver.MustParse("0.0.0-e2e")), 3)
}

func TestDownload(t *testing.T) {
	t.Parallel()
	files := release(t, "0.2.0", "new unpackd")
	bad := release(t, "0.3.0", "new unpackd")
	bad["v0.3.0/"+ArchiveName("amd64")] = tarGz(t, map[string]string{"unpackd": "tampered"})
	noBinary := release(t, "0.4.0", "x")
	noBinary["v0.4.0/"+ArchiveName("amd64")] = tarGz(t, map[string]string{"README": "x"})
	sum := sha256.Sum256(noBinary["v0.4.0/"+ArchiveName("amd64")])
	noBinary["v0.4.0/"+ChecksumsFile] = []byte(hex.EncodeToString(sum[:]) + "  " + ArchiveName("amd64") + "\n")
	for k, v := range bad {
		files[k] = v
	}
	for k, v := range noBinary {
		files[k] = v
	}
	srv := releaseServer(t, index, files)
	src := Source{URL: srv.URL + "/"}
	dir := t.TempDir()
	ctx := context.Background()

	path := filepath.Join(dir, "unpackd.new")
	require.NoError(t, src.Download(ctx, semver.MustParse("0.2.0"), "amd64", path))
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "new unpackd", string(b))
	fi, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), fi.Mode().Perm())

	err = src.Download(ctx, semver.MustParse("0.3.0"), "amd64", filepath.Join(dir, "bad"))
	assert.ErrorContains(t, err, "doesn't match the release's checksum")
	assert.NoFileExists(t, filepath.Join(dir, "bad"))

	err = src.Download(ctx, semver.MustParse("0.2.0"), "arm64", filepath.Join(dir, "arm"))
	assert.ErrorContains(t, err, "has no checksum for unpackd_linux_arm64.tar.gz")

	err = src.Download(ctx, semver.MustParse("0.4.0"), "amd64", filepath.Join(dir, "none"))
	assert.ErrorContains(t, err, "the archive has no unpackd")

	err = src.Download(ctx, semver.MustParse("0.9.0"), "amd64", filepath.Join(dir, "missing"))
	assert.ErrorContains(t, err, "not found")
}

type fakeSystem struct {
	exe, unit, osID string
	sysext          string
	unitErr         error
	version         string
	versionErr      error
	applied         []string
	applyBinary     string
}

func (f *fakeSystem) Executable() (string, error) { return f.exe, nil }
func (f *fakeSystem) Unit() (string, error)       { return f.unit, f.unitErr }
func (f *fakeSystem) OSID() string                { return f.osID }
func (f *fakeSystem) Sysext() string              { return f.sysext }
func (f *fakeSystem) BinaryVersion(context.Context, string) (string, error) {
	return f.version, f.versionErr
}
func (f *fakeSystem) StartApply(_ context.Context, binary string, args []string) error {
	f.applyBinary, f.applied = binary, args
	return nil
}

func newTestServer(t *testing.T, version string, sys *fakeSystem, files map[string][]byte) (*Server, string) {
	t.Helper()
	srv := releaseServer(t, index, files)
	dataDir := t.TempDir()
	if sys.exe == "" {
		sys.exe = filepath.Join(t.TempDir(), "unpackd")
		require.NoError(t, os.WriteFile(sys.exe, []byte("old unpackd"), 0o755))
	}
	if sys.unit == "" {
		sys.unit = "unpack.service"
	}
	s := NewServer(Source{URL: srv.URL}, dataDir, version, sys)
	s.arch = "amd64"
	return s, dataDir
}

func TestUpgradeDaemon(t *testing.T) {
	t.Parallel()
	sys := &fakeSystem{version: "0.3.0"}
	s, dataDir := newTestServer(t, "0.1.0", sys, release(t, "0.3.0", "new unpackd"))
	ctx := context.Background()

	resp, err := s.ListReleases(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	assert.True(t, resp.CanUpgrade)
	assert.Equal(t, "0.1.0", resp.Version)
	require.Len(t, resp.Releases, 2)
	assert.Equal(t, "0.3.0", resp.Releases[0].Version)

	st, err := s.GetUpgradeStatus(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	assert.Equal(t, pb.UpgradeStatus_IDLE, st.State)

	// No version: the newest release.
	st, err = s.UpgradeDaemon(ctx, &pb.UpgradeDaemonRequest{})
	require.NoError(t, err)
	assert.Equal(t, pb.UpgradeStatus_RESTARTING, st.State)
	assert.Equal(t, "0.1.0", st.FromVersion)
	assert.Equal(t, "0.3.0", st.ToVersion)

	dir := filepath.Join(dataDir, DirName)
	b, err := os.ReadFile(filepath.Join(dir, newBinary))
	require.NoError(t, err)
	assert.Equal(t, "new unpackd", string(b))
	b, err = os.ReadFile(filepath.Join(dir, oldBinary))
	require.NoError(t, err)
	assert.Equal(t, "old unpackd", string(b), "the running binary is kept")

	assert.Equal(t, filepath.Join(dir, oldBinary), sys.applyBinary, "the old binary runs the upgrade")
	assert.Equal(t, []string{"upgrade", "apply", "--dir", dir, "--unit", "unpack.service", "--target", sys.exe,
		"--from", "0.1.0", "--to", "0.3.0"}, sys.applied)

	st, err = s.GetUpgradeStatus(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	assert.Equal(t, pb.UpgradeStatus_RESTARTING, st.State, "the status is on disk for the restarted daemon")

	_, err = s.UpgradeDaemon(ctx, &pb.UpgradeDaemonRequest{Version: "0.3.0"})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.ErrorContains(t, err, "an upgrade to 0.3.0 is already going")

	// An upgrade that never finished is reported as failed, and another can start.
	s.now = func() time.Time { return time.Now().Add(time.Hour) }
	st, err = s.GetUpgradeStatus(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	assert.Equal(t, pb.UpgradeStatus_FAILED, st.State)
	assert.Contains(t, st.Error, "didn't finish")
}

func TestUpgradeDaemonRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	tests := []struct {
		name    string
		version string
		sys     *fakeSystem
		req     string
		code    codes.Code
		want    string
	}{
		{name: "older", version: "0.3.0", req: "0.2.0", code: codes.FailedPrecondition,
			want: "unpackd 0.3.0 is running: upgrades only go to newer versions, not back to 0.2.0"},
		{name: "same", version: "0.3.0", req: "v0.3.0", code: codes.FailedPrecondition,
			want: "unpackd 0.3.0 is already running"},
		{name: "newest already", version: "0.3.0", code: codes.FailedPrecondition,
			want: "unpackd 0.3.0 is already the newest release"},
		{name: "not a version", version: "0.1.0", req: "latest", code: codes.InvalidArgument, want: `"latest" isn't a version`},
		{name: "flatcar without the extension", version: "0.1.0", sys: &fakeSystem{osID: "flatcar"},
			code: codes.FailedPrecondition, want: "unpackd on Flatcar must come from the unpack system extension"},
		{name: "system path", version: "0.1.0", sys: &fakeSystem{exe: "/usr/bin/unpackd"}, code: codes.FailedPrecondition,
			want: "unpackd is at /usr/bin/unpackd, which belongs to the system"},
		{name: "no systemd", version: "0.1.0", code: codes.FailedPrecondition,
			sys:  &fakeSystem{unitErr: errors.New("unpackd isn't running as a systemd service, so it can't restart itself")},
			want: "isn't running as a systemd service"},
		{name: "dev build", version: "dev", req: "0.3.0", code: codes.FailedPrecondition,
			want: `unpackd's version "dev" isn't a release version`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			sys := tt.sys
			if sys == nil {
				sys = &fakeSystem{}
			}
			s, _ := newTestServer(t, tt.version, sys, nil)
			_, err := s.UpgradeDaemon(ctx, &pb.UpgradeDaemonRequest{Version: tt.req})
			assert.Equal(t, tt.code, status.Code(err))
			assert.ErrorContains(t, err, tt.want)
			assert.Nil(t, sys.applied)
		})
	}

	// A machine that can't upgrade still lists its version and the releases, with the reason.
	s, _ := newTestServer(t, "0.1.0", &fakeSystem{osID: "flatcar"}, nil)
	resp, err := s.ListReleases(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	assert.False(t, resp.CanUpgrade)
	assert.Contains(t, resp.Reason, "Flatcar")
	assert.Len(t, resp.Releases, 2)
}

func TestUpgradeDaemonFailsBeforeRestart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// The binary reports another version: nothing is replaced.
	sys := &fakeSystem{version: "0.2.9"}
	s, _ := newTestServer(t, "0.1.0", sys, release(t, "0.3.0", "new unpackd"))
	st, err := s.UpgradeDaemon(ctx, &pb.UpgradeDaemonRequest{Version: "0.3.0"})
	require.NoError(t, err)
	assert.Equal(t, pb.UpgradeStatus_FAILED, st.State)
	assert.Equal(t, `the downloaded unpackd says it's version "0.2.9", not 0.3.0`, st.Error)
	assert.Nil(t, sys.applied)

	// Then a good one can go.
	sys.version = "0.3.0"
	st, err = s.UpgradeDaemon(ctx, &pb.UpgradeDaemonRequest{Version: "0.3.0"})
	require.NoError(t, err)
	assert.Equal(t, pb.UpgradeStatus_RESTARTING, st.State)

	// A release that isn't there.
	sys2 := &fakeSystem{version: "0.2.0"}
	s2, _ := newTestServer(t, "0.1.0", sys2, nil)
	st, err = s2.UpgradeDaemon(ctx, &pb.UpgradeDaemonRequest{Version: "0.2.0"})
	require.NoError(t, err)
	assert.Equal(t, pb.UpgradeStatus_FAILED, st.State)
	assert.Contains(t, st.Error, "download the release's checksums")
	assert.NotNil(t, st.FinishedAt)
}

func TestUnitFromCgroup(t *testing.T) {
	t.Parallel()
	unit, err := unitFromCgroup(bufio.NewScanner(strings.NewReader("0::/system.slice/unpack.service\n")))
	require.NoError(t, err)
	assert.Equal(t, "unpack.service", unit)

	unit, err = unitFromCgroup(bufio.NewScanner(strings.NewReader(
		"12:cpu,cpuacct:/system.slice/unpack.service\n1:name=systemd:/system.slice/unpack.service\n")))
	require.NoError(t, err)
	assert.Equal(t, "unpack.service", unit)

	_, err = unitFromCgroup(bufio.NewScanner(strings.NewReader("0::/user.slice/user-1000.slice/session-3.scope\n")))
	assert.ErrorContains(t, err, "isn't running as a systemd service")
}

// fakeUnit plays the daemon's unit: restarting it runs whatever binary is at target.
type fakeUnit struct {
	target   string
	running  string // version answering
	pid      int
	restarts int
	// versions maps a binary's content to the version it answers with; "" for one that doesn't come up.
	versions map[string]string
	// crashAfter makes a version answer once, then restart.
	crashAfter string
}

func (u *fakeUnit) restart(context.Context, string) error {
	u.restarts++
	u.pid++
	b, _ := os.ReadFile(u.target)
	u.running = u.versions[string(b)]
	if u.running == "" {
		return errors.New("restart unpack.service: exit status 1: Job for unpack.service failed")
	}
	return nil
}

func (u *fakeUnit) mainPID(context.Context, string) (string, error) {
	pid := u.pid
	if u.running == u.crashAfter {
		u.pid++
	}
	return fmt.Sprint(pid), nil
}

func (u *fakeUnit) version(context.Context) (string, error) {
	if u.running == "" {
		return "", errors.New("connection refused")
	}
	return u.running, nil
}

func newApplier(t *testing.T, u *fakeUnit) Applier {
	t.Helper()
	dir := t.TempDir()
	u.target = filepath.Join(t.TempDir(), "unpackd")
	require.NoError(t, os.WriteFile(u.target, []byte("old"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, oldBinary), []byte("old"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, newBinary), []byte("new"), 0o755))
	require.NoError(t, writeStatus(dir, &pb.UpgradeStatus{State: pb.UpgradeStatus_RESTARTING, FromVersion: "0.1.0",
		ToVersion: "0.2.0", StartedAt: timestamppb.Now()}))
	return Applier{Dir: dir, Unit: "unpack.service", Target: u.target, From: "0.1.0", To: "0.2.0",
		Restart: u.restart, MainPID: u.mainPID, RunningVersion: u.version,
		Timeout: 50 * time.Millisecond, Stable: time.Millisecond, Poll: time.Millisecond}
}

func TestApply(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("upgraded", func(t *testing.T) {
		t.Parallel()
		u := &fakeUnit{versions: map[string]string{"old": "0.1.0", "new": "0.2.0"}}
		a := newApplier(t, u)
		require.NoError(t, a.Run(ctx))
		b, _ := os.ReadFile(u.target)
		assert.Equal(t, "new", string(b))
		assert.Equal(t, 1, u.restarts)
		st, err := readStatus(a.Dir)
		require.NoError(t, err)
		assert.Equal(t, pb.UpgradeStatus_SUCCEEDED, st.State)
		assert.False(t, st.RolledBack)
		assert.NotNil(t, st.FinishedAt)
		assert.NoFileExists(t, filepath.Join(a.Dir, newBinary))
		assert.FileExists(t, filepath.Join(a.Dir, oldBinary), "the old binary is kept")
	})

	t.Run("doesn't start: rolled back", func(t *testing.T) {
		t.Parallel()
		u := &fakeUnit{versions: map[string]string{"old": "0.1.0"}}
		a := newApplier(t, u)
		err := a.Run(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "the new unpackd didn't come up: restart unpack.service")
		assert.Contains(t, err.Error(), "0.1.0 is running again")
		b, _ := os.ReadFile(u.target)
		assert.Equal(t, "old", string(b))
		assert.Equal(t, "0.1.0", u.running)
		st, err := readStatus(a.Dir)
		require.NoError(t, err)
		assert.Equal(t, pb.UpgradeStatus_FAILED, st.State)
		assert.True(t, st.RolledBack)
		assert.Contains(t, st.Error, "is running again")
	})

	t.Run("answers with another version: rolled back", func(t *testing.T) {
		t.Parallel()
		u := &fakeUnit{versions: map[string]string{"old": "0.1.0", "new": "0.1.5"}}
		a := newApplier(t, u)
		err := a.Run(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "it answers with version 0.1.5")
		b, _ := os.ReadFile(u.target)
		assert.Equal(t, "old", string(b))
	})

	t.Run("restarts after answering: rolled back", func(t *testing.T) {
		t.Parallel()
		u := &fakeUnit{versions: map[string]string{"old": "0.1.0", "new": "0.2.0"}, crashAfter: "0.2.0"}
		a := newApplier(t, u)
		err := a.Run(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "it restarted after answering")
		b, _ := os.ReadFile(u.target)
		assert.Equal(t, "old", string(b))
	})

	t.Run("the old one doesn't come back either", func(t *testing.T) {
		t.Parallel()
		u := &fakeUnit{versions: map[string]string{}}
		a := newApplier(t, u)
		err := a.Run(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "0.1.0 didn't come back either")
		st, err := readStatus(a.Dir)
		require.NoError(t, err)
		assert.Equal(t, pb.UpgradeStatus_FAILED, st.State)
	})
}

// countingTransport answers every request with the release index, counting them.
type countingTransport struct{ n int }

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.n++
	rec := httptest.NewRecorder()
	_, _ = rec.WriteString(index)
	resp := rec.Result()
	resp.Request = r
	return resp, nil
}

func TestReleaseListCache(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sys := &fakeSystem{exe: "/usr/local/bin/unpackd", unit: "unpack.service"}

	// GitHub's list is reused for 10 minutes: its API limits unauthenticated calls.
	gh := &countingTransport{}
	s := NewServer(Source{HTTP: &http.Client{Transport: gh}}, t.TempDir(), "0.1.0", sys)
	for range 3 {
		resp, err := s.ListReleases(ctx, &emptypb.Empty{})
		require.NoError(t, err)
		assert.Len(t, resp.Releases, 2)
	}
	assert.Equal(t, 1, gh.n)
	s.now = func() time.Time { return time.Now().Add(11 * time.Minute) }
	_, err := s.ListReleases(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	assert.Equal(t, 2, gh.n)

	// Another release server is asked every time, so new releases there show at once.
	other := &countingTransport{}
	s = NewServer(Source{URL: "http://releases.example", HTTP: &http.Client{Transport: other}}, t.TempDir(), "0.1.0", sys)
	for range 3 {
		_, err := s.ListReleases(ctx, &emptypb.Empty{})
		require.NoError(t, err)
	}
	assert.Equal(t, 3, other.n)
}

// sysextRelease returns the files of a release with a system extension image of content, and its checksums.
func sysextRelease(version, content string) map[string][]byte {
	name := "unpack-" + version + "-amd64.raw"
	sum := sha256.Sum256([]byte(content))
	return map[string][]byte{
		"v" + version + "/" + name:          []byte(content),
		"v" + version + "/" + ChecksumsFile: []byte(hex.EncodeToString(sum[:]) + "  " + name + "\n"),
	}
}

func TestUpgradeDaemonSysext(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	files := sysextRelease("0.3.0", "hsqs new image")
	for k, v := range sysextRelease("0.2.0", "not an image") {
		files[k] = v
	}
	sys := &fakeSystem{osID: "flatcar", sysext: "/etc/extensions/unpack.raw", exe: "/usr/bin/unpackd"}
	s, dataDir := newTestServer(t, "0.1.0", sys, files)

	resp, err := s.ListReleases(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	assert.True(t, resp.CanUpgrade, "a Flatcar machine whose unpackd comes from the extension upgrades: %s", resp.Reason)

	st, err := s.UpgradeDaemon(ctx, &pb.UpgradeDaemonRequest{Version: "0.2.0"})
	require.NoError(t, err)
	assert.Equal(t, pb.UpgradeStatus_FAILED, st.State)
	assert.Contains(t, st.Error, "unpack-0.2.0-amd64.raw isn't a system extension image")
	assert.Nil(t, sys.applied)

	// The running binary is under /usr here, so the test copies a stand-in.
	sys.exe = filepath.Join(t.TempDir(), "unpackd")
	require.NoError(t, os.WriteFile(sys.exe, []byte("old unpackd"), 0o755))
	st, err = s.UpgradeDaemon(ctx, &pb.UpgradeDaemonRequest{})
	require.NoError(t, err)
	assert.Equal(t, pb.UpgradeStatus_RESTARTING, st.State, st.Error)
	dir := filepath.Join(dataDir, DirName)
	b, err := os.ReadFile(filepath.Join(dir, newSysext))
	require.NoError(t, err)
	assert.Equal(t, "hsqs new image", string(b))
	assert.NoFileExists(t, filepath.Join(dir, newBinary))
	assert.Equal(t, filepath.Join(dir, oldBinary), sys.applyBinary, "a copy of the running unpackd applies it")
	assert.Equal(t, []string{"upgrade", "apply", "--dir", dir, "--unit", "unpack.service", "--target", sys.exe,
		"--from", "0.1.0", "--to", "0.3.0", "--sysext", "/etc/extensions/unpack.raw", "--image",
		"unpack-0.3.0-amd64.raw"}, sys.applied)
}

func TestDownloadSysext(t *testing.T) {
	t.Parallel()
	files := sysextRelease("0.3.0", "hsqs image")
	files["v0.3.0/unpack-0.3.0-arm64.raw"] = []byte("hsqs tampered")
	sum := sha256.Sum256([]byte("hsqs image"))
	files["v0.3.0/"+ChecksumsFile] = append(files["v0.3.0/"+ChecksumsFile],
		[]byte(hex.EncodeToString(sum[:])+"  unpack-0.3.0-arm64.raw\n")...)
	srv := releaseServer(t, index, files)
	src := Source{URL: srv.URL}
	dir := t.TempDir()

	path := filepath.Join(dir, "unpack.raw")
	require.NoError(t, src.DownloadSysext(context.Background(), semver.MustParse("0.3.0"), "amd64", path))
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "hsqs image", string(b))

	err = src.DownloadSysext(context.Background(), semver.MustParse("0.3.0"), "arm64", filepath.Join(dir, "bad"))
	assert.ErrorContains(t, err, "unpack-0.3.0-arm64.raw doesn't match the release's checksum")
	assert.NoFileExists(t, filepath.Join(dir, "bad"))
}

// newSysextApplier sets up Flatcar's layout: the link in etc points at the old image in opt, next to an older one,
// and the downloaded image is in the upgrade directory. Restarting the unit runs the image the link points at.
func newSysextApplier(t *testing.T, u *fakeUnit, refreshes *int, refreshErr error) (Applier, string) {
	t.Helper()
	a := newApplier(t, u)
	opt := t.TempDir()
	for name, content := range map[string]string{"unpack-0.0.9-amd64.raw": "older", "unpack-0.1.0-amd64.raw": "old"} {
		require.NoError(t, os.WriteFile(filepath.Join(opt, name), []byte(content), 0o644))
	}
	require.NoError(t, os.WriteFile(filepath.Join(a.Dir, newSysext), []byte("new"), 0o644))
	link := filepath.Join(t.TempDir(), "unpack.raw")
	require.NoError(t, os.Symlink(filepath.Join(opt, "unpack-0.1.0-amd64.raw"), link))
	u.target = link
	a.Target = "/usr/bin/unpackd"
	a.Sysext, a.Image = link, "unpack-0.2.0-amd64.raw"
	a.Refresh = func(context.Context) error {
		*refreshes++
		return refreshErr
	}
	return a, opt
}

func TestApplySysext(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("upgraded", func(t *testing.T) {
		t.Parallel()
		u := &fakeUnit{versions: map[string]string{"old": "0.1.0", "new": "0.2.0"}}
		var refreshes int
		a, opt := newSysextApplier(t, u, &refreshes, nil)
		require.NoError(t, a.Run(ctx))
		target, err := os.Readlink(a.Sysext)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(opt, "unpack-0.2.0-amd64.raw"), target)
		assert.Equal(t, 1, refreshes)
		assert.Equal(t, "0.2.0", u.running)
		assert.FileExists(t, filepath.Join(opt, "unpack-0.1.0-amd64.raw"), "the old image is kept")
		assert.NoFileExists(t, filepath.Join(opt, "unpack-0.0.9-amd64.raw"), "older images are removed")
		assert.NoFileExists(t, filepath.Join(a.Dir, newSysext))
		st, err := readStatus(a.Dir)
		require.NoError(t, err)
		assert.Equal(t, pb.UpgradeStatus_SUCCEEDED, st.State)
	})

	t.Run("doesn't start: rolled back", func(t *testing.T) {
		t.Parallel()
		u := &fakeUnit{versions: map[string]string{"old": "0.1.0"}}
		var refreshes int
		a, opt := newSysextApplier(t, u, &refreshes, nil)
		err := a.Run(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "0.1.0 is running again")
		target, err := os.Readlink(a.Sysext)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(opt, "unpack-0.1.0-amd64.raw"), target)
		assert.Equal(t, 2, refreshes, "merged again with the old image")
		assert.Equal(t, "0.1.0", u.running)
		st, err := readStatus(a.Dir)
		require.NoError(t, err)
		assert.True(t, st.RolledBack)
	})

	t.Run("refresh fails: the link goes back", func(t *testing.T) {
		t.Parallel()
		u := &fakeUnit{versions: map[string]string{"old": "0.1.0", "new": "0.2.0"}}
		var refreshes int
		a, opt := newSysextApplier(t, u, &refreshes, errors.New("systemd-sysext refresh: exit status 1"))
		err := a.Run(ctx)
		require.ErrorContains(t, err, "systemd-sysext refresh")
		target, err := os.Readlink(a.Sysext)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(opt, "unpack-0.1.0-amd64.raw"), target)
		assert.Equal(t, 0, u.restarts, "unpackd isn't restarted")
		st, err := readStatus(a.Dir)
		require.NoError(t, err)
		assert.Equal(t, pb.UpgradeStatus_FAILED, st.State)
	})
}
