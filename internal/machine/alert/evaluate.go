package alert

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/machine/stats"
	"github.com/svnix-solutions/unpack/pkg/api"
)

// metricsMaxAge is how old the latest metrics sample may be for the resource rules to use it.
const metricsMaxAge = time.Minute

// Member is a cluster machine as this machine sees it.
type Member struct {
	ID   string
	Name string
	// Up is true for a machine this one can reach, false for a suspect or down one.
	Up   bool
	Down bool
}

// Container is a container on a cluster machine, from the cluster store.
type Container struct {
	MachineID string
	Container api.ServiceContainer
}

// inputs are what one check of the rules looks at. A nil slice means it couldn't be read, so the rules that need it
// leave their alerts as they are.
type inputs struct {
	now      time.Time
	me       string
	members  []Member
	leader   bool
	metrics  *stats.Snapshot
	local    []Container
	all      []Container
	settings *pb.AlertSettings
	machines map[string]*pb.MachineAlertOverride
	services map[string]*pb.ServiceAlertOverride
	// certs are the certificates Caddy can serve, read by the leader only.
	certs []Certificate
}

// scope is a set of rules a check evaluated, and which alerts of those rules it's responsible for: a firing alert in
// scope whose condition is gone resolves.
type scope struct {
	rules map[string]bool
	// machineID limits the scope to alerts about one machine. Empty takes every alert of the rules.
	machineID string
}

func (s scope) covers(a *pb.Alert) bool {
	return s.rules[a.Rule] && (s.machineID == "" || a.MachineId == s.machineID)
}

// evaluator remembers what the rules saw between checks: when each condition started, and containers' restarts.
type evaluator struct {
	pending  map[string]time.Time
	restarts map[string][]restartObs
}

type restartObs struct {
	at    time.Time
	count int
}

func newEvaluator() *evaluator {
	return &evaluator{pending: map[string]time.Time{}, restarts: map[string][]restartObs{}}
}

// conditions runs the rules over in and returns what's wrong, and the scopes it covered.
func (e *evaluator) conditions(in inputs) ([]condition, []scope) {
	var conds []condition
	var scopes []scope
	me := in.me
	name := memberName(in.members, me)

	if in.metrics != nil && in.now.Sub(in.metrics.Time) <= metricsMaxAge {
		ov := in.machines[me]
		conds = append(conds, resourceConditions(in.metrics, me, name, in.settings, ov)...)
		scopes = append(scopes, scope{rules: map[string]bool{RuleCPU: true, RuleMemory: true, RuleDisk: true},
			machineID: me})
	}
	if in.local != nil {
		conds = append(conds, e.containerConditions(in, name)...)
		scopes = append(scopes, scope{rules: map[string]bool{RuleContainerDown: true, RuleRestartLoop: true},
			machineID: me})
	}
	if in.leader && in.members != nil {
		conds = append(conds, machineDownConditions(in.members, in.settings.MachineDown)...)
		scopes = append(scopes, scope{rules: map[string]bool{RuleMachineDown: true}})
	}
	if in.leader && in.all != nil {
		conds = append(conds, serviceConditions(in.all, in.settings.ServiceDegraded, in.services)...)
		scopes = append(scopes, scope{rules: map[string]bool{RuleServiceDegraded: true}})
	}
	if in.leader && in.all != nil && in.certs != nil {
		conds = append(conds, certConditions(in.all, in.certs, in.settings.CertificateExpiry, in.now)...)
		scopes = append(scopes, scope{rules: map[string]bool{RuleCertExpiry: true}})
	}
	return conds, scopes
}

func memberName(members []Member, id string) string {
	for _, m := range members {
		if m.ID == id {
			return m.Name
		}
	}
	return id
}

// leaderOf is the up machine with the lowest ID: the one that checks the cluster-wide rules.
func leaderOf(members []Member) string {
	leader := ""
	for _, m := range members {
		if m.Up && (leader == "" || m.ID < leader) {
			leader = m.ID
		}
	}
	return leader
}

