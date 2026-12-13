package stats

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/svnix-solutions/unpack/api/pb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Interval is how often the machine is sampled.
const Interval = 15 * time.Second

// maintenanceInterval is how often minutes are rolled up, old history is dropped and the retention setting is reread.
const maintenanceInterval = time.Minute

// Service samples the machine on an interval, keeps the history in a DB and serves it as the Metrics gRPC service.
type Service struct {
	pb.UnimplementedMetricsServer

	collector *Collector
	db        *DB
	settings  SettingsStore
	log       *slog.Logger

	mu        sync.RWMutex
	last      Snapshot
	retention Retention
	// lastErr and lastStoreErr are the last collection and store errors, so a failure that repeats every sample is
	// logged once.
	lastErr      string
	lastStoreErr string
}

func NewService(collector *Collector, db *DB, settings SettingsStore) *Service {
	return &Service{
		collector: collector,
		db:        db,
		settings:  settings,
		log:       slog.With("component", "stats"),
		retention: DefaultRetention,
	}
}

// Run samples until ctx is done. It doesn't fail: errors are logged and sampling goes on.
func (s *Service) Run(ctx context.Context) error {
	s.refreshRetention(ctx)
	s.sample(ctx)
	sampleTick := time.NewTicker(Interval)
	defer sampleTick.Stop()
	maintenanceTick := time.NewTicker(maintenanceInterval)
	defer maintenanceTick.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-sampleTick.C:
			s.sample(ctx)
		case <-maintenanceTick.C:
			s.refreshRetention(ctx)
			s.maintain(ctx, time.Now())
		}
	}
}

func (s *Service) sample(ctx context.Context) {
	snap, err := s.collector.Collect(ctx)
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	s.mu.Lock()
	s.last = snap
	logErr := msg != s.lastErr
	s.lastErr = msg
	s.mu.Unlock()
	if logErr && msg != "" {
		s.log.Warn("Some metrics couldn't be collected.", "err", err)
	}

	err = s.db.Write(ctx, snap)
	if ctx.Err() != nil {
		return
	}
	msg = ""
	if err != nil {
		msg = err.Error()
	}
	if msg != s.lastStoreErr {
		if err != nil {
			s.log.Error("Failed to store metrics.", "err", err)
		} else {
			s.log.Info("Storing metrics again.")
		}
	}
	s.lastStoreErr = msg
}

func (s *Service) maintain(ctx context.Context, now time.Time) {
	if err := s.db.Rollup(ctx, now); err != nil && ctx.Err() == nil {
		s.log.Error("Failed to roll up metrics.", "err", err)
	}
	if err := s.db.Trim(ctx, s.Retention(), now); err != nil && ctx.Err() == nil {
		s.log.Error("Failed to drop old metrics.", "err", err)
	}
}

// refreshRetention rereads the cluster-wide setting. Until the cluster store is reachable, the last known value stays.
func (s *Service) refreshRetention(ctx context.Context) {
	if s.settings == nil {
		return
	}
	r, err := loadRetention(ctx, s.settings)
	if err != nil {
		s.log.Debug("Failed to read metrics retention, keeping the current one.", "err", err)
		return
	}
	s.mu.Lock()
	s.retention = r
	s.mu.Unlock()
}

// Latest returns the latest sample, if there's one yet.
func (s *Service) Latest() (Snapshot, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.last, !s.last.Time.IsZero()
}

// Retention returns the retention the machine applies.
func (s *Service) Retention() Retention {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.retention
}

func (s *Service) Current(context.Context, *emptypb.Empty) (*pb.CurrentMetricsResponse, error) {
	s.mu.RLock()
	snap := s.last
	s.mu.RUnlock()

	m := &pb.MachineCurrentMetrics{ContainersUnavailable: snap.ContainersUnavailable}
	if !snap.Time.IsZero() {
		m.Time = timestamppb.New(snap.Time)
	}
	for _, e := range snap.Samples {
		values := make(map[string]float64, len(e.Values))
		for k, v := range e.Values {
			if !math.IsNaN(v) && !math.IsInf(v, 0) {
				values[k] = v
			}
		}
		m.Entities = append(m.Entities, &pb.EntityMetrics{
			Entity: entityToProto(e.Entity), Values: values, Health: e.HealthStatus,
		})
	}
	return &pb.CurrentMetricsResponse{Messages: []*pb.MachineCurrentMetrics{m}}, nil
}

