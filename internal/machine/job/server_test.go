package job

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/machine/store"
	"github.com/svnix-solutions/unpack/pkg/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// memKeyspace is the cluster store, in memory.
type memKeyspace struct {
	mu sync.Mutex
	m  map[string][]byte
}

func (k *memKeyspace) Get(_ context.Context, key string) (store.Record, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	v, ok := k.m[key]
	if !ok {
		return store.Record{}, store.ErrKeyNotFound
	}
	return store.Record{Key: key, Value: v}, nil
}

func (k *memKeyspace) Put(_ context.Context, key string, value []byte) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.m[key] = value
	return nil
}

func (k *memKeyspace) Delete(_ context.Context, key string, _ store.KeyspaceDeleteOptions) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.m, key)
	return nil
}

func (k *memKeyspace) List(_ context.Context, prefix string, _ store.KeyspaceListOptions) ([]store.Record, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	var recs []store.Record
	for key, v := range k.m {
		if strings.HasPrefix(key, prefix) {
			recs = append(recs, store.Record{Key: key, Value: v})
		}
	}
	return recs, nil
}

// fakeContainer is a run's container: it exits with the code sent to exit.
type fakeContainer struct {
	spec    api.ServiceSpec
	exit    chan int
	logs    string
	stopped bool
}

// fakeRuntime runs containers that exit as behave says: at once with a code, or when stopped.
type fakeRuntime struct {
	mu         sync.Mutex
	n          int
	containers map[string]*fakeContainer
	removed    []string
	leftovers  []string
	createErr  error
	// behave returns a new container's output, and its exit code; block keeps it running until it's stopped.
	behave func(spec api.ServiceSpec) (logs string, code int, block bool)
}

func (f *fakeRuntime) Create(_ context.Context, jobID string, spec api.ServiceSpec) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createErr != nil {
		return "", f.createErr
	}
	if !api.ValidateServiceID(jobID) {
		return "", fmt.Errorf("bad job ID %q", jobID)
	}
	f.n++
	id := fmt.Sprintf("ctr%d", f.n)
	f.containers[id] = &fakeContainer{spec: spec, exit: make(chan int, 1)}
	return id, nil
}

func (f *fakeRuntime) Start(_ context.Context, id string) error {
	f.mu.Lock()
	c := f.containers[id]
	f.mu.Unlock()
	logs, code, block := f.behave(c.spec)
	f.mu.Lock()
	c.logs = logs
	f.mu.Unlock()
	if !block {
		c.exit <- code
	}
	return nil
}

func (f *fakeRuntime) Wait(ctx context.Context, id string) (int, error) {
	f.mu.Lock()
	c := f.containers[id]
	f.mu.Unlock()
	select {
	case code := <-c.exit:
		return code, nil
	case <-ctx.Done():
		return -1, ctx.Err()
	}
}

func (f *fakeRuntime) Logs(_ context.Context, id string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.containers[id].logs, nil
}

func (f *fakeRuntime) Stop(_ context.Context, id string, _ time.Duration) error {
	f.mu.Lock()
	c := f.containers[id]
	c.stopped = true
	f.mu.Unlock()
	select {
	case c.exit <- 137:
	default:
	}
	return nil
}

func (f *fakeRuntime) Remove(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, id)
	return nil
}

func (f *fakeRuntime) Leftovers(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.leftovers), nil
}

type fakeAlerts struct {
	mu   sync.Mutex
	sent []string
}

func (a *fakeAlerts) JobFailed(_ context.Context, job, _, summary string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sent = append(a.sent, job+": "+summary)
}

func (a *fakeAlerts) list() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.sent)
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

type env struct {
	srv    *Server
	rt     *fakeRuntime
	alerts *fakeAlerts
	clock  *clock
	dbPath string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), RunsDBFileName)
	runs, err := OpenRunsDB(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { runs.Close() })
	e := &env{
		rt: &fakeRuntime{containers: map[string]*fakeContainer{},
			behave: func(api.ServiceSpec) (string, int, bool) { return "hello\n", 0, false }},
		alerts: &fakeAlerts{}, clock: &clock{}, dbPath: dbPath,
	}
	e.srv = NewServer(&memKeyspace{m: map[string][]byte{}}, runs, e.rt, func() string { return "m1-id" },
		func() string { return "node1" })
	e.srv.now = e.clock.now
	e.srv.SetAlerts(e.alerts)
	return e
}

