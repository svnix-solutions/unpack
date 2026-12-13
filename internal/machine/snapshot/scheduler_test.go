package snapshot

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/api/pb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// check runs one pass of the scheduler and waits for the runs it started.
func (e *env) check(t *testing.T) {
	t.Helper()
	var fns []func()
	e.srv.checkSchedules(context.Background(), "m1-id", func(f func()) { fns = append(fns, f) })
	for _, f := range fns {
		f()
	}
}

func (e *env) listRuns(t *testing.T, req *pb.ListSnapshotRunsRequest) []*pb.SnapshotRun {
	t.Helper()
	resp, err := e.client.ListRuns(context.Background(), req)
	require.NoError(t, err)
	return resp.Runs
}

func TestSchedulesRunCatchUpAndSkip(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.docker.addVolume(t, "pgdata", map[string]string{"a.txt": "hello"})
	e.clock.set(time.Date(2026, 12, 13, 10, 0, 30, 0, time.UTC))

	sc, err := e.client.PutSchedule(ctx, &pb.SnapshotSchedule{
		Volume: "pgdata", MachineId: "m1-id", Target: "s3", Cron: "0 * * * *", TimeZone: "Europe/Berlin",
		Consistency: pb.SnapshotConsistency_LIVE,
	})
	require.NoError(t, err)
	assert.Len(t, sc.Id, 12)
	require.Len(t, sc.NextRuns, 5)
	assert.Equal(t, time.Date(2026, 12, 13, 11, 0, 0, 0, time.UTC), sc.NextRuns[0].AsTime())

	// Another machine's schedule never runs here.
	_, err = e.client.PutSchedule(ctx, &pb.SnapshotSchedule{
		Volume: "pgdata", MachineId: "m2-id", Target: "s3", Cron: "* * * * *", Consistency: pb.SnapshotConsistency_STOP,
	})
	require.NoError(t, err)

	e.check(t)
	assert.Empty(t, e.listRuns(t, &pb.ListSnapshotRunsRequest{}), "not due until 11:00")

	e.clock.set(time.Date(2026, 12, 13, 11, 0, 5, 0, time.UTC))
	e.check(t)
	runs := e.listRuns(t, &pb.ListSnapshotRunsRequest{Logs: true})
	require.Len(t, runs, 1)
	r := runs[0]
	assert.Equal(t, pb.SnapshotRunStatus_SUCCEEDED, r.Status, r.Error)
	assert.False(t, r.CatchUp)
	assert.Equal(t, sc.Id, r.ScheduleId)
	assert.Contains(t, r.Key, "node1/pgdata/20261213T110005Z")
	assert.NotZero(t, r.Size)
	assert.Contains(t, r.Log, "Done:")
	_, ok := e.bucket.objects[r.Key]
	assert.True(t, ok, "the snapshot is on the target")

	e.check(t)
	assert.Len(t, e.listRuns(t, &pb.ListSnapshotRunsRequest{}), 1, "the same time doesn't run twice")

	// Down from 11:30 to 14:20: one catch-up run, not three.
	e.clock.set(time.Date(2026, 12, 13, 14, 20, 0, 0, time.UTC))
	e.check(t)
	e.check(t)
	runs = e.listRuns(t, &pb.ListSnapshotRunsRequest{Logs: true})
	require.Len(t, runs, 2)
	assert.Equal(t, pb.SnapshotRunStatus_SUCCEEDED, runs[0].Status)
	assert.True(t, runs[0].CatchUp)
	assert.Equal(t, time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC), runs[0].Due.AsTime())
	assert.Contains(t, runs[0].Log, "Catching up")

	// A run due while the volume is busy is skipped and recorded.
	unlock, err := e.srv.lock("pgdata")
	require.NoError(t, err)
	e.clock.set(time.Date(2026, 12, 13, 15, 0, 1, 0, time.UTC))
	e.check(t)
	unlock()
	runs = e.listRuns(t, &pb.ListSnapshotRunsRequest{Volume: "pgdata", Limit: 1})
	require.Len(t, runs, 1)
	assert.Equal(t, pb.SnapshotRunStatus_SKIPPED, runs[0].Status)
	assert.Contains(t, runs[0].Error, "already running")
	e.check(t)
	assert.Len(t, e.listRuns(t, &pb.ListSnapshotRunsRequest{}), 3, "a skipped time isn't retried")

	// A target a schedule uses can't be removed.
	_, err = e.client.DeleteTarget(ctx, &pb.DeleteSnapshotTargetRequest{Name: "s3"})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.ErrorContains(t, err, "schedules of pgdata")
}

