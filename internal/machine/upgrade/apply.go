package upgrade

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/svnix-solutions/unpack/api/pb"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const statusFile = "status.json"

// Applier replaces unpackd with the downloaded binary and restarts it, outside the daemon. If the new unpackd
// doesn't come up with the new version, it puts the old binary back and restarts that.
//
// On Flatcar, unpackd comes from a system extension image: Sysext is the link systemd-sysext merges it from. The
// Applier then puts the new image next to the one the link points at, points the link at it, refreshes the system
// extensions and restarts unpackd. Rolling back points the link at the old image again. The old image is kept.
type Applier struct {
	// Dir holds the new and the old binary (or image) and the status, as UpgradeDaemon left them.
	Dir string
	// Unit is the systemd unit running unpackd.
	Unit string
	// Target is the path of the unpackd binary that the unit runs. Unused with Sysext.
	Target   string
	From, To string

	// Sysext is the system extension link of unpackd's image, such as /etc/extensions/unpack.raw, and Image the
	// file name the new image gets next to the current one.
	Sysext, Image string
	// Refresh merges the system extensions again, after their links change.
	Refresh func(ctx context.Context) error

	// Restart restarts the unit and returns once it's started, or failed to.
	Restart func(ctx context.Context, unit string) error
	// MainPID returns the unit's main process, to tell that it hasn't restarted since it answered.
	MainPID func(ctx context.Context, unit string) (string, error)
	// RunningVersion asks the running unpackd its version.
	RunningVersion func(ctx context.Context) (string, error)

	// Timeout is how long the new unpackd has to answer with its version. Stable is how long it must then keep
	// running.
	Timeout, Stable time.Duration
	// Poll is how often to ask. Zero means every 2 s.
	Poll time.Duration
}

// Run replaces the binary and restarts unpackd, rolling back if the new one doesn't come up. It records the outcome
// in the status file and returns the reason the upgrade failed.
func (a Applier) Run(ctx context.Context) error {
	st, err := readStatus(a.Dir)
	if err != nil {
		st = &pb.UpgradeStatus{FromVersion: a.From, ToVersion: a.To, StartedAt: timestamppb.Now()}
	}
	st.State = pb.UpgradeStatus_RESTARTING
	finish := func(err error, rolledBack bool) error {
		st.FinishedAt = timestamppb.Now()
		st.RolledBack = rolledBack
		if err == nil {
			st.State = pb.UpgradeStatus_SUCCEEDED
			st.Error = ""
		} else {
			st.State = pb.UpgradeStatus_FAILED
			st.Error = err.Error()
		}
		if werr := writeStatus(a.Dir, st); werr != nil {
			slog.Error("Can't record the upgrade's outcome.", "err", werr)
		}
		return err
	}

	install, restore, done := a.binarySteps()
	if a.Sysext != "" {
		install, restore, done, err = a.sysextSteps()
		if err != nil {
			return finish(err, false)
		}
	}
	if err = install(ctx); err != nil {
		return finish(err, false)
	}
	slog.Info("Replaced unpackd, restarting it.", "unit", a.Unit, "version", a.To)

	upErr := a.restartAndWait(ctx, a.To)
	if upErr == nil {
		done()
		slog.Info("Upgraded unpackd.", "from", a.From, "to", a.To)
		return finish(nil, false)
	}

	slog.Error("The new unpackd didn't come up, rolling back.", "err", upErr)
	if err = restore(ctx); err != nil {
		return finish(fmt.Errorf("the new unpackd didn't come up (%w), and putting %s back failed: %w", upErr, a.From,
			err), false)
	}
	if err = a.restartAndWait(ctx, a.From); err != nil {
		return finish(fmt.Errorf("the new unpackd didn't come up (%w), and %s didn't come back either: %w", upErr,
			a.From, err), true)
	}
	return finish(fmt.Errorf("the new unpackd didn't come up: %s. %s is running again",
		strings.TrimRight(upErr.Error(), "."), a.From), true)
}

// binarySteps replace the binary the unit runs with the downloaded one, and put the old one back.
func (a Applier) binarySteps() (install, restore func(context.Context) error, done func()) {
	newPath := filepath.Join(a.Dir, newBinary)
	install = func(context.Context) error {
		if err := copyFile(newPath, a.Target, 0o755); err != nil {
			return fmt.Errorf("replace %s: %w", a.Target, err)
		}
		return nil
	}
	restore = func(context.Context) error { return copyFile(filepath.Join(a.Dir, oldBinary), a.Target, 0o755) }
	return install, restore, func() { _ = os.Remove(newPath) }
}

