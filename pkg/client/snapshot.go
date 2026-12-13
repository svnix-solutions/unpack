package client

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/svnix-solutions/unpack/api/pb"
	"google.golang.org/protobuf/types/known/emptypb"
)

// SnapshotProgress reports a running snapshot or restore: Log is a line for its log, or Read and Written count bytes.
type SnapshotProgress struct {
	Log     string
	Read    uint64
	Written uint64
}

// SnapshotVolume takes a snapshot of a volume on machine (name or ID). With req.Target empty, the snapshot's bytes
// are written to out, which may then not be nil. onProgress, if not nil, gets the log and progress.
func (cli *Client) SnapshotVolume(
	ctx context.Context, machine string, req *pb.SnapshotRequest, out io.Writer, onProgress func(SnapshotProgress),
) (*pb.SnapshotManifest, error) {
	if req.Target == "" && out == nil {
		return nil, errors.New("a snapshot without a target needs somewhere to write it")
	}
	stream, err := cli.snapshots.Snapshot(ProxySingleMachineContext(ctx, machine), req)
	if err != nil {
		return nil, err
	}
	var result *pb.SnapshotManifest
	for {
		ev, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			if result == nil {
				return nil, errors.New("the snapshot ended without a result")
			}
			return result, nil
		}
		if err != nil {
			// A snapshot whose containers didn't start again still sends its result first.
			return result, err
		}
		switch e := ev.Event.(type) {
		case *pb.SnapshotEvent_Data:
			if _, err = out.Write(e.Data); err != nil {
				return nil, fmt.Errorf("write snapshot: %w", err)
			}
		case *pb.SnapshotEvent_Log:
			if onProgress != nil {
				onProgress(SnapshotProgress{Log: e.Log})
			}
		case *pb.SnapshotEvent_Progress:
			if onProgress != nil {
				onProgress(SnapshotProgress{Read: e.Progress.ReadBytes, Written: e.Progress.WrittenBytes})
			}
		case *pb.SnapshotEvent_Result:
			result = e.Result
		}
	}
}