func TestChangingAScheduleDoesntRunItAtOnce(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.docker.addVolume(t, "data", map[string]string{"a": "1"})
	e.clock.set(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))
	sc, err := e.client.PutSchedule(ctx, &pb.SnapshotSchedule{
		Volume: "data", MachineId: "m1-id", Target: "s3", Cron: "0 3 * * *", Consistency: pb.SnapshotConsistency_STOP,
	})
	require.NoError(t, err)

	// At 10:30 it's changed to 04:00: 04:00 today is past, but before the change, so it isn't due.
	e.clock.set(time.Date(2026, 12, 13, 10, 30, 0, 0, time.UTC))
	sc.Cron = "0 4 * * *"
	sc, err = e.client.PutSchedule(ctx, sc)
	require.NoError(t, err)
	e.check(t)
	assert.Empty(t, e.listRuns(t, &pb.ListSnapshotRunsRequest{}))
	assert.Equal(t, time.Date(2026, 12, 14, 4, 0, 0, 0, time.UTC), sc.NextRuns[0].AsTime())

	list, err := e.client.ListSchedules(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	require.Len(t, list.Schedules, 1)
	assert.Equal(t, "0 4 * * *", list.Schedules[0].Cron)

	// It runs at 04:00 tomorrow, then its state goes once it's deleted.
	e.clock.set(time.Date(2026, 12, 14, 4, 0, 2, 0, time.UTC))
	e.check(t)
	assert.Len(t, e.listRuns(t, &pb.ListSnapshotRunsRequest{}), 1)
	last, err := e.runs.lastDue(ctx, sc.Id)
	require.NoError(t, err)
	assert.False(t, last.IsZero())

	_, err = e.client.DeleteSchedule(ctx, &pb.DeleteSnapshotScheduleRequest{Id: sc.Id})
	require.NoError(t, err)
	_, err = e.client.DeleteSchedule(ctx, &pb.DeleteSnapshotScheduleRequest{Id: sc.Id})
	assert.Equal(t, codes.NotFound, status.Code(err))
	e.check(t)
	last, err = e.runs.lastDue(ctx, sc.Id)
	require.NoError(t, err)
	assert.True(t, last.IsZero(), "a deleted schedule's state is forgotten")
	assert.Len(t, e.listRuns(t, &pb.ListSnapshotRunsRequest{}), 1, "its runs stay")
}

func TestScheduleValidation(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	ok := &pb.SnapshotSchedule{
		Volume: "data", MachineId: "m1-id", Target: "s3", Cron: "@daily", Consistency: pb.SnapshotConsistency_LIVE,
	}
	for name, change := range map[string]func(*pb.SnapshotSchedule){
		"bad cron":       func(s *pb.SnapshotSchedule) { s.Cron = "every day" },
		"bad zone":       func(s *pb.SnapshotSchedule) { s.TimeZone = "Nowhere/City" },
		"no target":      func(s *pb.SnapshotSchedule) { s.Target = "missing" },
		"no volume":      func(s *pb.SnapshotSchedule) { s.Volume = "" },
		"no machine":     func(s *pb.SnapshotSchedule) { s.MachineId = "" },
		"no consistency": func(s *pb.SnapshotSchedule) { s.Consistency = pb.SnapshotConsistency_SNAPSHOT_CONSISTENCY_UNSPECIFIED },
		"hook without container": func(s *pb.SnapshotSchedule) {
			s.Before = &pb.SnapshotHook{Command: []string{"sh", "-c", "true"}}
		},
		"unknown ID": func(s *pb.SnapshotSchedule) { s.Id = "0123456789ab" },
	} {
		s := &pb.SnapshotSchedule{}
		*s = pb.SnapshotSchedule{Volume: ok.Volume, MachineId: ok.MachineId, Target: ok.Target, Cron: ok.Cron,
			Consistency: ok.Consistency}
		change(s)
		_, err := e.client.PutSchedule(ctx, s)
		assert.Equal(t, codes.InvalidArgument, status.Code(err), name)
	}

	// With the machine list, a machine can be given by name, and must exist.
	e.srv.SetMachines(func(context.Context) (map[string]string, error) {
		return map[string]string{"m1-id": "node1"}, nil
	})
	byName := &pb.SnapshotSchedule{Volume: "data", MachineName: "node1", Target: "s3", Cron: "@daily",
		Consistency: pb.SnapshotConsistency_LIVE}
	sc, err := e.client.PutSchedule(ctx, byName)
	require.NoError(t, err)
	assert.Equal(t, "m1-id", sc.MachineId)
	assert.Equal(t, "node1", sc.MachineName)
	byName.MachineName = "node9"
	_, err = e.client.PutSchedule(ctx, byName)
	assert.Equal(t, codes.NotFound, status.Code(err))
}

