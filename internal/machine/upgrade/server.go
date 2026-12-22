package upgrade

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Masterminds/semver"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/flatcar"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// DirName is the directory in the data directory where upgrades keep the new and the old binary and the status.
	DirName = "upgrade"
	// newBinary is the downloaded unpackd, before it replaces the running one.
	newBinary = "unpackd.new"
	// oldBinary is a copy of the running unpackd. It runs the upgrade outside the daemon, and goes back in place if
	// the new one doesn't come up.
	oldBinary = "unpackd.old"
	// newSysext is the downloaded system extension image on Flatcar, before it's put next to the running one.
	newSysext = "unpack.raw.new"
	// SysextLink is where Flatcar's systemd-sysext finds unpackd's image: a link to it in /opt/extensions/unpack.
	SysextLink = "/etc/extensions/unpack.raw"

	// staleAfter is when an upgrade that's still restarting is reported as failed: the transient unit ended without
	// recording how, for example because the machine restarted.
	staleAfter = 10 * time.Minute
)

// System is what the server needs from the machine. Tests replace it.
type System interface {
	// Executable returns the path of the running unpackd, with symlinks resolved.
	Executable() (string, error)
	// Unit returns the systemd unit running unpackd, e.g. unpack.service.
	Unit() (string, error)
	// OSID returns the ID from /etc/os-release, e.g. ubuntu or flatcar.
	OSID() string
	// Sysext returns the system extension link unpackd's image is merged from, or "" if unpackd doesn't come from
	// one.
	Sysext() string
	// BinaryVersion runs an unpackd binary to ask its version.
	BinaryVersion(ctx context.Context, path string) (string, error)
	// StartApply starts 'unpackd upgrade apply' with args in a transient systemd unit, without waiting for it.
	StartApply(ctx context.Context, binary string, args []string) error
}

// Server implements the Upgrade API.
type Server struct {
	pb.UnimplementedUpgradeServer

	source  Source
	dir     string
	version string
	arch    string
	sys     System

	// mu makes upgrades one at a time.
	mu sync.Mutex
	// now is time.Now, replaced in tests.
	now func() time.Time

	// cacheMu guards the releases listed last, kept for cacheFor: GitHub limits unauthenticated API calls. Other
	// release servers aren't cached, so new releases there show at once.
	cacheFor time.Duration
	cacheMu  sync.Mutex
	cached   []Release
	cachedAt time.Time
}

// listCacheFor is how long a successful list of GitHub's releases is reused.
const listCacheFor = 10 * time.Minute

// releases lists the releases, reusing a list from the last listCacheFor.
func (s *Server) releases(ctx context.Context) ([]Release, error) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	if s.cached != nil && s.now().Sub(s.cachedAt) < s.cacheFor {
		return s.cached, nil
	}
	releases, err := s.source.List(ctx)
	if err != nil {
		return nil, err
	}
	if releases == nil {
		releases = []Release{}
	}
	s.cached, s.cachedAt = releases, s.now()
	return releases, nil
}

// NewServer returns the Upgrade API of a machine whose data directory is dataDir, running unpackd version.
func NewServer(source Source, dataDir, version string, sys System) *Server {
	if sys == nil {
		sys = OSSystem{}
	}
	var cacheFor time.Duration
	if source.url() == DefaultReleaseURL {
		cacheFor = listCacheFor
	}
	return &Server{
		cacheFor: cacheFor,
		source:   source,
		dir:      filepath.Join(dataDir, DirName),
		version:  version,
		arch:     runtime.GOARCH,
		sys:      sys,
		now:      time.Now,
	}
}

// ListReleases returns this machine's version and the releases newer than it.
func (s *Server) ListReleases(ctx context.Context, _ *emptypb.Empty) (*pb.ListReleasesResponse, error) {
	resp := &pb.ListReleasesResponse{Version: s.version}
	if reason := s.cannotUpgrade(); reason != "" {
		resp.Reason = reason
	} else {
		resp.CanUpgrade = true
	}

	current, err := semver.NewVersion(s.version)
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "unpackd's version %q isn't a release version", s.version)
	}
	releases, err := s.releases(ctx)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	for _, r := range Newer(releases, current) {
		pr := &pb.Release{Version: r.Version.String(), Url: r.URL}
		if !r.PublishedAt.IsZero() {
			pr.PublishedAt = timestamppb.New(r.PublishedAt)
		}
		resp.Releases = append(resp.Releases, pr)
	}
	return resp, nil
}

