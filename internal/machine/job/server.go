// Package job runs scheduled jobs: containers that run on a cron schedule, to completion. A job is stored in the
// cluster store, pinned to one machine, and that machine's unpackd runs it and keeps its runs.
package job

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/machine/store"
	"github.com/svnix-solutions/unpack/internal/secret"
	"github.com/svnix-solutions/unpack/pkg/api"
	"github.com/svnix-solutions/unpack/pkg/schedule"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// tick is how often the scheduler looks for due jobs. Cron has minute resolution.
const tick = 10 * time.Second

// defaultStopGrace is how long a stopped run gets to exit before it's killed, unless its spec says.
const defaultStopGrace = 10 * time.Second

// Alerts is how the runner reports failed and skipped runs.
type Alerts interface {
	JobFailed(ctx context.Context, job, machineName, summary string)
}

// Server is the Jobs API, and runs this machine's jobs.
type Server struct {
	pb.UnimplementedJobsServer

	jobs        jobs
	runs        *RunsDB
	rt          Runtime
	machineID   func() string
	machineName func() string
	alerts      Alerts
	now         func() time.Time
	newID       func() (string, error)

	mu sync.Mutex
	// active are the runs going on this machine, by job name.
	active map[string]*activeRun
	// life is RunSchedules' context: runs started on request live as long as it.
	life context.Context
	wg   sync.WaitGroup
}

type activeRun struct {
	runID int64
	// stop asks the run to stop with the given reason.
	stop chan string
	// started is closed once the run's container started, or the run ended without one.
	started chan struct{}
}

func NewServer(s Store, runs *RunsDB, rt Runtime, machineID, machineName func() string) *Server {
	return &Server{
		jobs: jobs{s: s}, runs: runs, rt: rt, machineID: machineID, machineName: machineName,
		now: time.Now, newID: secret.NewID, active: map[string]*activeRun{},
	}
}

// SetAlerts sets where failed and skipped runs are reported.
func (s *Server) SetAlerts(a Alerts) { s.alerts = a }

// RunSchedules runs this machine's jobs until ctx is done. It reads the jobs from the cluster store every few seconds,
// so changes need no restart. When it returns, the runs it started have been stopped and recorded as interrupted.
func (s *Server) RunSchedules(ctx context.Context) error {
	if s.runs == nil {
		return errors.New("no job runs database")
	}
	defer s.wg.Wait()
	s.mu.Lock()
	s.life = ctx
	s.mu.Unlock()
	s.removeLeftovers(ctx)
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		if id := s.machineID(); id != "" {
			s.check(ctx, id)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// removeLeftovers removes the containers of runs that were going when unpackd stopped. Their runs were marked
// interrupted when the database was opened.
func (s *Server) removeLeftovers(ctx context.Context) {
	ids, err := s.rt.Leftovers(ctx)
	if err != nil {
		slog.Warn("Can't list leftover job containers.", "err", err)
		return
	}
	for _, id := range ids {
		if err = s.rt.Remove(ctx, id); err != nil {
			slog.Warn("Can't remove a leftover job container.", "container", id, "err", err)
		}
	}
}

// check starts this machine's due jobs, stops the runs of removed jobs, and forgets their state and runs.
func (s *Server) check(ctx context.Context, machineID string) {
	all, err := s.jobs.list(ctx)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("Can't read jobs.", "err", err)
		}
		return
	}
	ids := make([]string, 0, len(all))
	mine := map[string]bool{}
	for _, j := range all {
		ids = append(ids, j.ID)
		if j.MachineID != machineID {
			continue
		}
		mine[j.Name] = true
		if err := s.checkJob(ctx, j); err != nil && ctx.Err() == nil {
			slog.Warn("Scheduled job.", "job", j.Name, "err", err)
		}
	}
	s.mu.Lock()
	for name, a := range s.active {
		if !mine[name] {
			select {
			case a.stop <- "the job was removed or moved to another machine":
			default:
			}
		}
	}
	s.mu.Unlock()
	if err = s.runs.forgetExcept(ctx, ids); err != nil && ctx.Err() == nil {
		slog.Warn("Can't forget removed jobs.", "err", err)
	}
}