// check runs one scheduler pass and waits for the runs it started.
func (e *env) check(t *testing.T) {
	t.Helper()
	e.srv.check(context.Background(), "m1-id")
	e.srv.wg.Wait()
}

func jobSpec(name, cron string) api.ServiceSpec {
	return api.ServiceSpec{Name: name, Container: api.ContainerSpec{Image: "busybox", Command: []string{"true"}},
		Job: &api.JobSpec{Schedule: cron}}
}

func (e *env) put(t *testing.T, spec api.ServiceSpec, machineID string) *pb.Job {
	t.Helper()
	b, err := json.Marshal(spec)
	require.NoError(t, err)
	j, err := e.srv.PutJob(context.Background(), &pb.Job{Name: spec.Name, MachineId: machineID, Spec: b})
	require.NoError(t, err)
	return j
}

func (e *env) runs(t *testing.T, job string) []*pb.JobRun {
	t.Helper()
	resp, err := e.srv.ListRuns(context.Background(), &pb.ListJobRunsRequest{JobName: job, Logs: true})
	require.NoError(t, err)
	return resp.Runs
}

func at(h, m int) time.Time { return time.Date(2026, 12, 16, h, m, 0, 0, time.UTC) }

func TestJobRunsOnSchedule(t *testing.T) {
	e := newEnv(t)
	e.clock.set(at(10, 0).Add(30 * time.Second))
	j := e.put(t, jobSpec("report", "0 * * * *"), "m1-id")
	assert.Len(t, j.Id, 32)
	e.put(t, jobSpec("elsewhere", "* * * * *"), "m2-id")

	e.check(t)
	assert.Empty(t, e.runs(t, ""), "not due until 11:00, and another machine's job never runs here")

	e.clock.set(at(11, 0).Add(5 * time.Second))
	e.check(t)
	runs := e.runs(t, "report")
	require.Len(t, runs, 1)
	r := runs[0]
	assert.Equal(t, pb.JobRunStatus_JOB_RUN_SUCCEEDED, r.Status, r.Error)
	assert.EqualValues(t, 0, r.ExitCode)
	assert.Equal(t, "hello\n", r.Log)
	assert.Equal(t, at(11, 0), r.Due.AsTime())
	assert.Equal(t, "busybox", r.Image)
	assert.False(t, r.CatchUp || r.Manual)
	assert.Equal(t, []string{"ctr1"}, e.rt.removed, "the run's container is removed")
	assert.Equal(t, j.Id, r.JobId)

	e.check(t)
	assert.Len(t, e.runs(t, "report"), 1, "the same time doesn't run twice")

	// Down from 11:30 to 14:20: one catch-up run, not three.
	e.clock.set(at(14, 20))
	e.check(t)
	e.check(t)
	runs = e.runs(t, "report")
	require.Len(t, runs, 2)
	assert.True(t, runs[0].CatchUp)
	assert.Equal(t, at(12, 0), runs[0].Due.AsTime())
	assert.Empty(t, e.alerts.list())
}

func TestCatchUpCanBeTurnedOff(t *testing.T) {
	e := newEnv(t)
	e.clock.set(at(10, 0))
	spec := jobSpec("nightly", "0 * * * *")
	off := false
	spec.Job.CatchUp = &off
	e.put(t, spec, "m1-id")

	e.clock.set(at(13, 30))
	e.check(t)
	assert.Empty(t, e.runs(t, "nightly"), "the missed runs aren't caught up")
	e.clock.set(at(14, 0).Add(10 * time.Second))
	e.check(t)
	runs := e.runs(t, "nightly")
	require.Len(t, runs, 1, "the next one on time runs")
	assert.Equal(t, at(14, 0), runs[0].Due.AsTime())
}

func TestChangingAJobDoesntRunItAtOnce(t *testing.T) {
	e := newEnv(t)
	e.clock.set(at(10, 0))
	e.put(t, jobSpec("report", "0 * * * *"), "m1-id")
	e.clock.set(at(12, 30))
	// Changed at 12:30: 11:00 and 12:00 were before it existed in this form.
	e.put(t, jobSpec("report", "30 * * * *"), "m1-id")
	e.check(t)
	assert.Empty(t, e.runs(t, "report"))
}

