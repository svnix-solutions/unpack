package alert

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/machine/stats"
	"github.com/svnix-solutions/unpack/internal/machine/store"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// deliverTick is how often pending notifications are sent.
	deliverTick = 5 * time.Second
	// checkEvery is how many delivery ticks pass between checks of the rules: every 15 s, as often as metrics.
	checkEvery = 3
)

// Cluster is what the rules read about the cluster.
type Cluster interface {
	Members(ctx context.Context) ([]Member, error)
	// Containers lists the containers of the given machines, or every machine's when none are given.
	Containers(ctx context.Context, machineIDs ...string) ([]Container, error)
}

// Server is the Alerts gRPC service, and runs the checks and deliveries of this machine.
type Server struct {
	pb.UnimplementedAlertsServer

	settings  settings
	cluster   Cluster
	metrics   func() (stats.Snapshot, bool)
	machineID func() string
	sender    *sender
	now       func() time.Time
	eval      *evaluator
	log       *slog.Logger

	// kick asks the loop to deliver now, after an event is raised.
	kick chan struct{}
	// mu serialises changes to alert records made on this machine.
	mu sync.Mutex
	// lastErr is the last check error, so one that repeats every check is logged once.
	lastErr string
	// certificates lists the certificates Caddy can serve, for the certificate expiry rule. Nil skips the rule.
	certificates func(ctx context.Context) ([]Certificate, error)
}

// SetCertificates sets how the leader reads the certificates Caddy can serve, for the certificate expiry rule.
func (s *Server) SetCertificates(list func(ctx context.Context) ([]Certificate, error)) {
	s.certificates = list
}

// NewServer returns the Alerts service. metrics returns the machine's latest metrics sample, if there is one.
func NewServer(s Store, cluster Cluster, metrics func() (stats.Snapshot, bool), machineID func() string) *Server {
	return &Server{
		settings: settings{s}, cluster: cluster, metrics: metrics, machineID: machineID, sender: newSender(),
		now: time.Now, eval: newEvaluator(), log: slog.With("component", "alerts"), kick: make(chan struct{}, 1),
	}
}

// Run checks the rules and sends notifications until ctx is done. A machine that isn't in a cluster yet does nothing.
func (s *Server) Run(ctx context.Context) error {
	t := time.NewTicker(deliverTick)
	defer t.Stop()
	for i := 0; ; i++ {
		if s.machineID() != "" {
			if i%checkEvery == 0 {
				s.check(ctx)
			}
			s.deliver(ctx)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		case <-s.kick:
		}
	}
}

func (s *Server) logErr(err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	if msg != s.lastErr && msg != "" {
		s.log.Warn("Can't check the alert rules.", "err", err)
	}
	s.lastErr = msg
}