func (s *Server) checkJob(ctx context.Context, j Job) error {
	if j.Paused {
		return nil
	}
	spec := j.Spec.SetDefaults()
	cs, err := schedule.Parse(spec.Job.Schedule, spec.Job.TimeZone)
	if err != nil {
		return err
	}
	last, err := s.runs.lastDue(ctx, j.ID)
	if err != nil {
		return err
	}
	since := last
	if j.Updated.After(since) {
		since = j.Updated
	}
	now := s.now().UTC()
	due, ok, catchUp := schedule.Due(cs, since, now)
	if !ok {
		return nil
	}
	if catchUp && !spec.Job.CatchesUp() {
		slog.Info("Not catching up a missed job run.", "job", j.Name, "due", due)
		return s.runs.setLastDue(ctx, j.ID, now)
	}
	_, err = s.start(ctx, j, spec, due, catchUp, false)
	if errors.Is(err, errRunning) {
		return nil
	}
	return err
}

var errRunning = errors.New("a run of this job is still going")

// start begins a run of j, or records a skipped one when a run is going. It returns once the run is recorded; the
// run goes on in the background.
func (s *Server) start(ctx context.Context, j Job, spec api.ServiceSpec, due time.Time, catchUp, manual bool,
) (*activeRun, error) {
	now := s.now().UTC()
	run := Run{
		JobID: j.ID, JobName: j.Name, Due: due, Started: now, Status: runRunning, ExitCode: -1, CatchUp: catchUp,
		Manual: manual, Image: spec.Container.Image,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, going := s.active[j.Name]; going {
		if manual {
			return nil, errRunning
		}
		run.Status, run.Error, run.Finished = runSkipped, errRunning.Error(), &now
		var err error
		if run.ID, err = s.runs.start(ctx, run, now); err != nil {
			return nil, err
		}
		slog.Info("Skipped a job run.", "job", j.Name, "due", due, "reason", run.Error)
		s.alertIfSkippedTwice(ctx, j)
		return nil, errRunning
	}
	// Recording that it ran comes first, so a crash during the run doesn't run it again on restart.
	id, err := s.runs.start(ctx, run, now)
	if err != nil {
		return nil, err
	}
	run.ID = id
	a := &activeRun{runID: id, stop: make(chan string, 1), started: make(chan struct{})}
	s.active[j.Name] = a
	slog.Info("Running a job.", "job", j.Name, "due", due, "catch_up", catchUp, "manual", manual)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.execute(ctx, spec, run, a)
		s.mu.Lock()
		delete(s.active, j.Name)
		s.mu.Unlock()
	}()
	return a, nil
}

// execute runs a run's container to its end and records how it went.
func (s *Server) execute(ctx context.Context, spec api.ServiceSpec, run Run, a *activeRun) {
	startedOnce := sync.OnceFunc(func() { close(a.started) })
	defer startedOnce()
	// Cleanup and recording outlive ctx: unpackd stopping still records the run and removes its container.
	bg := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	}
	grace := defaultStopGrace
	if spec.Container.StopGracePeriod != nil {
		grace = *spec.Container.StopGracePeriod
	}

	id, err := s.rt.Create(ctx, run.JobID, spec)
	if err == nil {
		if err = s.rt.Start(ctx, id); err != nil {
			err = fmt.Errorf("start container: %w", err)
		}
	} else {
		err = fmt.Errorf("create container: %w", err)
	}
	if err != nil {
		run.Status, run.Error = runFailed, err.Error()
		if ctx.Err() != nil {
			run.Status, run.Error = runInterrupted, "unpackd stopped during the run"
		}
	} else {
		startedOnce()
		s.wait(ctx, id, spec.Job.RunTimeout(), grace, &run, a)
		lctx, cancel := bg()
		if out, lerr := s.rt.Logs(lctx, id); lerr == nil {
			run.Log = out
		} else {
			run.Log = fmt.Sprintf("(can't read the output: %v)\n", lerr)
		}
		cancel()
	}
	if id != "" {
		rctx, cancel := bg()
		if rerr := s.rt.Remove(rctx, id); rerr != nil {
			slog.Warn("Can't remove a job's container.", "job", run.JobName, "container", id, "err", rerr)
		}
		cancel()
	}
	finished := s.now().UTC()
	run.Finished = &finished
	rctx, cancel := bg()
	defer cancel()
	if err = s.runs.finish(rctx, run); err != nil {
		slog.Error("Can't record a job run.", "job", run.JobName, "err", err)
	}
	slog.Info("Job run finished.", "job", run.JobName, "status", run.Status, "exit_code", run.ExitCode,
		"error", run.Error)
	switch run.Status {
	case runFailed, runTimedOut:
		if s.alerts != nil {
			what := "failed"
			if run.Status == runTimedOut {
				what = "timed out"
			}
			s.alerts.JobFailed(rctx, run.JobName, s.machineName(), fmt.Sprintf("Job %s on %s %s: %s",
				run.JobName, s.machineName(), what, run.Error))
		}
	}
}