func TestFailuresAndTimeoutsAlert(t *testing.T) {
	e := newEnv(t)
	e.clock.set(at(10, 0))
	e.rt.behave = func(api.ServiceSpec) (string, int, bool) { return "boom\n", 3, false }
	e.put(t, jobSpec("flaky", "* * * * *"), "m1-id")
	e.clock.set(at(10, 1))
	e.check(t)
	r := e.runs(t, "flaky")[0]
	assert.Equal(t, pb.JobRunStatus_JOB_RUN_FAILED, r.Status)
	assert.EqualValues(t, 3, r.ExitCode)
	assert.Equal(t, "exited with code 3", r.Error)
	assert.Equal(t, "boom\n", r.Log)
	require.Len(t, e.alerts.list(), 1)
	assert.Contains(t, e.alerts.list()[0], "Job flaky on node1 failed: exited with code 3")

	// A run that outlasts the job's timeout is stopped.
	spec := jobSpec("slow", "* * * * *")
	spec.Job.Timeout = time.Second
	e.rt.behave = func(s api.ServiceSpec) (string, int, bool) {
		if s.Name == "slow" {
			return "working\n", 0, true
		}
		return "boom\n", 3, false
	}
	e.put(t, spec, "m1-id")
	e.clock.set(at(10, 2))
	e.check(t)
	r = e.runs(t, "slow")[0]
	assert.Equal(t, pb.JobRunStatus_JOB_RUN_TIMED_OUT, r.Status)
	assert.Contains(t, r.Error, "still running after 1s")
	assert.EqualValues(t, 137, r.ExitCode)
	assert.Equal(t, "working\n", r.Log)
	assert.Contains(t, e.alerts.list()[len(e.alerts.list())-1], "slow on node1 timed out")

	// A container that can't be made fails the run.
	e.rt.createErr = errors.New("No such image: nope")
	e.clock.set(at(10, 3))
	e.check(t)
	r = e.runs(t, "flaky")[0]
	assert.Equal(t, pb.JobRunStatus_JOB_RUN_FAILED, r.Status)
	assert.Equal(t, "create container: No such image: nope", r.Error)
}

func TestOverlappingRunsAreSkipped(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.clock.set(at(10, 0))
	e.rt.behave = func(api.ServiceSpec) (string, int, bool) { return "", 0, true }
	e.put(t, jobSpec("long", "* * * * *"), "m1-id")

	e.clock.set(at(10, 1))
	e.srv.check(ctx, "m1-id") // starts a run that keeps going
	for _, m := range []int{2, 3} {
		e.clock.set(at(10, m))
		e.srv.check(ctx, "m1-id")
	}
	runs := e.runs(t, "long")
	require.Len(t, runs, 3)
	assert.Equal(t, pb.JobRunStatus_JOB_RUN_SKIPPED, runs[0].Status)
	assert.Equal(t, pb.JobRunStatus_JOB_RUN_SKIPPED, runs[1].Status)
	assert.Equal(t, pb.JobRunStatus_JOB_RUN_RUNNING, runs[2].Status)
	require.Len(t, e.alerts.list(), 1, "two skips in a row alert once")
	assert.Contains(t, e.alerts.list()[0], "skipped twice in a row")

	// A run can't start on request while one is going; stopping it works.
	_, err := e.srv.RunJob(ctx, &pb.RunJobRequest{JobName: "long"})
	assert.Equal(t, codes.AlreadyExists, status.Code(err))
	_, err = e.srv.StopRun(ctx, &pb.StopJobRunRequest{JobName: "long"})
	require.NoError(t, err)
	e.srv.wg.Wait()
	r := e.runs(t, "long")[2] // the oldest: the one that was going
	assert.Equal(t, pb.JobRunStatus_JOB_RUN_STOPPED, r.Status)
	assert.Equal(t, "stopped by request", r.Error)
	_, err = e.srv.StopRun(ctx, &pb.StopJobRunRequest{JobName: "long"})
	assert.Equal(t, codes.NotFound, status.Code(err))
}