// check runs the rules once and stores what changed.
func (s *Server) check(ctx context.Context) {
	in, err := s.inputs(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.logErr(err)
		}
		return
	}
	channels, err := s.settings.channels(ctx)
	if err != nil {
		s.logErr(err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	recs, err := s.settings.alerts(ctx)
	if err != nil {
		s.logErr(err)
		return
	}
	s.logErr(nil)

	conds, scopes := s.eval.conditions(in)
	changes := s.eval.apply(conds, scopes, firingByID(recs), channels, in.me, in.now)
	if in.leader {
		changes = append(changes, s.takeOver(recs, in, changes)...)
		s.prune(ctx, recs, in)
	}
	for _, r := range changes {
		if err := s.settings.putAlert(ctx, r); err != nil && ctx.Err() == nil {
			s.log.Error("Can't store an alert.", "alert", r.alert.Id, "err", err)
		}
	}
	for _, r := range changes {
		switch {
		case r.alert.State == pb.Alert_ALERT_RESOLVED && r.alert.Resolved.AsTime().Equal(in.now):
			s.log.Info("Alert resolved.", "alert", r.alert.Id)
		case r.alert.Started.AsTime().Equal(in.now):
			s.log.Info("Alert firing.", "alert", r.alert.Id, "severity", severityName(r.alert.Severity),
				"summary", r.alert.Summary)
		}
	}
}

func (s *Server) inputs(ctx context.Context) (inputs, error) {
	in := inputs{now: s.now().UTC(), me: s.machineID()}
	var err error
	if in.settings, err = s.settings.get(ctx); err != nil {
		return in, fmt.Errorf("read settings: %w", err)
	}
	if in.machines, err = s.settings.machineOverrides(ctx); err != nil {
		return in, fmt.Errorf("read overrides: %w", err)
	}
	if in.services, err = s.settings.serviceOverrides(ctx); err != nil {
		return in, fmt.Errorf("read overrides: %w", err)
	}
	if snap, ok := s.metrics(); ok {
		in.metrics = &snap
	}
	if in.members, err = s.cluster.Members(ctx); err != nil {
		s.log.Debug("Can't list the cluster's machines.", "err", err)
		in.members = nil
	}
	in.leader = in.members != nil && leaderOf(in.members) == in.me
	if in.leader {
		if in.all, err = s.cluster.Containers(ctx); err != nil {
			in.all = nil
		}
		for _, c := range in.all {
			if c.MachineID == in.me {
				in.local = append(in.local, c)
			}
		}
		if in.all != nil && in.local == nil {
			in.local = []Container{}
		}
		if s.certificates != nil {
			if in.certs, err = s.certificates(ctx); err != nil {
				s.log.Debug("Can't list the certificates.", "err", err)
				in.certs = nil
			} else if in.certs == nil {
				in.certs = []Certificate{}
			}
		}
	} else if in.local, err = s.cluster.Containers(ctx, in.me); err != nil {
		in.local = nil
	} else if in.local == nil {
		in.local = []Container{}
	}
	return in, nil
}

// firingByID returns the firing alerts by ID. If two machines raced and both fired one, the newer counts.
func firingByID(recs []record) map[string]record {
	out := map[string]record{}
	for _, r := range recs {
		if r.alert.State != pb.Alert_ALERT_FIRING {
			continue
		}
		if prev, ok := out[r.alert.Id]; ok && prev.alert.Started.AsTime().After(r.alert.Started.AsTime()) {
			continue
		}
		out[r.alert.Id] = r
	}
	return out
}

// takeOver makes the leader the owner of alerts with notifications still to send whose owner isn't up, so a machine
// that went down doesn't leave them unsent.
func (s *Server) takeOver(recs []record, in inputs, changed []change) []change {
	up := map[string]bool{}
	for _, m := range in.members {
		up[m.ID] = m.Up
	}
	skip := map[string]bool{}
	for _, c := range changed {
		skip[c.key] = true
	}
	var out []change
	for _, r := range recs {
		if skip[r.key] || r.alert.OwnerMachineId == in.me || up[r.alert.OwnerMachineId] || !hasPending(r.alert) {
			continue
		}
		r.alert.OwnerMachineId = in.me
		out = append(out, r)
	}
	return out
}

// prune deletes alerts that ended more than historyRetention ago, and resolves firing alerts about machines that
// left the cluster.
func (s *Server) prune(ctx context.Context, recs []record, in inputs) {
	known := map[string]bool{}
	for _, m := range in.members {
		known[m.ID] = true
	}
	for _, r := range recs {
		e := ended(r.alert)
		gone := r.alert.State == pb.Alert_ALERT_FIRING && r.alert.MachineId != "" && !known[r.alert.MachineId]
		if gone || (!e.IsZero() && in.now.Sub(e) > historyRetention) {
			if err := s.settings.s.Delete(ctx, r.key, store.KeyspaceDeleteOptions{}); err != nil && ctx.Err() == nil {
				s.log.Warn("Can't delete an old alert.", "alert", r.alert.Id, "err", err)
			}
		}
	}
}

// deliver sends this machine's pending notifications that are due.
func (s *Server) deliver(ctx context.Context) {
	me := s.machineID()
	s.mu.Lock()
	recs, err := s.settings.alerts(ctx)
	s.mu.Unlock()
	if err != nil {
		return
	}
	var channels map[string]*pb.AlertChannel
	var cluster string
	for _, r := range recs {
		if r.alert.OwnerMachineId != me || !hasPending(r.alert) {
			continue
		}
		if channels == nil {
			if channels, err = s.settings.channels(ctx); err != nil {
				return
			}
			if st, err := s.settings.get(ctx); err == nil {
				cluster = st.ClusterName
			}
		}
		s.deliverAlert(ctx, r, channels, cluster)
	}
}

func (s *Server) deliverAlert(ctx context.Context, r record, channels map[string]*pb.AlertChannel, cluster string) {
	changed := false
	for _, n := range r.alert.Notifications {
		now := s.now().UTC()
		if n.Status != pb.AlertNotification_DELIVERY_PENDING || n.NextAttempt.AsTime().After(now) {
			continue
		}
		changed = true
		ch, ok := channels[n.Channel]
		if !ok {
			n.Status, n.Error, n.At = pb.AlertNotification_DELIVERY_FAILED, "the channel was removed", timestamppb.New(now)
			continue
		}
		err := s.sender.send(ctx, ch, newMessage(cluster, r.alert, n.Kind))
		if ctx.Err() != nil {
			return
		}
		n.Attempts++
		now = s.now().UTC()
		switch {
		case err == nil:
			n.Status, n.Error, n.At = pb.AlertNotification_DELIVERY_SENT, "", timestamppb.New(now)
			s.log.Info("Sent a notification.", "alert", r.alert.Id, "channel", ch.Name)
		case now.Sub(n.Created.AsTime()) >= retryFor:
			n.Status, n.Error, n.At = pb.AlertNotification_DELIVERY_FAILED, err.Error(), timestamppb.New(now)
			s.log.Warn("Gave up on a notification.", "alert", r.alert.Id, "channel", ch.Name, "err", err)
		default:
			n.Error, n.NextAttempt = err.Error(), timestamppb.New(now.Add(retryAfter(n.Attempts)))
			s.log.Info("Can't send a notification, will retry.", "alert", r.alert.Id, "channel", ch.Name,
				"err", err)
		}
	}
	if !changed {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// The check may have changed the record meanwhile: keep its changes and add the deliveries.
	latest, err := s.settings.alerts(ctx)
	if err != nil {
		return
	}
	for _, l := range latest {
		if l.key == r.key {
			mergeDeliveries(l.alert, r.alert)
			r = l
			break
		}
	}
	if err := s.settings.putAlert(ctx, r); err != nil && ctx.Err() == nil {
		s.log.Error("Can't store an alert.", "alert", r.alert.Id, "err", err)
	}
}

// mergeDeliveries copies the delivery state of sent notifications into the latest version of their alert.
func mergeDeliveries(latest, sent *pb.Alert) {
	for i, n := range sent.Notifications {
		if i < len(latest.Notifications) && latest.Notifications[i].Channel == n.Channel &&
			latest.Notifications[i].Kind == n.Kind {
			latest.Notifications[i] = n
		}
	}
}

// Raise records an event and sends it, if its rule is on. It's how this machine reports things that happen rather
// than last, such as a failed scheduled snapshot.
// key names what the event is about in its ID, such as a volume.
func (s *Server) Raise(ctx context.Context, rule string, sev pb.AlertSeverity, summary, key string,
	subject condition,
) (*pb.Alert, error) {
	st, err := s.settings.get(ctx)
	if err != nil {
		return nil, err
	}
	var r *pb.AlertRule
	switch rule {
	case RuleSnapshotFailed:
		r = st.SnapshotFailed
	case RuleDeployFailed:
		r = st.DeployFailed
	case RuleBuildFailed:
		r = st.BuildFailed
	case RuleJobFailed:
		r = st.JobFailed
	default:
		return nil, status.Errorf(codes.InvalidArgument, "rule %q isn't an event", rule)
	}
	if !r.GetEnabled() {
		return nil, nil
	}
	channels, err := s.settings.channels(ctx)
	if err != nil {
		return nil, err
	}
	now := s.now().UTC()
	subject.id, subject.rule, subject.severity, subject.summary = eventID(rule, key, now), rule, sev, summary
	rec := fire(subject, pb.Alert_ALERT_EVENT, s.machineID(), channels, now)
	s.mu.Lock()
	err = s.settings.putAlert(ctx, rec)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	s.log.Info("Alert event.", "alert", rec.alert.Id, "summary", summary)
	select {
	case s.kick <- struct{}{}:
	default:
	}
	return rec.alert, nil
}

// SnapshotFailed reports a scheduled snapshot that failed or was skipped. It's the snapshot scheduler's hook.
func (s *Server) SnapshotFailed(ctx context.Context, volume, machineName, summary string) {
	_, err := s.Raise(ctx, RuleSnapshotFailed, pb.AlertSeverity_ALERT_CRITICAL, summary,
		s.machineID()+":"+volume, condition{machineID: s.machineID(), machineName: machineName})
	if err != nil {
		s.log.Warn("Can't raise a snapshot alert.", "volume", volume, "err", err)
	}
}

// JobFailed reports a job's run that failed or timed out, or a job skipped twice in a row. It's the job runner's hook.
func (s *Server) JobFailed(ctx context.Context, job, machineName, summary string) {
	// A job's own override can turn its alerts off.
	if overrides, err := s.settings.serviceOverrides(ctx); err == nil {
		if o := overrides[job]; o != nil && o.JobFailed != nil && !o.JobFailed.Enabled {
			return
		}
	}
	_, err := s.Raise(ctx, RuleJobFailed, pb.AlertSeverity_ALERT_CRITICAL, summary,
		s.machineID()+":job:"+job, condition{machineID: s.machineID(), machineName: machineName, service: job})
	if err != nil {
		s.log.Warn("Can't raise a job alert.", "job", job, "err", err)
	}
}

// gRPC methods.

func (s *Server) GetSettings(ctx context.Context, _ *emptypb.Empty) (*pb.AlertSettings, error) {
	st, err := s.settings.get(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read alert settings: %v", err)
	}
	return st, nil
}

func (s *Server) SetSettings(ctx context.Context, req *pb.AlertSettings) (*pb.AlertSettings, error) {
	st := fillDefaults(proto.Clone(req).(*pb.AlertSettings))
	if err := validateSettings(st); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := s.settings.put(ctx, st); err != nil {
		return nil, status.Errorf(codes.Internal, "store alert settings: %v", err)
	}
	return st, nil
}

func (s *Server) ListOverrides(ctx context.Context, _ *emptypb.Empty) (*pb.AlertOverrides, error) {
	machines, err := s.settings.machineOverrides(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read overrides: %v", err)
	}
	services, err := s.settings.serviceOverrides(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read overrides: %v", err)
	}
	names := map[string]string{}
	if members, err := s.cluster.Members(ctx); err == nil {
		for _, m := range members {
			names[m.ID] = m.Name
		}
	}
	out := &pb.AlertOverrides{}
	for _, o := range machines {
		if n, ok := names[o.MachineId]; ok {
			o.MachineName = n
		}
		o.Machine = o.MachineName
		out.Machines = append(out.Machines, o)
	}
	for _, o := range services {
		out.Services = append(out.Services, o)
	}
	slices.SortFunc(out.Machines, func(a, b *pb.MachineAlertOverride) int {
		return strings.Compare(a.MachineName, b.MachineName)
	})
	slices.SortFunc(out.Services, func(a, b *pb.ServiceAlertOverride) int { return strings.Compare(a.Service, b.Service) })
	return out, nil
}

func (s *Server) SetMachineOverride(ctx context.Context, req *pb.MachineAlertOverride,
) (*pb.MachineAlertOverride, error) {
	members, err := s.cluster.Members(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "list machines: %v", err)
	}
	var m *Member
	for i := range members {
		if members[i].ID == req.Machine || members[i].Name == req.Machine {
			m = &members[i]
			break
		}
	}
	if m == nil {
		return nil, status.Errorf(codes.NotFound, "no machine named %q", req.Machine)
	}
	o := &pb.MachineAlertOverride{Machine: m.Name, MachineId: m.ID, MachineName: m.Name, Cpu: req.Cpu,
		Memory: req.Memory, Disk: req.Disk}
	key := machineOverridePrefix + m.ID
	if emptyMachineOverride(o) {
		if err := s.settings.s.Delete(ctx, key, store.KeyspaceDeleteOptions{}); err != nil {
			return nil, status.Errorf(codes.Internal, "remove override: %v", err)
		}
		return o, nil
	}
	for _, err := range []error{validateThreshold(RuleCPU, o.Cpu), validateThreshold(RuleMemory, o.Memory),
		validateDisk(o.Disk)} {
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
	}
	if err := s.settings.save(ctx, key, o); err != nil {
		return nil, status.Errorf(codes.Internal, "store override: %v", err)
	}
	return o, nil
}

func (s *Server) SetServiceOverride(ctx context.Context, req *pb.ServiceAlertOverride,
) (*pb.ServiceAlertOverride, error) {
	if req.Service == "" || strings.ContainsAny(req.Service, "/ ") {
		return nil, status.Error(codes.InvalidArgument, "a service name is required")
	}
	o := proto.Clone(req).(*pb.ServiceAlertOverride)
	key := serviceOverridePrefix + o.Service
	if emptyServiceOverride(o) {
		if err := s.settings.s.Delete(ctx, key, store.KeyspaceDeleteOptions{}); err != nil {
			return nil, status.Errorf(codes.Internal, "remove override: %v", err)
		}
		return o, nil
	}
	for _, err := range []error{validateRestartLoop(o.RestartLoop), validateRule(RuleContainerDown, o.ContainerDown),
		validateRule(RuleServiceDegraded, o.ServiceDegraded)} {
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
	}
	if err := s.settings.save(ctx, key, o); err != nil {
		return nil, status.Errorf(codes.Internal, "store override: %v", err)
	}
	return o, nil
}

func (s *Server) ListChannels(ctx context.Context, _ *emptypb.Empty) (*pb.ListAlertChannelsResponse, error) {
	channels, err := s.settings.channels(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read channels: %v", err)
	}
	out := sortedChannels(channels)
	for i, c := range out {
		out[i] = redactChannel(c)
	}
	return &pb.ListAlertChannelsResponse{Channels: out}, nil
}

// storedChannel returns the stored channel named name, or nil.
func (s *Server) storedChannel(ctx context.Context, name string) *pb.AlertChannel {
	c := &pb.AlertChannel{}
	if err := s.settings.load(ctx, channelPrefix+name, c); err != nil || c.Name == "" {
		return nil
	}
	return c
}

func (s *Server) PutChannel(ctx context.Context, req *pb.AlertChannel) (*pb.AlertChannel, error) {
	keepSecret(req, s.storedChannel(ctx, req.Name))
	if err := validateChannel(req); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := s.settings.save(ctx, channelPrefix+req.Name, req); err != nil {
		return nil, status.Errorf(codes.Internal, "store channel: %v", err)
	}
	return redactChannel(req), nil
}

func (s *Server) RemoveChannel(ctx context.Context, req *pb.RemoveAlertChannelRequest) (*emptypb.Empty, error) {
	if !channelName.MatchString(req.Name) {
		return nil, status.Error(codes.InvalidArgument, "a channel name is required")
	}
	if _, err := s.settings.s.Get(ctx, channelPrefix+req.Name); errors.Is(err, store.ErrKeyNotFound) {
		return nil, status.Errorf(codes.NotFound, "no channel named %q", req.Name)
	}
	if err := s.settings.s.Delete(ctx, channelPrefix+req.Name, store.KeyspaceDeleteOptions{}); err != nil {
		return nil, status.Errorf(codes.Internal, "remove channel: %v", err)
	}
	return &emptypb.Empty{}, nil
}

func (s *Server) TestChannel(ctx context.Context, req *pb.AlertChannel) (*emptypb.Empty, error) {
	keepSecret(req, s.storedChannel(ctx, req.Name))
	if err := validateChannel(req); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	cluster := ""
	if st, err := s.settings.get(ctx); err == nil {
		cluster = st.ClusterName
	}
	name := s.machineID()
	if members, err := s.cluster.Members(ctx); err == nil {
		name = memberName(members, name)
	}
	if err := s.sender.send(ctx, req, testMessage(cluster, name, s.now())); err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "the test notification failed: %v", err)
	}
	return &emptypb.Empty{}, nil
}

