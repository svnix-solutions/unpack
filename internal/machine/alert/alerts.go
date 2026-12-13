package alert

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/machine/store"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// historyRetention is how long alerts that ended are kept.
const historyRetention = 30 * 24 * time.Hour

// record is an alert and its key in the cluster store. Each time an alert starts it gets a new record, so the history
// keeps every time it fired.
type record struct {
	key   string
	alert *pb.Alert
}

// alertKey is a new record's key: the alert's ID, then when it started, so an ID can fire again later.
func alertKey(a *pb.Alert) string {
	return alertPrefix + a.Id + "/" + strconv.FormatInt(a.Started.AsTime().UnixNano(), 10)
}

func (s settings) alerts(ctx context.Context) ([]record, error) {
	recs, err := s.s.List(ctx, alertPrefix, store.KeyspaceListOptions{})
	if err != nil {
		return nil, err
	}
	out := make([]record, 0, len(recs))
	for _, r := range recs {
		a := &pb.Alert{}
		if protojson.Unmarshal(r.Value, a) == nil {
			out = append(out, record{key: r.Key, alert: a})
		}
	}
	return out, nil
}

func (s settings) putAlert(ctx context.Context, r record) error {
	return s.save(ctx, r.key, r.alert)
}

// sortAlerts puts firing alerts first, then the rest, newest first.
func sortAlerts(alerts []*pb.Alert) {
	slices.SortFunc(alerts, func(a, b *pb.Alert) int {
		af, bf := a.State == pb.Alert_ALERT_FIRING, b.State == pb.Alert_ALERT_FIRING
		if af != bf {
			if af {
				return -1
			}
			return 1
		}
		return b.Started.AsTime().Compare(a.Started.AsTime())
	})
}

// condition is something wrong that a rule found: an alert, if it lasts long enough.
type condition struct {
	id       string
	rule     string
	severity pb.AlertSeverity
	summary  string
	for_     time.Duration

	machineID, machineName, service, container, filesystem string
}

// channelWants reports whether a channel gets alerts of a severity.
func channelWants(c *pb.AlertChannel, sev pb.AlertSeverity) bool {
	return sev >= c.MinSeverity
}

func sortedChannels(channels map[string]*pb.AlertChannel) []*pb.AlertChannel {
	out := make([]*pb.AlertChannel, 0, len(channels))
	for _, c := range channels {
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b *pb.AlertChannel) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func newNotification(channel string, kind pb.AlertNotification_Kind, now time.Time) *pb.AlertNotification {
	ts := timestamppb.New(now)
	return &pb.AlertNotification{Channel: channel, Kind: kind, Created: ts, NextAttempt: ts}
}

// fire starts an alert for a condition, with a notification to every channel that wants it.
func fire(c condition, state pb.Alert_State, owner string, channels map[string]*pb.AlertChannel,
	now time.Time,
) record {
	a := &pb.Alert{
		Id: c.id, Rule: c.rule, Severity: c.severity, State: state, Summary: c.summary,
		MachineId: c.machineID, MachineName: c.machineName, Service: c.service, Container: c.container,
		Filesystem: c.filesystem, Started: timestamppb.New(now), OwnerMachineId: owner,
	}
	for _, ch := range sortedChannels(channels) {
		if channelWants(ch, c.severity) {
			a.Notifications = append(a.Notifications, newNotification(ch.Name, pb.AlertNotification_NOTIFY_FIRING, now))
		}
	}
	return record{key: alertKey(a), alert: a}
}

// escalate makes a firing alert critical, and tells the channels that want critical alerts.
func escalate(r record, c condition, owner string, channels map[string]*pb.AlertChannel, now time.Time) {
	a := r.alert
	a.Severity, a.Summary, a.OwnerMachineId = c.severity, c.summary, owner
	for _, ch := range sortedChannels(channels) {
		if channelWants(ch, c.severity) {
			a.Notifications = append(a.Notifications,
				newNotification(ch.Name, pb.AlertNotification_NOTIFY_ESCALATED, now))
		}
	}
}

// resolve ends a firing alert, and tells the channels that were told it started.
func resolve(r record, owner string, channels map[string]*pb.AlertChannel, now time.Time) {
	a := r.alert
	a.State, a.Resolved, a.OwnerMachineId = pb.Alert_ALERT_RESOLVED, timestamppb.New(now), owner
	told := map[string]bool{}
	for _, n := range a.Notifications {
		if n.Kind != pb.AlertNotification_NOTIFY_RESOLVED && n.Status != pb.AlertNotification_DELIVERY_FAILED {
			told[n.Channel] = true
		}
	}
	for _, ch := range sortedChannels(channels) {
		if told[ch.Name] {
			a.Notifications = append(a.Notifications,
				newNotification(ch.Name, pb.AlertNotification_NOTIFY_RESOLVED, now))
		}
	}
}

// eventID is a unique ID for an event: its rule and subject, then the time.
func eventID(rule, subject string, now time.Time) string {
	id := rule
	if subject != "" {
		id += ":" + subject
	}
	return fmt.Sprintf("%s:%d", id, now.UnixNano())
}

func hasPending(a *pb.Alert) bool {
	for _, n := range a.Notifications {
		if n.Status == pb.AlertNotification_DELIVERY_PENDING {
			return true
		}
	}
	return false
}

// ended is when an alert stopped mattering: when it resolved, or when an event happened. Zero while it's firing.
func ended(a *pb.Alert) time.Time {
	switch a.State {
	case pb.Alert_ALERT_RESOLVED:
		return a.Resolved.AsTime()
	case pb.Alert_ALERT_EVENT:
		return a.Started.AsTime()
	}
	return time.Time{}
}
