package cluster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/machine/store"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// DrainNamespace is where the drain records of draining machines live in the cluster store, by machine ID.
const DrainNamespace = "machine-drains"

// drainStore is the cluster store's keyspace for drain records.
type drainStore interface {
	Get(ctx context.Context, key string) (store.Record, error)
	Put(ctx context.Context, key string, value []byte) error
	Delete(ctx context.Context, key string, opts store.KeyspaceDeleteOptions) error
	List(ctx context.Context, prefix string, opts store.KeyspaceListOptions) ([]store.Record, error)
}

func (c *Cluster) drains() (drainStore, error) {
	if c.drainStore != nil {
		return c.drainStore, nil
	}
	if c.store == nil {
		return nil, status.Error(codes.Unavailable, "the cluster store isn't ready")
	}
	ks, err := c.store.Keyspace(DrainNamespace)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "drain records: %v", err)
	}
	return ks, nil
}

// PutMachineDrain stores a machine's drain record. The first record of a machine sets since to now; later ones keep it.
func (c *Cluster) PutMachineDrain(ctx context.Context, req *pb.MachineDrain) (*pb.MachineDrain, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}
	if req.MachineId == "" {
		return nil, status.Error(codes.InvalidArgument, "machine ID not set")
	}
	if c.store != nil {
		if _, err := c.machineByID(ctx, req.MachineId); err != nil {
			return nil, err
		}
	}
	ds, err := c.drains()
	if err != nil {
		return nil, err
	}

	d := &pb.MachineDrain{
		MachineId:         req.MachineId,
		StoppedContainers: req.StoppedContainers,
		PausedJobs:        req.PausedJobs,
		Since:             timestamppb.New(c.now().UTC().Truncate(time.Second)),
	}
	old, err := getDrain(ctx, ds, req.MachineId)
	switch {
	case err == nil:
		d.Since = old.Since
	case !errors.Is(err, store.ErrKeyNotFound):
		return nil, status.Errorf(codes.Internal, "read the drain record: %v", err)
	}
	for _, sc := range d.StoppedContainers {
		if sc.ContainerId == "" || sc.ServiceId == "" {
			return nil, status.Error(codes.InvalidArgument, "a stopped container needs its service and container IDs")
		}
	}
	slices.Sort(d.PausedJobs)
	d.PausedJobs = slices.Compact(d.PausedJobs)

	b, err := protojson.Marshal(d)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "encode the drain record: %v", err)
	}
	if err = ds.Put(ctx, req.MachineId, b); err != nil {
		return nil, status.Errorf(codes.Internal, "store the drain record: %v", err)
	}
	if old == nil {
		slog.Info("Machine draining.", "id", req.MachineId)
	}
	return d, nil
}

// RemoveMachineDrain deletes a machine's drain record: the machine is active again.
func (c *Cluster) RemoveMachineDrain(ctx context.Context, req *pb.RemoveMachineDrainRequest) (*emptypb.Empty, error) {
	if err := c.checkReady(); err != nil {
		return nil, err
	}
	if req.MachineId == "" {
		return nil, status.Error(codes.InvalidArgument, "machine ID not set")
	}
	ds, err := c.drains()
	if err != nil {
		return nil, err
	}
	if _, err = getDrain(ctx, ds, req.MachineId); err != nil {
		if errors.Is(err, store.ErrKeyNotFound) {
			return nil, status.Errorf(codes.NotFound, "machine %s isn't draining", req.MachineId)
		}
		return nil, status.Errorf(codes.Internal, "read the drain record: %v", err)
	}
	if err = ds.Delete(ctx, req.MachineId, store.KeyspaceDeleteOptions{}); err != nil {
		return nil, status.Errorf(codes.Internal, "delete the drain record: %v", err)
	}
	slog.Info("Machine active again.", "id", req.MachineId)
	return &emptypb.Empty{}, nil
}

// machineDrains returns the drain records by machine ID. A store that can't be read gives none, so listing machines
// still works.
func (c *Cluster) machineDrains(ctx context.Context) map[string]*pb.MachineDrain {
	ds, err := c.drains()
	if err != nil {
		return nil
	}
	recs, err := ds.List(ctx, "", store.KeyspaceListOptions{})
	if err != nil {
		slog.Warn("Can't read the machines' drain records.", "err", err)
		return nil
	}
	out := make(map[string]*pb.MachineDrain, len(recs))
	for _, rec := range recs {
		var d pb.MachineDrain
		if err = (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(rec.Value, &d); err != nil {
			slog.Warn("Invalid drain record.", "key", rec.Key, "err", err)
			continue
		}
		out[d.MachineId] = &d
	}
	return out
}

func (c *Cluster) deleteDrain(ctx context.Context, machineID string) {
	ds, err := c.drains()
	if err != nil {
		return
	}
	err = ds.Delete(ctx, machineID, store.KeyspaceDeleteOptions{})
	if err != nil && !errors.Is(err, store.ErrKeyNotFound) {
		slog.Warn("Can't delete the drain record of the removed machine.", "id", machineID, "err", err)
	}
}

func (c *Cluster) machineByID(ctx context.Context, id string) (*pb.MachineInfo, error) {
	machines, err := c.store.ListMachines(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list machines: %v", err)
	}
	for _, m := range machines {
		if m.Id == id {
			return m, nil
		}
	}
	return nil, status.Errorf(codes.NotFound, "machine not found: %s", id)
}

func getDrain(ctx context.Context, ds drainStore, machineID string) (*pb.MachineDrain, error) {
	rec, err := ds.Get(ctx, machineID)
	if err != nil {
		return nil, err
	}
	var d pb.MachineDrain
	if err = (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(rec.Value, &d); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	return &d, nil
}