// sysextSteps point the system extension link at the downloaded image, and back at the old one. Once the new one
// runs, images other than the new and the old one are removed.
func (a Applier) sysextSteps() (install, restore func(context.Context) error, done func(), err error) {
	if a.Refresh == nil || a.Image == "" || filepath.Base(a.Image) != a.Image {
		return nil, nil, nil, errors.New("upgrading a system extension needs the image's file name and a refresh")
	}
	oldImage, err := os.Readlink(a.Sysext)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read the system extension link %s: %w", a.Sysext, err)
	}
	if !filepath.IsAbs(oldImage) {
		oldImage = filepath.Join(filepath.Dir(a.Sysext), oldImage)
	}
	newImage := filepath.Join(filepath.Dir(oldImage), a.Image)
	if newImage == oldImage {
		return nil, nil, nil, fmt.Errorf("%s already points at %s", a.Sysext, newImage)
	}
	downloaded := filepath.Join(a.Dir, newSysext)
	install = func(ctx context.Context) error {
		if err := copyFile(downloaded, newImage, 0o644); err != nil {
			return fmt.Errorf("put the new image at %s: %w", newImage, err)
		}
		if err := relink(a.Sysext, newImage); err != nil {
			return err
		}
		if err := a.Refresh(ctx); err != nil {
			// The old image may no longer be merged: point back at it and merge it again before giving up.
			if rerr := relink(a.Sysext, oldImage); rerr == nil {
				_ = a.Refresh(ctx)
			}
			return err
		}
		return nil
	}
	restore = func(ctx context.Context) error {
		if err := relink(a.Sysext, oldImage); err != nil {
			return err
		}
		return a.Refresh(ctx)
	}
	done = func() {
		_ = os.Remove(downloaded)
		pruneImages(filepath.Dir(newImage), newImage, oldImage)
	}
	return install, restore, done, nil
}

// relink points the symlink at link to target, replacing it in one step.
func relink(link, target string) error {
	tmp := link + ".new"
	_ = os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return fmt.Errorf("point %s at %s: %w", link, target, err)
	}
	if err := os.Rename(tmp, link); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("point %s at %s: %w", link, target, err)
	}
	return nil
}

// pruneImages removes unpackd's images in dir other than keep.
func pruneImages(dir string, keep ...string) {
	matches, _ := filepath.Glob(filepath.Join(dir, "unpack-*.raw"))
	for _, m := range matches {
		if !slices.Contains(keep, m) {
			if err := os.Remove(m); err == nil {
				slog.Info("Removed an old unpackd image.", "path", m)
			}
		}
	}
}

// SystemdSysextRefresh merges the system extensions again.
func SystemdSysextRefresh(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "systemd-sysext", "refresh").CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemd-sysext refresh: %w: %s", err, strings.Join(strings.Fields(string(out)), " "))
	}
	return nil
}

// restartAndWait restarts the unit and waits for unpackd to answer with version, then to keep running.
func (a Applier) restartAndWait(ctx context.Context, version string) error {
	if err := a.Restart(ctx, a.Unit); err != nil {
		return err
	}
	poll := a.Poll
	if poll == 0 {
		poll = 2 * time.Second
	}
	deadline := time.Now().Add(a.Timeout)
	var last error
	for {
		got, err := a.RunningVersion(ctx)
		switch {
		case err != nil:
			last = err
		case got != version:
			last = fmt.Errorf("it answers with version %s", got)
		default:
			if err = a.stable(ctx, version); err == nil {
				return nil
			}
			last = err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no answer with version %s within %s: %w", version, a.Timeout, last)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

// stable checks that unpackd keeps running, without restarting, for a.Stable.
func (a Applier) stable(ctx context.Context, version string) error {
	pid, err := a.MainPID(ctx, a.Unit)
	if err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(a.Stable):
	}
	again, err := a.MainPID(ctx, a.Unit)
	if err != nil {
		return err
	}
	if again != pid || again == "0" {
		return errors.New("it restarted after answering")
	}
	if got, err := a.RunningVersion(ctx); err != nil || got != version {
		return fmt.Errorf("it stopped answering with version %s: %v", version, err)
	}
	return nil
}

// SystemctlRestart restarts a unit with systemctl.
func SystemctlRestart(ctx context.Context, unit string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "systemctl", "restart", unit).CombinedOutput()
	if err != nil {
		return fmt.Errorf("restart %s: %w: %s", unit, err, strings.Join(strings.Fields(string(out)), " "))
	}
	return nil
}

// SystemctlMainPID returns a unit's main process ID, "0" when it has none.
func SystemctlMainPID(ctx context.Context, unit string) (string, error) {
	out, err := exec.CommandContext(ctx, "systemctl", "show", "--property", "MainPID", "--value", unit).Output()
	if err != nil {
		return "", fmt.Errorf("read the main process of %s: %w", unit, err)
	}
	return strings.TrimSpace(string(out)), nil
}

func readStatus(dir string) (*pb.UpgradeStatus, error) {
	b, err := os.ReadFile(filepath.Join(dir, statusFile))
	if err != nil {
		return nil, err
	}
	var st pb.UpgradeStatus
	if err = (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(b, &st); err != nil {
		return nil, fmt.Errorf("read the upgrade status: %w", err)
	}
	return &st, nil
}

func writeStatus(dir string, st *pb.UpgradeStatus) error {
	b, err := protojson.Marshal(st)
	if err != nil {
		return err
	}
	if err = writeFile(filepath.Join(dir, statusFile), bytes.NewReader(b), 0o600); err != nil {
		return fmt.Errorf("record the upgrade status: %w", err)
	}
	return nil
}