func (s *Server) ListAlerts(ctx context.Context, req *pb.ListAlertsRequest) (*pb.ListAlertsResponse, error) {
	recs, err := s.settings.alerts(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read alerts: %v", err)
	}
	out := make([]*pb.Alert, 0, len(recs))
	for _, r := range recs {
		if !req.FiringOnly || r.alert.State == pb.Alert_ALERT_FIRING {
			out = append(out, r.alert)
		}
	}
	sortAlerts(out)
	limit := int(req.Limit)
	if limit <= 0 {
		limit = defaultAlertListLength
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return &pb.ListAlertsResponse{Alerts: out}, nil
}

func (s *Server) RaiseAlert(ctx context.Context, req *pb.RaiseAlertRequest) (*pb.Alert, error) {
	if req.Rule != RuleDeployFailed && req.Rule != RuleBuildFailed {
		return nil, status.Error(codes.InvalidArgument, "rule must be deploy_failed or build_failed")
	}
	if strings.TrimSpace(req.Summary) == "" || len(req.Summary) > 1000 {
		return nil, status.Error(codes.InvalidArgument, "a summary of at most 1000 characters is required")
	}
	subject := condition{service: req.Service}
	if req.Machine != "" {
		members, err := s.cluster.Members(ctx)
		if err != nil {
			return nil, status.Errorf(codes.Unavailable, "list machines: %v", err)
		}
		for _, m := range members {
			if m.ID == req.Machine || m.Name == req.Machine {
				subject.machineID, subject.machineName = m.ID, m.Name
			}
		}
		if subject.machineID == "" {
			return nil, status.Errorf(codes.NotFound, "no machine named %q", req.Machine)
		}
	}
	key := req.Service
	if subject.machineID != "" {
		key = strings.Trim(subject.machineID+":"+key, ":")
	}
	a, err := s.Raise(ctx, req.Rule, pb.AlertSeverity_ALERT_WARNING, strings.TrimSpace(req.Summary), key, subject)
	if err != nil {
		if _, ok := status.FromError(err); ok {
			return nil, err
		}
		return nil, status.Errorf(codes.Internal, "raise alert: %v", err)
	}
	if a == nil {
		// The rule is off: nothing is recorded.
		return &pb.Alert{Rule: req.Rule, Summary: req.Summary}, nil
	}
	return a, nil
}