func (s *Service) Query(ctx context.Context, req *pb.QueryMetricsRequest) (*pb.QueryMetricsResponse, error) {
	now := time.Now()
	end := now
	if req.End != nil {
		end = req.End.AsTime()
	}
	if req.Start == nil {
		return nil, status.Error(codes.InvalidArgument, "start is required")
	}
	start := req.Start.AsTime()
	if !start.Before(end) {
		return nil, status.Error(codes.InvalidArgument, "start must be before end")
	}

	res := req.Resolution
	if res == pb.QueryMetricsRequest_AUTO {
		res = pb.QueryMetricsRequest_MINUTES
		if !start.Before(now.Add(-s.Retention().Samples)) {
			res = pb.QueryMetricsRequest_SAMPLES
		}
	}
	q := Query{Start: start, End: end, EntityIDs: req.EntityIds, ServiceIDs: req.ServiceIds, Metrics: req.Metrics}
	q.Resolution = ResolutionSamples
	if res == pb.QueryMetricsRequest_MINUTES {
		q.Resolution = ResolutionMinutes
	}
	for _, m := range q.Metrics {
		if _, ok := metricIndex[m]; !ok {
			return nil, status.Errorf(codes.InvalidArgument, "unknown metric '%s'", m)
		}
	}

	series, err := s.db.Query(ctx, q)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "query metrics: %v", err)
	}
	out := &pb.MachineMetricsSeries{Resolution: res, Series: make([]*pb.MetricsSeries, 0, len(series))}
	for _, ser := range series {
		ps := &pb.MetricsSeries{Entity: entityToProto(ser.Entity), Times: ser.Times}
		for _, c := range ser.Columns {
			ps.Columns = append(ps.Columns, &pb.MetricColumn{Metric: c.Metric, Values: c.Values, Max: c.Max})
		}
		out.Series = append(out.Series, ps)
	}
	return &pb.QueryMetricsResponse{Messages: []*pb.MachineMetricsSeries{out}}, nil
}

func (s *Service) GetRetention(ctx context.Context, _ *emptypb.Empty) (*pb.MetricsRetention, error) {
	if s.settings == nil {
		return retentionToProto(s.Retention()), nil
	}
	r, err := loadRetention(ctx, s.settings)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "read metrics retention: %v", err)
	}
	return retentionToProto(r), nil
}

func (s *Service) SetRetention(ctx context.Context, req *pb.MetricsRetention) (*pb.MetricsRetention, error) {
	r := Retention{
		Samples: time.Duration(req.SamplesSeconds) * time.Second,
		Minutes: time.Duration(req.MinutesSeconds) * time.Second,
	}
	if err := r.Validate(); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if s.settings == nil {
		return nil, status.Error(codes.FailedPrecondition, "the machine isn't in a cluster")
	}
	if err := saveRetention(ctx, s.settings, r); err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, status.FromContextError(err).Err()
		}
		return nil, status.Errorf(codes.Unavailable, "store metrics retention: %v", err)
	}
	// Other machines pick it up within a minute, this one at once.
	s.mu.Lock()
	s.retention = r
	s.mu.Unlock()
	return retentionToProto(r), nil
}

func retentionToProto(r Retention) *pb.MetricsRetention {
	return &pb.MetricsRetention{
		SamplesSeconds: int64(r.Samples / time.Second),
		MinutesSeconds: int64(r.Minutes / time.Second),
	}
}

func entityToProto(e Entity) *pb.MetricsEntity {
	return &pb.MetricsEntity{
		Kind: pb.MetricsEntity_Kind(e.Kind), Id: e.ID, Name: e.Name, ServiceId: e.ServiceID, ServiceName: e.ServiceName,
	}
}
