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
	"strings"
	"time"

	"github.com/svnix-solutions/unpack/api/pb"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const statusFile = "status.json"

// Applier replaces unpackd with the downloaded binary and restarts it, outside the daemon. If the new unpackd
// doesn't come up with the new version, it puts the old binary back and restarts that.
type Applier struct {
	// Dir holds the new and the old binary and the status, as UpgradeDaemon left them.
	Dir string
	// Unit is the systemd unit running unpackd.
	Unit string
	// Target is the path of the unpackd binary that the unit runs.
	Target   string
	From, To string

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

	newPath := filepath.Join(a.Dir, newBinary)
	oldPath := filepath.Join(a.Dir, oldBinary)
	if err = copyFile(newPath, a.Target, 0o755); err != nil {
		return finish(fmt.Errorf("replace %s: %w", a.Target, err), false)
	}
	slog.Info("Replaced unpackd, restarting it.", "path", a.Target, "unit", a.Unit, "version", a.To)

	upErr := a.restartAndWait(ctx, a.To)
	if upErr == nil {
		_ = os.Remove(newPath)
		slog.Info("Upgraded unpackd.", "from", a.From, "to", a.To)
		return finish(nil, false)
	}

	slog.Error("The new unpackd didn't come up, rolling back.", "err", upErr)
	if err = copyFile(oldPath, a.Target, 0o755); err != nil {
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