func TestRunNow(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.clock.set(at(10, 0).Add(20 * time.Second))
	e.put(t, jobSpec("report", "0 * * * *"), "m1-id")
	e.put(t, jobSpec("elsewhere", "0 * * * *"), "m2-id")

	r, err := e.srv.RunJob(ctx, &pb.RunJobRequest{JobName: "report"})
	require.NoError(t, err)
	assert.True(t, r.Manual)
	assert.Equal(t, at(10, 0).Add(20*time.Second), r.Due.AsTime())
	e.srv.wg.Wait()
	assert.Equal(t, pb.JobRunStatus_JOB_RUN_SUCCEEDED, e.runs(t, "report")[0].Status)

	// The schedule goes on as before.
	e.clock.set(at(11, 0).Add(time.Second))
	e.check(t)
	runs := e.runs(t, "report")
	require.Len(t, runs, 2)
	assert.False(t, runs[0].Manual)

	_, err = e.srv.RunJob(ctx, &pb.RunJobRequest{JobName: "elsewhere"})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	_, err = e.srv.RunJob(ctx, &pb.RunJobRequest{JobName: "nope"})
	assert.Equal(t, codes.NotFound, status.Code(err))
}

func TestRemovingAJobStopsItsRun(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.clock.set(at(10, 0))
	e.rt.behave = func(api.ServiceSpec) (string, int, bool) { return "", 0, true }
	e.put(t, jobSpec("long", "* * * * *"), "m1-id")
	e.clock.set(at(10, 1))
	e.srv.check(ctx, "m1-id")

	_, err := e.srv.RemoveJob(ctx, &pb.RemoveJobRequest{Name: "long"})
	require.NoError(t, err)
	e.srv.wg.Wait()
	r := e.runs(t, "long")[0]
	assert.Equal(t, pb.JobRunStatus_JOB_RUN_STOPPED, r.Status)
	assert.Equal(t, "the job was removed", r.Error)
	jobs, err := e.srv.ListJobs(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	assert.Empty(t, jobs.Jobs)
	_, err = e.srv.RemoveJob(ctx, &pb.RemoveJobRequest{Name: "long"})
	assert.Equal(t, codes.NotFound, status.Code(err))
}

func TestPutJobValidatesAndKeepsTheID(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.clock.set(at(10, 0))
	first := e.put(t, jobSpec("report", "0 * * * *"), "m1-id")
	second := e.put(t, jobSpec("report", "30 2 * * *"), "m2-id")
	assert.Equal(t, first.Id, second.Id)
	assert.Equal(t, "m2-id", second.MachineId)

	put := func(spec api.ServiceSpec, machine string) error {
		b, err := json.Marshal(spec)
		require.NoError(t, err)
		_, err = e.srv.PutJob(ctx, &pb.Job{Name: spec.Name, MachineId: machine, Spec: b})
		return err
	}
	svc := jobSpec("svc", "0 * * * *")
	svc.Job = nil
	for spec, want := range map[*api.ServiceSpec]string{
		&svc: "it's a service, not a job",
		ptr(withSchedule(jobSpec("bad", ""), "61 * * * *")): "cron",
		ptr(withReplicas(jobSpec("many", "0 * * * *"), 2)):  "can't have replicas",
		ptr(withPorts(jobSpec("web", "0 * * * *"))):         "can't publish ports",
		ptr(withTimeout(jobSpec("long", "0 * * * *"))):      "timeout",
	} {
		err := put(*spec, "m1-id")
		assert.Equal(t, codes.InvalidArgument, status.Code(err), want)
		assert.ErrorContains(t, err, want)
	}
	assert.ErrorContains(t, put(jobSpec("nomachine", "0 * * * *"), ""), "machine is required")
}

func ptr[T any](v T) *T { return &v }

func withSchedule(s api.ServiceSpec, cron string) api.ServiceSpec { s.Job.Schedule = cron; return s }
func withReplicas(s api.ServiceSpec, n uint) api.ServiceSpec      { s.Replicas = n; return s }
func withPorts(s api.ServiceSpec) api.ServiceSpec {
	s.Ports = []api.PortSpec{{ContainerPort: 80, Protocol: api.ProtocolHTTP, Hostname: "a.example.com"}}
	return s
}
func withTimeout(s api.ServiceSpec) api.ServiceSpec { s.Job.Timeout = 48 * time.Hour; return s }

func TestARestartInterruptsRunsAndRemovesTheirContainers(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	e.clock.set(at(10, 0))
	e.rt.behave = func(api.ServiceSpec) (string, int, bool) { return "", 0, true }
	e.rt.leftovers = []string{"old1"}
	e.put(t, jobSpec("long", "* * * * *"), "m1-id")
	e.clock.set(at(10, 1))

	done := make(chan error)
	go func() { done <- e.srv.RunSchedules(ctx) }()
	require.Eventually(t, func() bool {
		runs := e.runs(t, "long")
		return len(runs) == 1 && runs[0].Status == pb.JobRunStatus_JOB_RUN_RUNNING
	}, 5*time.Second, 10*time.Millisecond)
	cancel()
	require.NoError(t, <-done)

	r := e.runs(t, "long")[0]
	assert.Equal(t, pb.JobRunStatus_JOB_RUN_INTERRUPTED, r.Status)
	assert.Contains(t, e.rt.removed, "old1", "a leftover container from before is removed")
	assert.Contains(t, e.rt.removed, "ctr1", "the interrupted run's container is removed")

	// A run recorded as going when unpackd died is interrupted on the next start.
	_, err := e.srv.runs.start(context.Background(), Run{JobID: "x", JobName: "x", Due: at(9, 0), Started: at(9, 0),
		Status: runRunning, ExitCode: -1}, at(9, 0))
	require.NoError(t, err)
	reopened, err := OpenRunsDB(e.dbPath)
	require.NoError(t, err)
	defer reopened.Close()
	runs, err := reopened.list(context.Background(), "", "x", 0, 1, false)
	require.NoError(t, err)
	assert.Equal(t, runInterrupted, runs[0].Status)
}

func TestRunsAreTrimmedAndLogsCapped(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	for i := range keepRuns + 5 {
		id, err := e.srv.runs.start(ctx, Run{JobID: "j", JobName: "j", Due: at(1, 0), Started: time.Now().UTC(),
			Status: runRunning, ExitCode: -1, Manual: true}, at(1, 0))
		require.NoError(t, err)
		log := ""
		if i == keepRuns+4 {
			log = strings.Repeat("x", maxRunLog+10)
		}
		require.NoError(t, e.srv.runs.finish(ctx, Run{ID: id, JobID: "j", Status: runSucceeded, Log: log}))
	}
	runs, err := e.srv.runs.list(ctx, "", "j", 0, 500, true)
	require.NoError(t, err)
	assert.Len(t, runs, keepRuns)
	assert.Len(t, runs[0].Log, maxRunLog+len("…"))
}

// A removed job's runs go with it: a new job of the same name starts with none.
func TestRemovedJobsRunsGo(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.clock.set(at(10, 0))
	e.put(t, jobSpec("report", "* * * * *"), "m1-id")
	e.put(t, jobSpec("other", "* * * * *"), "m1-id")
	_, err := e.srv.RunJob(ctx, &pb.RunJobRequest{JobName: "report"})
	require.NoError(t, err)
	e.srv.wg.Wait()
	require.Len(t, e.runs(t, "report"), 1)

	_, err = e.srv.RemoveJob(ctx, &pb.RemoveJobRequest{Name: "report"})
	require.NoError(t, err)
	e.put(t, jobSpec("report", "* * * * *"), "m1-id")
	assert.Empty(t, e.runs(t, "report"), "a new job of the same name has no runs, even before the next check")

	_, err = e.srv.RunJob(ctx, &pb.RunJobRequest{JobName: "other"})
	require.NoError(t, err)
	e.srv.wg.Wait()
	e.check(t)
	all, err := e.srv.runs.list(ctx, "", "", 0, 500, false)
	require.NoError(t, err)
	require.Len(t, all, 1, "the check deleted the removed job's run")
	assert.Equal(t, "other", all[0].JobName)

	_, err = e.srv.RemoveJob(ctx, &pb.RemoveJobRequest{Name: "other"})
	require.NoError(t, err)
	_, err = e.srv.RemoveJob(ctx, &pb.RemoveJobRequest{Name: "report"})
	require.NoError(t, err)
	e.check(t)
	all, err = e.srv.runs.list(ctx, "", "", 0, 500, false)
	require.NoError(t, err)
	assert.Empty(t, all, "with no jobs left, no runs are left")
}