// UpgradeDaemon downloads and checks a release, then starts the transient unit that replaces unpackd with it.
func (s *Server) UpgradeDaemon(ctx context.Context, req *pb.UpgradeDaemonRequest) (*pb.UpgradeStatus, error) {
	if reason := s.cannotUpgrade(); reason != "" {
		return nil, status.Error(codes.FailedPrecondition, reason)
	}
	if !s.mu.TryLock() {
		return nil, status.Error(codes.FailedPrecondition, "an upgrade is already going on this machine")
	}
	defer s.mu.Unlock()

	if st, err := s.status(); err == nil && going(st) {
		return nil, status.Errorf(codes.FailedPrecondition, "an upgrade to %s is already going on this machine",
			st.ToVersion)
	}

	current, err := semver.NewVersion(s.version)
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "unpackd's version %q isn't a release version", s.version)
	}
	target, err := s.target(ctx, current, req.Version)
	if err != nil {
		return nil, err
	}

	st := &pb.UpgradeStatus{
		State:       pb.UpgradeStatus_DOWNLOADING,
		FromVersion: s.version,
		ToVersion:   target.String(),
		StartedAt:   timestamppb.New(s.now()),
	}
	if err = os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, status.Errorf(codes.Internal, "create %s: %v", s.dir, err)
	}
	if err = writeStatus(s.dir, st); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	slog.Info("Upgrading unpackd.", "from", s.version, "to", target.String())

	fail := func(err error) (*pb.UpgradeStatus, error) {
		st.State = pb.UpgradeStatus_FAILED
		st.Error = err.Error()
		st.FinishedAt = timestamppb.New(s.now())
		if werr := writeStatus(s.dir, st); werr != nil {
			slog.Error("Can't record the failed upgrade.", "err", werr)
		}
		slog.Error("Upgrade failed.", "to", target.String(), "err", err)
		return st, nil
	}

	// Downloading can take a while: it isn't tied to the caller, who can follow the status.
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
	defer cancel()
	sysext := s.sys.Sysext()
	var extra []string
	if sysext != "" {
		// The image can't be run before it's merged: the apply step checks the version it answers with instead.
		image := flatcar.SysextName(target.String(), s.arch)
		if err = s.source.DownloadSysext(dctx, target, s.arch, filepath.Join(s.dir, newSysext)); err != nil {
			return fail(err)
		}
		extra = []string{"--sysext", sysext, "--image", image}
	} else {
		newPath := filepath.Join(s.dir, newBinary)
		if err = s.source.Download(dctx, target, s.arch, newPath); err != nil {
			return fail(err)
		}
		got, err := s.sys.BinaryVersion(dctx, newPath)
		if err != nil {
			return fail(fmt.Errorf("the downloaded unpackd doesn't run here: %w", err))
		}
		if gv, err := semver.NewVersion(got); err != nil || !gv.Equal(target) {
			return fail(fmt.Errorf("the downloaded unpackd says it's version %q, not %s", got, target))
		}
	}

	exe, err := s.sys.Executable()
	if err != nil {
		return fail(fmt.Errorf("find the running unpackd: %w", err))
	}
	unit, err := s.sys.Unit()
	if err != nil {
		return fail(err)
	}
	oldPath := filepath.Join(s.dir, oldBinary)
	if err = copyFile(exe, oldPath, 0o755); err != nil {
		return fail(fmt.Errorf("keep the running unpackd: %w", err))
	}

	st.State = pb.UpgradeStatus_RESTARTING
	if err = writeStatus(s.dir, st); err != nil {
		return fail(err)
	}
	args := append([]string{"upgrade", "apply", "--dir", s.dir, "--unit", unit, "--target", exe,
		"--from", s.version, "--to", target.String()}, extra...)
	if err = s.sys.StartApply(dctx, oldPath, args); err != nil {
		return fail(fmt.Errorf("start the upgrade outside unpackd: %w", err))
	}
	return st, nil
}

// target is the version to upgrade to: the requested one, or the newest release. It must be newer than current.
func (s *Server) target(ctx context.Context, current *semver.Version, requested string) (*semver.Version, error) {
	if requested == "" {
		releases, err := s.releases(ctx)
		if err != nil {
			return nil, status.Error(codes.Unavailable, err.Error())
		}
		newer := Newer(releases, current)
		if len(newer) == 0 {
			return nil, status.Errorf(codes.FailedPrecondition, "unpackd %s is already the newest release", current)
		}
		return newer[0].Version, nil
	}

	v, err := semver.NewVersion(requested)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%q isn't a version", requested)
	}
	switch {
	case v.Equal(current):
		return nil, status.Errorf(codes.FailedPrecondition, "unpackd %s is already running", current)
	case v.LessThan(current):
		return nil, status.Errorf(codes.FailedPrecondition,
			"unpackd %s is running: upgrades only go to newer versions, not back to %s", current, v)
	}
	return v, nil
}

