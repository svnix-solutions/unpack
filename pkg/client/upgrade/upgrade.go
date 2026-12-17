// Package upgrade upgrades the machines' unpackd: it lists their versions and the newer releases, upgrades one
// machine and waits for it, and upgrades all of them one at a time.
package upgrade

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Masterminds/semver"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/pkg/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// DefaultTimeout is how long Upgrade waits for a machine's upgrade to finish once it started restarting.
const DefaultTimeout = 5 * time.Minute

// pollEvery is how often Wait asks a machine for its upgrade's status.
var pollEvery = 2 * time.Second

// Client is what upgrading needs from the cluster client.
type Client interface {
	ListMachines(ctx context.Context, filter *api.MachineFilter) (api.MachineMembersList, error)
	ConnectedMachine(ctx context.Context) (*pb.MachineInfo, error)
	ListReleases(ctx context.Context, machineID string) (*pb.ListReleasesResponse, error)
	UpgradeDaemon(ctx context.Context, machineID, version string) (*pb.UpgradeStatus, error)
	UpgradeStatus(ctx context.Context, machineID string) (*pb.UpgradeStatus, error)
}

// Machine is a machine's unpackd and the releases it can upgrade to.
type Machine struct {
	ID, Name string
	Version  string
	Up       bool
	// Connected is the machine the client reaches the cluster through.
	Connected  bool
	CanUpgrade bool
	// Reason says why the machine can't upgrade: it's down, can't upgrade itself, or couldn't list the releases.
	Reason string
	// Releases are the releases newer than Version, newest first.
	Releases []*pb.Release
}