// wait waits for the container to exit, stopping it at the timeout, when asked, or when unpackd stops.
func (s *Server) wait(ctx context.Context, id string, timeout, grace time.Duration, run *Run, a *activeRun) {
	type result struct {
		code int
		err  error
	}
	done := make(chan result, 1)
	wctx, cancelWait := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelWait()
	go func() {
		code, err := s.rt.Wait(wctx, id)
		done <- result{code, err}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	stopWith := func(status, reason string) {
		run.Status, run.Error = status, reason
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), grace+30*time.Second)
		defer cancel()
		if err := s.rt.Stop(sctx, id, grace); err != nil {
			slog.Warn("Can't stop a job's container.", "job", run.JobName, "err", err)
		}
		select {
		case r := <-done:
			run.ExitCode = r.code
		case <-sctx.Done():
		}
	}
	select {
	case r := <-done:
		run.ExitCode = r.code
		switch {
		case r.err != nil:
			run.Status, run.Error = runFailed, r.err.Error()
		case r.code != 0:
			run.Status, run.Error = runFailed, fmt.Sprintf("exited with code %d", r.code)
		default:
			run.Status = runSucceeded
		}
	case <-timer.C:
		stopWith(runTimedOut, fmt.Sprintf("still running after %s, the job's timeout: stopped", timeout))
	case reason := <-a.stop:
		stopWith(runStopped, reason)
	case <-ctx.Done():
		stopWith(runInterrupted, "unpackd stopped during the run")
	}
}

// alertIfSkippedTwice raises an alert when a job's last two scheduled runs were both skipped: a job still going every
// time it comes round runs less often than its schedule says.
func (s *Server) alertIfSkippedTwice(ctx context.Context, j Job) {
	if s.alerts == nil {
		return
	}
	runs, err := s.runs.list(ctx, j.ID, "", 0, 3, false)
	if err != nil || len(runs) < 2 || runs[0].Status != runSkipped || runs[1].Status != runSkipped ||
		(len(runs) == 3 && runs[2].Status == runSkipped) {
		return
	}
	s.alerts.JobFailed(ctx, j.Name, s.machineName(), fmt.Sprintf(
		"Job %s on %s was skipped twice in a row: its runs take longer than its schedule allows", j.Name,
		s.machineName()))
}

// gRPC methods.

func (s *Server) PutJob(ctx context.Context, req *pb.Job) (*pb.Job, error) {
	j := Job{Name: req.Name, MachineID: req.MachineId}
	if err := json.Unmarshal(req.Spec, &j.Spec); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "read the job's spec: %v", err)
	}
	j, err := s.jobs.put(ctx, j, s.now(), s.newID)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return jobToProto(j)
}

func (s *Server) ListJobs(ctx context.Context, _ *emptypb.Empty) (*pb.ListJobsResponse, error) {
	all, err := s.jobs.list(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list jobs: %v", err)
	}
	resp := &pb.ListJobsResponse{}
	for _, j := range all {
		pj, err := jobToProto(j)
		if err != nil {
			return nil, err
		}
		resp.Jobs = append(resp.Jobs, pj)
	}
	return resp, nil
}

func (s *Server) PauseJob(ctx context.Context, req *pb.PauseJobRequest) (*pb.Job, error) {
	j, err := s.jobs.setPaused(ctx, req.Name, req.Paused, s.now())
	if errors.Is(err, store.ErrKeyNotFound) {
		return nil, status.Errorf(codes.NotFound, "job %q not found", req.Name)
	} else if err != nil {
		return nil, status.Errorf(codes.Internal, "pause job: %v", err)
	}
	if req.Paused {
		slog.Info("Job paused.", "job", j.Name)
	} else {
		slog.Info("Job unpaused.", "job", j.Name)
	}
	return jobToProto(j)
}

func (s *Server) RemoveJob(ctx context.Context, req *pb.RemoveJobRequest) (*emptypb.Empty, error) {
	if err := s.jobs.remove(ctx, req.Name); err != nil {
		if errors.Is(err, store.ErrKeyNotFound) {
			return nil, status.Errorf(codes.NotFound, "job %q not found", req.Name)
		}
		return nil, status.Errorf(codes.Internal, "remove job: %v", err)
	}
	// A run going on this machine stops now; on another machine, at its next check.
	s.mu.Lock()
	if a, ok := s.active[req.Name]; ok {
		select {
		case a.stop <- "the job was removed":
		default:
		}
	}
	s.mu.Unlock()
	return &emptypb.Empty{}, nil
}