// GetUpgradeStatus returns the last upgrade on this machine.
func (s *Server) GetUpgradeStatus(context.Context, *emptypb.Empty) (*pb.UpgradeStatus, error) {
	st, err := s.status()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return st, nil
}

// status reads the last upgrade's status. An upgrade still restarting long after it started is reported as failed.
func (s *Server) status() (*pb.UpgradeStatus, error) {
	st, err := readStatus(s.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &pb.UpgradeStatus{State: pb.UpgradeStatus_IDLE}, nil
		}
		return nil, err
	}
	if going(st) && st.StartedAt != nil && s.now().Sub(st.StartedAt.AsTime()) > staleAfter {
		st.State = pb.UpgradeStatus_FAILED
		st.Error = "the upgrade didn't finish: it may have been interrupted, for example by the machine restarting"
	}
	return st, nil
}

func going(st *pb.UpgradeStatus) bool {
	return st.State == pb.UpgradeStatus_DOWNLOADING || st.State == pb.UpgradeStatus_RESTARTING
}

// cannotUpgrade says why this machine can't upgrade its unpackd, or returns "" if it can.
func (s *Server) cannotUpgrade() string {
	exe, err := s.sys.Executable()
	if err != nil {
		return "can't find the running unpackd: " + err.Error()
	}
	switch {
	case s.sys.Sysext() != "":
		// Flatcar: the image the link points at is replaced, not the binary.
	case s.sys.OSID() == "flatcar":
		return "unpackd on Flatcar must come from the unpack system extension, linked at " + SysextLink +
			", to upgrade itself: this one doesn't"
	case strings.HasPrefix(exe, "/usr/") && !strings.HasPrefix(exe, "/usr/local/"):
		return fmt.Sprintf("unpackd is at %s, which belongs to the system: upgrade it the way it was installed", exe)
	}
	if _, err = s.sys.Unit(); err != nil {
		return err.Error()
	}
	return ""
}

// OSSystem is the System of a Linux machine with systemd.
type OSSystem struct{}

func (OSSystem) Executable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(exe)
}

// Unit reads the systemd unit of this process from its cgroup.
func (OSSystem) Unit() (string, error) {
	if _, err := exec.LookPath("systemd-run"); err != nil {
		return "", errors.New("systemd-run isn't installed, so unpackd can't restart itself")
	}
	f, err := os.Open("/proc/self/cgroup")
	if err != nil {
		return "", fmt.Errorf("unpackd isn't running as a systemd service: %w", err)
	}
	defer f.Close()
	return unitFromCgroup(bufio.NewScanner(f))
}

func unitFromCgroup(sc *bufio.Scanner) (string, error) {
	for sc.Scan() {
		// cgroup v2: "0::/system.slice/unpack.service"; v1 has a line per controller, name=systemd among them.
		parts := strings.SplitN(sc.Text(), ":", 3)
		if len(parts) != 3 || (parts[0] != "0" && parts[1] != "name=systemd") {
			continue
		}
		for _, el := range strings.Split(parts[2], "/") {
			if strings.HasSuffix(el, ".service") {
				return el, nil
			}
		}
	}
	return "", errors.New("unpackd isn't running as a systemd service, so it can't restart itself")
}

// Sysext returns SysextLink on Flatcar when it links to unpackd's image in /opt/extensions/unpack and unpackd runs
// from the merged image.
func (o OSSystem) Sysext() string {
	if o.OSID() != "flatcar" {
		return ""
	}
	exe, err := o.Executable()
	if err != nil || exe != "/usr/bin/unpackd" {
		return ""
	}
	target, err := os.Readlink(SysextLink)
	if err != nil || filepath.Dir(target) != "/opt/extensions/unpack" {
		return ""
	}
	return SysextLink
}

func (OSSystem) OSID() string {
	b, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "ID="); ok {
			if uq, err := strconv.Unquote(v); err == nil {
				return uq
			}
			return v
		}
	}
	return ""
}

func (OSSystem) BinaryVersion(ctx context.Context, path string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "version", "-o", "{{.Version}}").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// StartApply runs the binary in a transient unit, outside unpackd's unit and its sandbox, so restarting unpackd
// doesn't stop it and it can replace the binary.
func (OSSystem) StartApply(ctx context.Context, binary string, args []string) error {
	unit := fmt.Sprintf("unpack-upgrade-%d", time.Now().Unix())
	cmdArgs := append([]string{"--unit", unit, "--collect", "--quiet", "--description", "Upgrade unpackd",
		binary}, args...)
	out, err := exec.CommandContext(ctx, "systemd-run", cmdArgs...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemd-run: %w: %s", err, strings.Join(strings.Fields(string(out)), " "))
	}
	slog.Info("Started the upgrade in a transient unit.", "unit", unit)
	return nil
}
