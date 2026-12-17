package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/pkg/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// ListJobs returns the cluster's scheduled jobs.
func (cli *Client) ListJobs(ctx context.Context) ([]api.Job, error) {
	resp, err := cli.jobs.ListJobs(ctx, &emptypb.Empty{})
	if err != nil {
		return nil, err
	}
	out := make([]api.Job, 0, len(resp.Jobs))
	for _, pj := range resp.Jobs {
		j, err := jobFromProto(pj)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, nil
}

// InspectJob returns a job by name, or api.ErrNotFound.
func (cli *Client) InspectJob(ctx context.Context, name string) (api.Job, error) {
	jobs, err := cli.ListJobs(ctx)
	if err != nil {
		return api.Job{}, err
	}
	for _, j := range jobs {
		if j.Name == name {
			return j, nil
		}
	}
	return api.Job{}, fmt.Errorf("job '%s': %w", name, api.ErrNotFound)
}

// PutJob creates or replaces a job. A job replacing one of the same name keeps its ID.
func (cli *Client) PutJob(ctx context.Context, j api.Job) (api.Job, error) {
	spec, err := json.Marshal(j.Spec)
	if err != nil {
		return api.Job{}, err
	}
	pj, err := cli.jobs.PutJob(ctx, &pb.Job{Name: j.Name, MachineId: j.MachineID, Spec: spec})
	if err != nil {
		return api.Job{}, err
	}
	return jobFromProto(pj)
}

// PauseJob pauses or unpauses a job. A paused job has no scheduled runs.
func (cli *Client) PauseJob(ctx context.Context, name string, paused bool) (api.Job, error) {
	pj, err := cli.jobs.PauseJob(ctx, &pb.PauseJobRequest{Name: name, Paused: paused})
	if status.Code(err) == codes.NotFound {
		return api.Job{}, fmt.Errorf("job '%s': %w", name, api.ErrNotFound)
	} else if err != nil {
		return api.Job{}, err
	}
	return jobFromProto(pj)
}

// RemoveJob removes a job. A run going stops.
func (cli *Client) RemoveJob(ctx context.Context, name string) error {
	_, err := cli.jobs.RemoveJob(ctx, &pb.RemoveJobRequest{Name: name})
	if status.Code(err) == codes.NotFound {
		return fmt.Errorf("job '%s': %w", name, api.ErrNotFound)
	}
	return err
}

// ListJobRuns returns a job's runs, newest first, from the machine that runs it. With runID, only that run.
func (cli *Client) ListJobRuns(ctx context.Context, job api.Job, runID int64, limit int, logs bool,
) ([]*pb.JobRun, error) {
	resp, err := cli.jobs.ListRuns(ProxySingleMachineContext(ctx, job.MachineID), &pb.ListJobRunsRequest{
		JobName: job.Name, RunId: runID, Limit: uint32(limit), Logs: logs,
	})
	if err != nil {
		return nil, err
	}
	return resp.Runs, nil
}

// RunJob starts a run of a job now, on its machine, and returns once its container started.
func (cli *Client) RunJob(ctx context.Context, job api.Job) (*pb.JobRun, error) {
	return cli.jobs.RunJob(ProxySingleMachineContext(ctx, job.MachineID), &pb.RunJobRequest{JobName: job.Name})
}

// StopJobRun stops a job's run that's going.
func (cli *Client) StopJobRun(ctx context.Context, job api.Job) error {
	_, err := cli.jobs.StopRun(ProxySingleMachineContext(ctx, job.MachineID), &pb.StopJobRunRequest{JobName: job.Name})
	if status.Code(err) == codes.NotFound {
		return errors.New(status.Convert(err).Message())
	}
	return err
}

func jobFromProto(pj *pb.Job) (api.Job, error) {
	j := api.Job{ID: pj.Id, Name: pj.Name, MachineID: pj.MachineId, Updated: pj.Updated.AsTime(), Paused: pj.Paused}
	if err := json.Unmarshal(pj.Spec, &j.Spec); err != nil {
		return api.Job{}, fmt.Errorf("read job '%s': %w", pj.Name, err)
	}
	return j, nil
}