func (s *Server) ListRuns(ctx context.Context, req *pb.ListJobRunsRequest) (*pb.ListJobRunsResponse, error) {
	if s.runs == nil {
		return nil, status.Error(codes.Unavailable, "this machine has no job runs database")
	}
	limit := int(req.Limit)
	switch {
	case limit <= 0:
		limit = 50
	case limit > 500:
		limit = 500
	}
	// A job's runs are its own: not those of an earlier job of the same name that was removed.
	jobID := ""
	if req.JobName != "" {
		j, err := s.jobs.get(ctx, req.JobName)
		switch {
		case err == nil:
			jobID = j.ID
		case !errors.Is(err, store.ErrKeyNotFound):
			return nil, status.Errorf(codes.Internal, "read job: %v", err)
		}
	}
	runs, err := s.runs.list(ctx, jobID, req.JobName, req.RunId, limit, req.Logs)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list job runs: %v", err)
	}
	resp := &pb.ListJobRunsResponse{Runs: make([]*pb.JobRun, len(runs))}
	for i, r := range runs {
		resp.Runs[i] = runToProto(r)
	}
	return resp, nil
}

func (s *Server) RunJob(ctx context.Context, req *pb.RunJobRequest) (*pb.JobRun, error) {
	j, err := s.jobs.get(ctx, req.JobName)
	if errors.Is(err, store.ErrKeyNotFound) {
		return nil, status.Errorf(codes.NotFound, "job %q not found", req.JobName)
	} else if err != nil {
		return nil, status.Errorf(codes.Internal, "read job: %v", err)
	}
	if j.MachineID != s.machineID() {
		return nil, status.Errorf(codes.FailedPrecondition, "job %q runs on another machine (%s)", j.Name, j.MachineID)
	}
	now := s.now().UTC()
	// The run goes on after this call: it's tied to unpackd, not to the request.
	a, err := s.start(s.lifetime(ctx), j, j.Spec.SetDefaults(), now, false, true)
	if errors.Is(err, errRunning) {
		return nil, status.Errorf(codes.AlreadyExists, "a run of job %q is still going", j.Name)
	} else if err != nil {
		return nil, status.Errorf(codes.Internal, "start run: %v", err)
	}
	select {
	case <-a.started:
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	runs, err := s.runs.list(ctx, "", "", a.runID, 1, false)
	if err != nil || len(runs) == 0 {
		return nil, status.Errorf(codes.Internal, "read run: %v", err)
	}
	return runToProto(runs[0]), nil
}

func (s *Server) StopRun(_ context.Context, req *pb.StopJobRunRequest) (*emptypb.Empty, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.active[req.JobName]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "no run of job %q is going on this machine", req.JobName)
	}
	select {
	case a.stop <- "stopped by request":
	default:
	}
	return &emptypb.Empty{}, nil
}

// lifetime is the context runs started on request live in: RunSchedules', so they stop with unpackd rather than with
// the request.
func (s *Server) lifetime(fallback context.Context) context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.life != nil {
		return s.life
	}
	return context.WithoutCancel(fallback)
}

func jobToProto(j Job) (*pb.Job, error) {
	spec, err := json.Marshal(j.Spec)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "encode job spec: %v", err)
	}
	return &pb.Job{Id: j.ID, Name: j.Name, MachineId: j.MachineID, Spec: spec, Updated: timestamppb.New(j.Updated),
		Paused: j.Paused}, nil
}

var runStatuses = map[string]pb.JobRunStatus{
	runRunning: pb.JobRunStatus_JOB_RUN_RUNNING, runSucceeded: pb.JobRunStatus_JOB_RUN_SUCCEEDED,
	runFailed: pb.JobRunStatus_JOB_RUN_FAILED, runSkipped: pb.JobRunStatus_JOB_RUN_SKIPPED,
	runTimedOut: pb.JobRunStatus_JOB_RUN_TIMED_OUT, runInterrupted: pb.JobRunStatus_JOB_RUN_INTERRUPTED,
	runStopped: pb.JobRunStatus_JOB_RUN_STOPPED,
}

func runToProto(r Run) *pb.JobRun {
	out := &pb.JobRun{
		Id: r.ID, JobId: r.JobID, JobName: r.JobName, Due: timestamppb.New(r.Due), Started: timestamppb.New(r.Started),
		Status: runStatuses[r.Status], ExitCode: int32(r.ExitCode), Error: r.Error, CatchUp: r.CatchUp,
		Manual: r.Manual, Image: r.Image, Log: r.Log,
	}
	if r.Finished != nil {
		out.Finished = timestamppb.New(*r.Finished)
	}
	return out
}