func TestRunsSurviveARestart(t *testing.T) {
	path := t.TempDir() + "/" + RunsDBFileName
	db, err := OpenRunsDB(path)
	require.NoError(t, err)
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	_, err = db.start(ctx, Run{ScheduleID: "aaaaaaaaaaaa", Volume: "v", Target: "s3", Consistency: "stop", Due: now,
		Started: now, Status: runRunning}, now)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	db, err = OpenRunsDB(path)
	require.NoError(t, err)
	defer db.Close()
	runs, err := db.list(ctx, "", "", 10, false)
	require.NoError(t, err)
	require.Len(t, runs, 1)
	assert.Equal(t, runInterrupted, runs[0].Status, "a run going when unpackd stopped is interrupted")
	last, err := db.lastDue(ctx, "aaaaaaaaaaaa")
	require.NoError(t, err)
	assert.Equal(t, now, last, "and isn't run again")
}

func TestRunsAreTrimmed(t *testing.T) {
	db, err := OpenRunsDB(t.TempDir() + "/" + RunsDBFileName)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	now := time.Now().UTC()
	for i := range keepRuns + 5 {
		r := Run{ScheduleID: "aaaaaaaaaaaa", Volume: "v", Target: "s3", Consistency: "stop", Due: now, Started: now,
			Status: runRunning}
		r.ID, err = db.start(ctx, r, now)
		require.NoError(t, err)
		r.Status, r.Finished = runSucceeded, &now
		if i == 0 {
			r.Log = string(make([]byte, maxRunLog+100))
		}
		require.NoError(t, db.finish(ctx, r))
	}
	runs, err := db.list(ctx, "", "aaaaaaaaaaaa", 500, false)
	require.NoError(t, err)
	assert.Len(t, runs, keepRuns)
}

type fakeAlerts struct{ summaries []string }

func (f *fakeAlerts) SnapshotFailed(_ context.Context, _, _, summary string) {
	f.summaries = append(f.summaries, summary)
}

func TestFailedAndRepeatedlySkippedRunsAlert(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	alerts := &fakeAlerts{}
	e.srv.SetAlerts(alerts)
	e.docker.addVolume(t, "pgdata", map[string]string{"a.txt": "hello"})
	e.clock.set(time.Date(2026, 12, 13, 10, 0, 30, 0, time.UTC))
	_, err := e.client.PutSchedule(ctx, &pb.SnapshotSchedule{
		Volume: "pgdata", MachineId: "m1-id", Target: "s3", Cron: "0 * * * *", Consistency: pb.SnapshotConsistency_LIVE,
	})
	require.NoError(t, err)

	// Skipped three times in a row: one alert, at the second.
	unlock, err := e.srv.lock("pgdata")
	require.NoError(t, err)
	for h := 11; h <= 13; h++ {
		e.clock.set(time.Date(2026, 12, 13, h, 0, 1, 0, time.UTC))
		e.check(t)
		if h == 11 {
			assert.Empty(t, alerts.summaries, "one skip doesn't alert")
		}
	}
	unlock()
	require.Len(t, alerts.summaries, 1)
	assert.Contains(t, alerts.summaries[0], "Scheduled snapshot of volume pgdata on node1 was skipped twice in a row")

	// A run that fails alerts.
	e.bucket.putErr = errors.New("bucket is full")
	e.clock.set(time.Date(2026, 12, 13, 14, 0, 1, 0, time.UTC))
	e.check(t)
	require.Len(t, alerts.summaries, 2)
	assert.Contains(t, alerts.summaries[1], "Scheduled snapshot of volume pgdata on node1 to s3 failed:")
	assert.Contains(t, alerts.summaries[1], "bucket is full")
}