// Machines returns the machines, sorted by name, with their versions and the releases newer than them. Each machine
// lists the releases itself, as it downloads them.
func Machines(ctx context.Context, cli Client) ([]Machine, error) {
	members, err := cli.ListMachines(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("list machines: %w", err)
	}
	var connectedID string
	if info, err := cli.ConnectedMachine(ctx); err == nil {
		connectedID = info.Id
	}

	out := make([]Machine, len(members))
	var wg sync.WaitGroup
	for i, mm := range members {
		m := Machine{
			ID:        mm.Machine.Id,
			Name:      mm.Machine.Name,
			Version:   mm.Machine.DaemonVersion,
			Up:        mm.State != pb.MachineMember_DOWN,
			Connected: mm.Machine.Id == connectedID,
		}
		if !m.Up {
			m.Reason = m.Name + " is down"
			out[i] = m
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := cli.ListReleases(ctx, m.ID)
			switch {
			case status.Code(err) == codes.Unimplemented:
				m.Reason = fmt.Sprintf("unpackd %s on %s can't upgrade itself: upgrade it with the install script",
					m.Version, m.Name)
			case err != nil:
				m.Reason = fmt.Sprintf("%s couldn't list the releases: %s", m.Name, status.Convert(err).Message())
			default:
				m.Version = resp.Version
				m.Releases = resp.Releases
				m.CanUpgrade = resp.CanUpgrade
				m.Reason = resp.Reason
			}
			out[i] = m
		}()
	}
	wg.Wait()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Upgrade upgrades a machine's unpackd to version, or to the newest release when version is empty, and waits for
// the machine to finish: the new unpackd running, or the old one back. It returns the final status, and an error if
// the upgrade failed.
func Upgrade(ctx context.Context, cli Client, machineID, version string, timeout time.Duration) (
	*pb.UpgradeStatus, error,
) {
	st, err := cli.UpgradeDaemon(ctx, machineID, version)
	if err != nil {
		return nil, errors.New(status.Convert(err).Message())
	}
	if st.State == pb.UpgradeStatus_FAILED {
		return st, errors.New(st.Error)
	}
	return Wait(ctx, cli, machineID, st, timeout)
}

// Wait waits for the upgrade that started as started to finish on a machine. The machine's unpackd restarts on the
// way, so errors reaching it are retried until timeout.
func Wait(ctx context.Context, cli Client, machineID string, started *pb.UpgradeStatus, timeout time.Duration) (
	*pb.UpgradeStatus, error,
) {
	if timeout == 0 {
		timeout = DefaultTimeout
	}
	deadline := time.Now().Add(timeout)
	var last error
	for {
		st, err := cli.UpgradeStatus(ctx, machineID)
		switch {
		case err != nil:
			last = errors.New(status.Convert(err).Message())
		case st.ToVersion != started.ToVersion || !proto.Equal(st.StartedAt, started.StartedAt):
			last = errors.New("the machine reports another upgrade")
		case st.State == pb.UpgradeStatus_SUCCEEDED:
			return st, nil
		case st.State == pb.UpgradeStatus_FAILED:
			return st, errors.New(st.Error)
		default:
			last = nil
		}
		if time.Now().After(deadline) {
			if last != nil {
				return st, fmt.Errorf("the upgrade didn't finish within %s: %w", timeout, last)
			}
			return st, fmt.Errorf("the upgrade didn't finish within %s", timeout)
		}
		select {
		case <-ctx.Done():
			return st, ctx.Err()
		case <-time.After(pollEvery):
		}
	}
}

// Step is a machine in an upgrade of all of them: upgraded to the plan's version, or skipped with a reason.
type Step struct {
	Machine Machine
	// Skip says why the machine isn't upgraded. Empty means it is.
	Skip string
}

// Plan is an upgrade of all the machines to one version.
type Plan struct {
	Version string
	// Steps are every machine: the ones that upgrade in the order they upgrade, the connected machine last, as
	// upgrading it interrupts the client's connection; then the skipped ones.
	Steps []Step
}

// PlanAll plans upgrading the machines to version, or, when version is empty, to the newest release any machine that
// can upgrade knows of. Machines that are down, can't upgrade or already run that version or a newer one are skipped.
func PlanAll(machines []Machine, version string) (Plan, error) {
	var to *semver.Version
	if version != "" {
		v, err := semver.NewVersion(version)
		if err != nil {
			return Plan{}, fmt.Errorf("%q isn't a version", version)
		}
		to = v
	} else {
		for _, m := range machines {
			if !m.Up || !m.CanUpgrade {
				continue
			}
			for _, r := range m.Releases {
				if v, err := semver.NewVersion(r.Version); err == nil && (to == nil || v.GreaterThan(to)) {
					to = v
				}
			}
		}
		if to == nil {
			return Plan{}, errors.New("every machine that can upgrade already runs the newest release")
		}
	}

	p := Plan{Version: to.String()}
	var upgrade, skip []Step
	for _, m := range machines {
		s := Step{Machine: m}
		switch {
		case !m.Up || !m.CanUpgrade:
			s.Skip = m.Reason
		default:
			if v, err := semver.NewVersion(m.Version); err == nil && v.Equal(to) {
				s.Skip = fmt.Sprintf("%s already runs %s", m.Name, m.Version)
			} else if err == nil && v.GreaterThan(to) {
				s.Skip = fmt.Sprintf("%s runs %s: upgrades only go to newer versions, not back to %s", m.Name, m.Version, to)
			}
		}
		if s.Skip != "" {
			skip = append(skip, s)
		} else {
			upgrade = append(upgrade, s)
		}
	}
	sort.SliceStable(upgrade, func(i, j int) bool { return !upgrade[i].Machine.Connected && upgrade[j].Machine.Connected })
	p.Steps = append(upgrade, skip...)
	return p, nil
}

// Upgrades returns the steps that upgrade a machine.
func (p Plan) Upgrades() []Step {
	var out []Step
	for _, s := range p.Steps {
		if s.Skip == "" {
			out = append(out, s)
		}
	}
	return out
}

// Event reports a machine's upgrade during RunAll: Status is nil when it starts, and set when it's done.
type Event struct {
	Machine Machine
	Status  *pb.UpgradeStatus
	Err     error
}

// RunAll upgrades the plan's machines one at a time, each once the one before is back. It stops at the first
// failure, as the machines after it would likely fail the same way.
func (p Plan) RunAll(ctx context.Context, cli Client, timeout time.Duration, report func(Event)) error {
	if report == nil {
		report = func(Event) {}
	}
	steps := p.Upgrades()
	for i, s := range steps {
		report(Event{Machine: s.Machine})
		st, err := Upgrade(ctx, cli, s.Machine.ID, p.Version, timeout)
		report(Event{Machine: s.Machine, Status: st, Err: err})
		if err != nil {
			err = fmt.Errorf("upgrading %s failed: %w", s.Machine.Name, err)
			if rest := steps[i+1:]; len(rest) > 0 {
				names := make([]string, len(rest))
				for j, r := range rest {
					names[j] = r.Machine.Name
				}
				err = fmt.Errorf("%w. Not upgraded: %s", err, strings.Join(names, ", "))
			}
			return err
		}
	}
	return nil
}
