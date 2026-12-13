package snapshot

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/svnix-solutions/unpack/api/pb"
	"google.golang.org/grpc/status"
)

// scheduleTick is how often the scheduler looks for due schedules. Cron has minute resolution.
const scheduleTick = 10 * time.Second

// RunSchedules runs this machine's snapshot schedules until ctx is done. It checks the schedules in the cluster store
// every few seconds, so changes need no restart, and it waits for running snapshots before it returns. A machine that
// isn't in a cluster yet has no schedules.
func (s *Server) RunSchedules(ctx context.Context) error {
	if s.runs == nil {
		return fmt.Errorf("no snapshot runs database")
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	t := time.NewTicker(scheduleTick)
	defer t.Stop()
	for {
		if id := s.machineID(); id != "" {
			s.checkSchedules(ctx, id, func(f func()) {
				wg.Add(1)
				go func() {
					defer wg.Done()
					f()
				}()
			})
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// checkSchedules starts this machine's due runs with goAsync, and forgets the state of deleted schedules.
func (s *Server) checkSchedules(ctx context.Context, machineID string, goAsync func(func())) {
	schedules, err := s.settings.schedules(ctx)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("Can't read snapshot schedules.", "err", err)
		}
		return
	}
	ids := make([]string, 0, len(schedules))
	for _, sc := range schedules {
		ids = append(ids, sc.ID)
		if sc.MachineID != machineID {
			continue
		}
		if err := s.checkSchedule(ctx, sc, goAsync); err != nil && ctx.Err() == nil {
			slog.Warn("Snapshot schedule.", "schedule", sc.ID, "volume", sc.Volume, "err", err)
		}
	}
	if err := s.runs.forgetExcept(ctx, ids); err != nil && ctx.Err() == nil {
		slog.Warn("Can't forget deleted snapshot schedules.", "err", err)
	}
}

func (s *Server) checkSchedule(ctx context.Context, sc Schedule, goAsync func(func())) error {
	cs, err := parseCron(sc.Cron, sc.TimeZone)
	if err != nil {
		return err
	}
	last, err := s.runs.lastDue(ctx, sc.ID)
	if err != nil {
		return err
	}
	since := last
	if sc.Updated.After(since) {
		since = sc.Updated
	}
	now := s.now().UTC()
	due, ok, catchUp := dueRun(cs, since, now)
	if !ok {
		return nil
	}
	run := Run{
		ScheduleID: sc.ID, Volume: sc.Volume, Target: sc.Target, Consistency: sc.Consistency, Due: due,
		Started: now, CatchUp: catchUp, Status: runRunning,
	}
	unlock, lockErr := s.lock(sc.Volume)
	if lockErr != nil {
		run.Status, run.Error, run.Finished = runSkipped, status.Convert(lockErr).Message(), &now
		if _, err = s.runs.start(ctx, run, now); err != nil {
			return err
		}
		slog.Info("Skipped a scheduled snapshot.", "schedule", sc.ID, "volume", sc.Volume, "reason", run.Error)
		s.alertIfSkippedTwice(ctx, sc, run.Error)
		return nil
	}
	// Recording that it ran comes first, so a crash during the snapshot doesn't run it again on restart.
	if run.ID, err = s.runs.start(ctx, run, now); err != nil {
		unlock()
		return err
	}
	slog.Info("Running a scheduled snapshot.", "schedule", sc.ID, "volume", sc.Volume, "target", sc.Target,
		"due", due, "catch_up", catchUp)
	goAsync(func() {
		defer unlock()
		s.runScheduled(ctx, sc, run)
	})
	return nil
}

// runScheduled takes a scheduled snapshot and records how it went.
func (s *Server) runScheduled(ctx context.Context, sc Schedule, run Run) {
	var log strings.Builder
	addLog := func(line string) {
		log.WriteString(s.now().UTC().Format(time.TimeOnly) + " " + line + "\n")
	}
	if run.CatchUp {
		addLog(fmt.Sprintf("Catching up: due at %s, while this machine was down or unpackd was stopped",
			run.Due.Format(time.RFC3339)))
	}
	req := &pb.SnapshotRequest{
		Volume: sc.Volume, Target: sc.Target, Consistency: consistencyToProto(sc.Consistency),
		Before: hookToProto(sc.Before), After: hookToProto(sc.After),
	}
	var result *pb.SnapshotManifest
	err := s.snapshot(ctx, req, func(ev *pb.SnapshotEvent) error {
		switch e := ev.Event.(type) {
		case *pb.SnapshotEvent_Log:
			addLog(e.Log)
		case *pb.SnapshotEvent_Result:
			result = e.Result
		}
		return nil
	})
	finished := s.now().UTC()
	run.Finished = &finished
	switch {
	case err != nil:
		run.Status, run.Error = runFailed, status.Convert(err).Message()
		if ctx.Err() != nil {
			run.Status, run.Error = runInterrupted, "unpackd stopped during the run"
		}
		addLog("Failed: " + run.Error)
	default:
		run.Status = runSucceeded
	}
	if result != nil {
		run.Key, run.Size, run.VolumeBytes = result.Key, int64(result.Size), int64(result.VolumeBytes)
		if result.AfterHookError != "" && run.Error == "" {
			run.Error = "after command failed: " + result.AfterHookError
		}
	}
	run.Log = log.String()
	// Record the result even when unpackd is stopping.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := s.runs.finish(rctx, run); err != nil {
		slog.Error("Can't record a scheduled snapshot.", "schedule", sc.ID, "err", err)
	}
	slog.Info("Scheduled snapshot finished.", "schedule", sc.ID, "volume", sc.Volume, "status", run.Status,
		"error", run.Error)
	if run.Status == runFailed && s.alerts != nil {
		s.alerts.SnapshotFailed(rctx, sc.Volume, s.machineName(), fmt.Sprintf(
			"Scheduled snapshot of volume %s on %s to %s failed: %s", sc.Volume, s.machineName(), sc.Target, run.Error))
	}
}

// alertIfSkippedTwice raises an alert when a schedule's last two runs were both skipped: a volume busy every time
// its schedule comes round won't get snapshots.
func (s *Server) alertIfSkippedTwice(ctx context.Context, sc Schedule, reason string) {
	if s.alerts == nil {
		return
	}
	// Only the second skip in a row alerts, not every one after it.
	runs, err := s.runs.list(ctx, "", sc.ID, 3, false)
	if err != nil || len(runs) < 2 || runs[0].Status != runSkipped || runs[1].Status != runSkipped ||
		(len(runs) == 3 && runs[2].Status == runSkipped) {
		return
	}
	s.alerts.SnapshotFailed(ctx, sc.Volume, s.machineName(), fmt.Sprintf(
		"Scheduled snapshot of volume %s on %s was skipped twice in a row: %s", sc.Volume, s.machineName(), reason))
}