// RestoreVolume restores a snapshot into a volume on machine (name or ID). When start's source is a stream, the
// snapshot is read from in, which may then not be nil.
func (cli *Client) RestoreVolume(
	ctx context.Context, machine string, start *pb.RestoreStart, in io.Reader, onProgress func(SnapshotProgress),
) (*pb.RestoreResult, error) {
	if start.GetStream() && in == nil {
		return nil, errors.New("a restore from a stream needs something to read")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := cli.snapshots.Restore(ProxySingleMachineContext(ctx, machine))
	if err != nil {
		return nil, err
	}
	if err = stream.Send(&pb.RestoreRequest{Request: &pb.RestoreRequest_Start{Start: start}}); err != nil {
		return nil, err
	}
	sendErr := make(chan error, 1)
	go func() {
		if !start.GetStream() {
			sendErr <- stream.CloseSend()
			return
		}
		buf := make([]byte, 256<<10)
		for {
			n, err := in.Read(buf)
			if n > 0 {
				if serr := stream.Send(&pb.RestoreRequest{Request: &pb.RestoreRequest_Data{Data: buf[:n]}}); serr != nil {
					// The server ended the call; Recv returns why.
					sendErr <- nil
					return
				}
			}
			if errors.Is(err, io.EOF) {
				sendErr <- stream.CloseSend()
				return
			}
			if err != nil {
				sendErr <- fmt.Errorf("read snapshot: %w", err)
				cancel()
				return
			}
		}
	}()
	for {
		ev, err := stream.Recv()
		if err != nil {
			select {
			case serr := <-sendErr:
				if serr != nil {
					return nil, serr
				}
			default:
			}
			if errors.Is(err, io.EOF) {
				return nil, errors.New("the restore ended without a result")
			}
			return nil, err
		}
		switch e := ev.Event.(type) {
		case *pb.RestoreEvent_Log:
			if onProgress != nil {
				onProgress(SnapshotProgress{Log: e.Log})
			}
		case *pb.RestoreEvent_Progress:
			if onProgress != nil {
				onProgress(SnapshotProgress{Read: e.Progress.ReadBytes, Written: e.Progress.WrittenBytes})
			}
		case *pb.RestoreEvent_Result:
			return e.Result, nil
		}
	}
}

// ListSnapshots lists the snapshots on a target, newest first. machine and volume narrow it down when not empty.
func (cli *Client) ListSnapshots(ctx context.Context, target, machine, volume string) ([]*pb.SnapshotManifest, error) {
	resp, err := cli.snapshots.ListSnapshots(ctx, &pb.ListSnapshotsRequest{
		Target: target, Machine: machine, Volume: volume,
	})
	if err != nil {
		return nil, err
	}
	return resp.Snapshots, nil
}

// DeleteSnapshot deletes a snapshot and its manifest from a target.
func (cli *Client) DeleteSnapshot(ctx context.Context, target, key string) error {
	_, err := cli.snapshots.DeleteSnapshot(ctx, &pb.DeleteSnapshotRequest{
		Snapshot: &pb.SnapshotRef{Target: target, Key: key},
	})
	return err
}

// SnapshotSettings returns the cluster's snapshot public key and targets, without the targets' secrets.
func (cli *Client) SnapshotSettings(ctx context.Context) (*pb.SnapshotSettings, error) {
	return cli.snapshots.GetSettings(ctx, &emptypb.Empty{})
}

// SetSnapshotPublicKey sets the age public key every machine encrypts snapshots to.
func (cli *Client) SetSnapshotPublicKey(ctx context.Context, key string) error {
	_, err := cli.snapshots.SetPublicKey(ctx, &pb.SetSnapshotPublicKeyRequest{PublicKey: key})
	return err
}

// PutSnapshotTarget adds or replaces a target. An empty secret keeps the stored one.
func (cli *Client) PutSnapshotTarget(ctx context.Context, t *pb.SnapshotTarget) error {
	_, err := cli.snapshots.PutTarget(ctx, t)
	return err
}

// DeleteSnapshotTarget removes a target. Its snapshots stay where they are.
func (cli *Client) DeleteSnapshotTarget(ctx context.Context, name string) error {
	_, err := cli.snapshots.DeleteTarget(ctx, &pb.DeleteSnapshotTargetRequest{Name: name})
	return err
}

// TestSnapshotTarget connects to a target without storing it. For SFTP it returns the server's host key.
func (cli *Client) TestSnapshotTarget(ctx context.Context, t *pb.SnapshotTarget) (*pb.TestSnapshotTargetResponse, error) {
	return cli.snapshots.TestTarget(ctx, t)
}

// ListSnapshotSchedules lists the cluster's snapshot schedules, with their next runs.
func (cli *Client) ListSnapshotSchedules(ctx context.Context) ([]*pb.SnapshotSchedule, error) {
	resp, err := cli.snapshots.ListSchedules(ctx, &emptypb.Empty{})
	if err != nil {
		return nil, err
	}
	return resp.Schedules, nil
}

// PutSnapshotSchedule adds a schedule, or replaces the one with its ID, and returns it as stored. The machine can be
// given by ID, or by name or ID in MachineName.
func (cli *Client) PutSnapshotSchedule(ctx context.Context, s *pb.SnapshotSchedule) (*pb.SnapshotSchedule, error) {
	return cli.snapshots.PutSchedule(ctx, s)
}

// DeleteSnapshotSchedule removes a schedule.
func (cli *Client) DeleteSnapshotSchedule(ctx context.Context, id string) error {
	_, err := cli.snapshots.DeleteSchedule(ctx, &pb.DeleteSnapshotScheduleRequest{Id: id})
	return err
}

// ListSnapshotRuns lists the scheduled runs on machine (name or ID), newest first.
func (cli *Client) ListSnapshotRuns(
	ctx context.Context, machine string, req *pb.ListSnapshotRunsRequest,
) ([]*pb.SnapshotRun, error) {
	resp, err := cli.snapshots.ListRuns(ProxySingleMachineContext(ctx, machine), req)
	if err != nil {
		return nil, err
	}
	return resp.Runs, nil
}