func resourceConditions(snap *stats.Snapshot, machineID, machineName string, s *pb.AlertSettings,
	ov *pb.MachineAlertOverride,
) []condition {
	cpu, mem, disk := s.Cpu, s.Memory, s.Disk
	if ov != nil {
		cpu, mem, disk = or(ov.Cpu, cpu), or(ov.Memory, mem), or(ov.Disk, disk)
	}
	var conds []condition
	for _, smp := range snap.Samples {
		v := smp.Entity
		switch v.Kind {
		case stats.KindMachine:
			if cpu.GetEnabled() {
				if used, n := smp.Values[stats.CPUUsed], smp.Values[stats.CPUCount]; n > 0 {
					if pct := used / n * 100; pct >= cpu.Percent {
						conds = append(conds, condition{
							id: RuleCPU + ":" + machineID, rule: RuleCPU, severity: pb.AlertSeverity_ALERT_WARNING,
							for_: forDuration(cpu.ForSeconds), machineID: machineID, machineName: machineName,
							summary: fmt.Sprintf("CPU on %s is at %s (limit %s for %s)", machineName, percent(pct),
								percent(cpu.Percent), duration(cpu.ForSeconds)),
						})
					}
				}
			}
			if mem.GetEnabled() {
				if total := smp.Values[stats.MemTotal]; total > 0 {
					if pct := (total - smp.Values[stats.MemAvailable]) / total * 100; pct >= mem.Percent {
						conds = append(conds, condition{
							id: RuleMemory + ":" + machineID, rule: RuleMemory,
							severity: pb.AlertSeverity_ALERT_WARNING, for_: forDuration(mem.ForSeconds),
							machineID: machineID, machineName: machineName,
							summary: fmt.Sprintf("Memory on %s is at %s (limit %s for %s)", machineName,
								percent(pct), percent(mem.Percent), duration(mem.ForSeconds)),
						})
					}
				}
			}
		case stats.KindFilesystem:
			if !disk.GetEnabled() {
				continue
			}
			// Like df: the space ordinary users can't have, as a share of what they could.
			used, avail := smp.Values[stats.FSUsed], smp.Values[stats.FSAvail]
			if used+avail <= 0 {
				continue
			}
			pct := used / (used + avail) * 100
			sev, limit := pb.AlertSeverity_ALERT_SEVERITY_UNSPECIFIED, 0.0
			switch {
			case pct >= disk.CriticalPercent:
				sev, limit = pb.AlertSeverity_ALERT_CRITICAL, disk.CriticalPercent
			case pct >= disk.WarningPercent:
				sev, limit = pb.AlertSeverity_ALERT_WARNING, disk.WarningPercent
			default:
				continue
			}
			conds = append(conds, condition{
				id: RuleDisk + ":" + machineID + ":" + v.Name, rule: RuleDisk, severity: sev,
				machineID: machineID, machineName: machineName, filesystem: v.Name,
				summary: fmt.Sprintf("Disk %s on %s is %s full (limit %s)", v.Name, machineName, percent(pct),
					percent(limit)),
			})
		}
	}
	return conds
}

// containerConditions finds this machine's containers that are down or restarting over and over.
func (e *evaluator) containerConditions(in inputs, machineName string) []condition {
	var conds []condition
	seen := map[string]bool{}
	for _, c := range in.local {
		ctr := c.Container
		if ctr.ContainerJSONBase == nil || ctr.State == nil || ctr.Config == nil || ctr.IsHook() {
			continue
		}
		seen[ctr.ID] = true
		svc := ctr.ServiceName()
		down, loop := in.settings.ContainerDown, in.settings.RestartLoop
		if ov := in.services[svc]; ov != nil {
			down, loop = or(ov.ContainerDown, down), or(ov.RestartLoop, loop)
		}
		name := strings.TrimPrefix(ctr.Name, "/")
		of := ""
		if svc != "" {
			of = " of " + svc
		}

		restarts := e.observeRestarts(ctr.ID, ctr.RestartCount, in.now, loop)
		if loop.GetEnabled() && restarts >= int(loop.Restarts) {
			conds = append(conds, condition{
				id: RuleRestartLoop + ":" + ctr.ID, rule: RuleRestartLoop, severity: pb.AlertSeverity_ALERT_WARNING,
				machineID: in.me, machineName: machineName, service: svc, container: name,
				summary: fmt.Sprintf("Container %s%s on %s restarted %d times in %s", name, of, machineName,
					restarts, duration(loop.WindowSeconds)),
			})
		}

		if !down.GetEnabled() {
			continue
		}
		problem := ""
		switch {
		case !ctr.State.Running || ctr.State.Restarting:
			problem = "is " + ctr.State.Status
		case ctr.State.Health != nil && ctr.State.Health.Status == "unhealthy":
			problem = "fails its health check"
		}
		if problem != "" {
			conds = append(conds, condition{
				id: RuleContainerDown + ":" + ctr.ID, rule: RuleContainerDown,
				severity: pb.AlertSeverity_ALERT_WARNING, for_: forDuration(down.ForSeconds),
				machineID: in.me, machineName: machineName, service: svc, container: name,
				summary: fmt.Sprintf("Container %s%s on %s %s", name, of, machineName, problem),
			})
		}
	}
	for id := range e.restarts {
		if !seen[id] {
			delete(e.restarts, id)
		}
	}
	return conds
}

// observeRestarts records a container's restart count and returns how many times it restarted within the rule's
// window, as far as this machine has seen.
func (e *evaluator) observeRestarts(id string, count int, now time.Time, rule *pb.RestartLoopRule) int {
	window := 10 * time.Minute
	if rule != nil && rule.WindowSeconds > 0 {
		window = forDuration(rule.WindowSeconds)
	}
	obs := append(e.restarts[id], restartObs{at: now, count: count})
	// Keep the newest observation older than the window as the baseline, and everything since.
	start := 0
	for i := range obs {
		if now.Sub(obs[i].at) > window {
			start = i
		}
	}
	obs = obs[start:]
	e.restarts[id] = obs
	if n := count - obs[0].count; n > 0 {
		return n
	}
	return 0
}

func machineDownConditions(members []Member, rule *pb.AlertRule) []condition {
	if !rule.GetEnabled() {
		return nil
	}
	var conds []condition
	for _, m := range members {
		if m.Down {
			conds = append(conds, condition{
				id: RuleMachineDown + ":" + m.ID, rule: RuleMachineDown, severity: pb.AlertSeverity_ALERT_CRITICAL,
				for_: forDuration(rule.ForSeconds), machineID: m.ID, machineName: m.Name,
				summary: fmt.Sprintf("Machine %s is down: the other machines can't reach it", m.Name),
			})
		}
	}
	return conds
}

func serviceConditions(all []Container, rule *pb.AlertRule, overrides map[string]*pb.ServiceAlertOverride,
) []condition {
	type count struct{ running, total int }
	counts := map[string]*count{}
	var order []string
	for _, c := range all {
		ctr := c.Container
		if ctr.ContainerJSONBase == nil || ctr.State == nil || ctr.Config == nil || ctr.IsHook() {
			continue
		}
		svc := ctr.ServiceName()
		if svc == "" {
			continue
		}
		n := counts[svc]
		if n == nil {
			n = &count{}
			counts[svc] = n
			order = append(order, svc)
		}
		n.total++
		if ctr.State.Running && !ctr.State.Restarting {
			n.running++
		}
	}
	var conds []condition
	for _, svc := range order {
		r := rule
		if ov := overrides[svc]; ov != nil {
			r = or(ov.ServiceDegraded, r)
		}
		n := counts[svc]
		if !r.GetEnabled() || n.running >= n.total {
			continue
		}
		sev := pb.AlertSeverity_ALERT_WARNING
		if n.running == 0 {
			sev = pb.AlertSeverity_ALERT_CRITICAL
		}
		conds = append(conds, condition{
			id: RuleServiceDegraded + ":" + svc, rule: RuleServiceDegraded, severity: sev,
			for_: forDuration(r.ForSeconds), service: svc,
			summary: fmt.Sprintf("Service %s has %d of %d containers running", svc, n.running, n.total),
		})
	}
	return conds
}

// change is a record that a check changed and has to be stored.
type change = record

// apply turns the conditions into alerts: it fires the ones that lasted long enough, escalates the ones that got
// worse, and resolves firing alerts in the scopes whose conditions are gone.
func (e *evaluator) apply(conds []condition, scopes []scope, firing map[string]record,
	channels map[string]*pb.AlertChannel, me string, now time.Time,
) []change {
	var changes []change
	active := map[string]bool{}
	for _, c := range conds {
		active[c.id] = true
		if r, ok := firing[c.id]; ok {
			delete(e.pending, c.id)
			if c.severity > r.alert.Severity {
				escalate(r, c, me, channels, now)
				changes = append(changes, r)
			}
			continue
		}
		since, ok := e.pending[c.id]
		if !ok {
			since = now
			e.pending[c.id] = now
		}
		if now.Sub(since) >= c.for_ {
			delete(e.pending, c.id)
			changes = append(changes, fire(c, pb.Alert_ALERT_FIRING, me, channels, now))
		}
	}
	for id := range e.pending {
		if !active[id] {
			delete(e.pending, id)
		}
	}
	for id, r := range firing {
		if active[id] {
			continue
		}
		for _, s := range scopes {
			if s.covers(r.alert) {
				resolve(r, me, channels, now)
				changes = append(changes, r)
				break
			}
		}
	}
	return changes
}

// or is the override when it's set, else the cluster's rule.
func or[T any](override, rule *T) *T {
	if override != nil {
		return override
	}
	return rule
}

func percent(v float64) string {
	return fmt.Sprintf("%.0f%%", math.Floor(v))
}

func duration(seconds int64) string {
	d := forDuration(seconds)
	switch {
	case d == 0:
		return "0s"
	case d%time.Hour == 0:
		return fmt.Sprintf("%dh", d/time.Hour)
	case d%time.Minute == 0:
		return fmt.Sprintf("%dm", d/time.Minute)
	}
	return d.String()
}
