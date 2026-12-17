// Package drain takes containers and jobs off a machine before maintenance, and brings the machine back after.
//
// Draining a machine marks it in the cluster store first, so deploys place nothing new on it, then plans what to do
// with what's there:
//   - replicated services' containers move to other machines;
//   - jobs pinned to the machine move to other machines;
//   - global services keep their containers there;
//   - services and jobs that can't move, such as ones with a volume on the machine, are pinned. The drain either stops
//     them (pinned services' containers there are stopped, pinned jobs are paused) or is cancelled.
//
// Resuming starts what the drain stopped, unpauses what it paused, and makes the machine active again. Nothing moves
// back on its own: the next deploy spreads containers again.
package drain

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/volume"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/pkg/api"
	"github.com/svnix-solutions/unpack/pkg/client/deploy"
	"github.com/svnix-solutions/unpack/pkg/client/deploy/scheduler"
	"github.com/svnix-solutions/unpack/pkg/client/operation"
)

// MemoryWarnRatio is the share of a machine's memory above which a drain plan warns.
const MemoryWarnRatio = 0.9

// Client is what draining needs from the cluster.
type Client interface {
	deploy.Client
	ListServices(ctx context.Context) ([]api.Service, error)
	ListJobs(ctx context.Context) ([]api.Job, error)
	PutJob(ctx context.Context, j api.Job) (api.Job, error)
	PauseJob(ctx context.Context, name string, paused bool) (api.Job, error)
	CurrentMetrics(ctx context.Context, machines []string) ([]*pb.MachineCurrentMetrics, error)
	PutMachineDrain(ctx context.Context, d *pb.MachineDrain) (*pb.MachineDrain, error)
	RemoveMachineDrain(ctx context.Context, machineID string) error
}

// Plan is what draining a machine does. Start makes one, Execute carries it out.
type Plan struct {
	Machine *pb.MachineInfo
	// Since is when the machine started draining.
	Since time.Time
	// Moves are the replicated services whose containers on the machine move to other machines: each plan runs
	// their new containers, then removes the ones on the machine.
	Moves []deploy.ServicePlan
	// Stays are the global services that keep their containers on the machine.
	Stays []Service
	// Pinned are the services whose containers on the machine can't move.
	Pinned []PinnedService
	// Jobs are the jobs that move to other machines.
	Jobs []JobMove
	// PinnedJobs are the jobs that can't move.
	PinnedJobs []PinnedJob
	// Warnings are about the other machines' capacity.
	Warnings []string
	// AlreadyDraining is set when the machine was draining before Start: cancelling leaves it draining.
	AlreadyDraining bool

	drain *pb.MachineDrain
}

type Service struct {
	ID   string
	Name string
}

// PinnedService is a service with containers on the draining machine that can't move.
type PinnedService struct {
	Service
	// Containers are the IDs of its running containers on the machine: the ones stopping it stops.
	Containers []string
	Reason     string
}

// JobMove is a job that moves to another machine.
type JobMove struct {
	Job         api.Job
	MachineID   string
	MachineName string
}

// PinnedJob is a job that can't move. Draining with stopped pinned services pauses it.
type PinnedJob struct {
	Name   string
	Reason string
}

// ErrPinned is returned by Execute when services or jobs can't move and stopping them wasn't chosen.
var ErrPinned = errors.New("some services or jobs can't move off the machine")

// Start marks the machine as draining and plans the drain. A machine that's already draining keeps its record: what
// an earlier drain stopped stays stopped. The machine must be up.
func Start(ctx context.Context, cli Client, nameOrID string) (*Plan, error) {
	members, err := cli.ListMachines(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("list machines: %w", err)
	}
	member := members.FindByNameOrID(nameOrID)
	if member == nil {
		return nil, fmt.Errorf("machine '%s': %w", nameOrID, api.ErrNotFound)
	}
	if member.State == pb.MachineMember_DOWN {
		return nil, fmt.Errorf("machine '%s' is down: draining moves its containers, so it must be up",
			member.Machine.Name)
	}
	others := 0
	for _, m := range members {
		if m.Machine.Id != member.Machine.Id && m.State != pb.MachineMember_DOWN && m.Drain == nil {
			others++
		}
	}

	already := member.Drain != nil
	req := &pb.MachineDrain{MachineId: member.Machine.Id}
	if already {
		req.StoppedContainers = member.Drain.StoppedContainers
		req.PausedJobs = member.Drain.PausedJobs
	}
	d, err := cli.PutMachineDrain(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("mark machine '%s' as draining: %w", member.Machine.Name, err)
	}

	p := &Plan{Machine: member.Machine, Since: d.Since.AsTime(), drain: d, AlreadyDraining: already}
	state, err := scheduler.InspectClusterState(ctx, cli)
	if err != nil {
		return nil, fmt.Errorf("inspect cluster state: %w", err)
	}
	if err = p.planServices(ctx, cli, state); err != nil {
		return nil, err
	}
	if err = p.planJobs(ctx, cli, state); err != nil {
		return nil, err
	}
	if others == 0 && (len(p.Moves) > 0 || len(p.Jobs) > 0 || len(p.Pinned) > 0 || len(p.PinnedJobs) > 0) {
		p.Warnings = append(p.Warnings, "no other machine is up and active")
	}
	p.Warnings = append(p.Warnings, p.capacityWarnings(ctx, cli, state)...)
	return p, nil
}

func (p *Plan) planServices(ctx context.Context, cli Client, state *scheduler.ClusterState) error {
	services, err := cli.ListServices(ctx)
	if err != nil {
		return fmt.Errorf("list services: %w", err)
	}
	slices.SortFunc(services, func(a, b api.Service) int { return strings.Compare(a.Name, b.Name) })
	strategy := &deploy.RollingStrategy{}
	for _, svc := range services {
		var here []api.MachineServiceContainer
		for _, c := range svc.Containers {
			if c.MachineID == p.Machine.Id {
				here = append(here, c)
			}
		}
		if len(here) == 0 {
			continue
		}
		s := Service{ID: svc.ID, Name: svc.Name}
		if svc.Mode == api.ServiceModeGlobal {
			p.Stays = append(p.Stays, s)
			continue
		}

		var running []string
		for _, c := range here {
			if c.Container.State.Running {
				running = append(running, c.Container.ID)
			}
		}
		spec := svc.Spec()
		plan, err := strategy.Plan(state, &svc, spec)
		if err != nil {
			if len(running) > 0 {
				p.Pinned = append(p.Pinned, PinnedService{Service: s, Containers: running,
					Reason: p.pinnedReason(state, spec, err)})
			}
			continue
		}
		if plan = p.moveOnly(plan); len(plan.Operations) > 0 {
			p.Moves = append(p.Moves, plan)
		}
	}
	return nil
}

// pinnedReason says why a service or job can't leave the machine: its volume is there, or its x-machines allow no
// other machine. Other reasons are the scheduler's error.
func (p *Plan) pinnedReason(state *scheduler.ClusterState, spec api.ServiceSpec, err error) string {
	here, ok := state.Machine(p.Machine.Id)
	if !ok {
		return err.Error()
	}
	var volumes []string
	for _, m := range spec.Container.VolumeMounts {
		v, ok := spec.Volume(m.VolumeName)
		if !ok || v.Type != api.VolumeTypeVolume {
			continue
		}
		name := v.DockerVolumeName()
		onHere, elsewhere := false, false
		for _, machine := range state.Machines {
			if !slices.ContainsFunc(machine.Volumes, func(vol volume.Volume) bool { return vol.Name == name }) {
				continue
			}
			if machine == here {
				onHere = true
			} else if !machine.Draining {
				elsewhere = true
			}
		}
		if onHere && !elsewhere {
			volumes = append(volumes, name)
		}
	}
	switch {
	case len(volumes) == 1:
		return fmt.Sprintf("its volume %s is on this machine", volumes[0])
	case len(volumes) > 1:
		return fmt.Sprintf("its volumes %s are on this machine", strings.Join(volumes, ", "))
	case len(spec.Placement.Machines) > 0:
		return "x-machines allows no other active machine: " + strings.Join(spec.Placement.Machines, ", ")
	}
	return err.Error()
}

// moveOnly keeps the operations that move containers off the machine: new containers elsewhere, and removing the
// ones on the machine. Changes to containers on other machines are left to the next deploy.
func (p *Plan) moveOnly(plan deploy.ServicePlan) deploy.ServicePlan {
	var ops []operation.Operation
	for _, op := range plan.Operations {
		switch o := op.(type) {
		case *operation.RunContainerOperation:
			ops = append(ops, o)
		case *operation.RemoveContainerOperation:
			if o.MachineID == p.Machine.Id {
				ops = append(ops, o)
			}
		}
	}
	plan.Operations = ops
	return plan
}

func (p *Plan) planJobs(ctx context.Context, cli Client, state *scheduler.ClusterState) error {
	jobs, err := cli.ListJobs(ctx)
	if err != nil {
		return fmt.Errorf("list jobs: %w", err)
	}
	perMachine := map[string]int{}
	for _, j := range jobs {
		perMachine[j.MachineID]++
	}
	for _, j := range jobs {
		if j.MachineID != p.Machine.Id {
			continue
		}
		eligible, err := scheduler.NewServiceScheduler(state, j.Spec).EligibleMachines()
		if err != nil {
			p.PinnedJobs = append(p.PinnedJobs, PinnedJob{Name: j.Name, Reason: p.pinnedReason(state, j.Spec, err)})
			continue
		}
		m := slices.MinFunc(eligible, func(a, b *scheduler.Machine) int {
			if c := perMachine[a.Info.Id] - perMachine[b.Info.Id]; c != 0 {
				return c
			}
			return strings.Compare(a.Info.Name, b.Info.Name)
		})
		perMachine[m.Info.Id]++
		p.Jobs = append(p.Jobs, JobMove{Job: j, MachineID: m.Info.Id, MachineName: m.Info.Name})
	}
	return nil
}

// capacityWarnings warns about machines whose memory would go over MemoryWarnRatio with the containers that move to
// them. A moved container is counted at the memory the containers it replaces use now. Machines whose metrics can't
// be read are left out.
func (p *Plan) capacityWarnings(ctx context.Context, cli Client, state *scheduler.ClusterState) []string {
	if len(p.Moves) == 0 {
		return nil
	}
	current, err := cli.CurrentMetrics(ctx, nil)
	if err != nil {
		return []string{"the machines' memory couldn't be read: " + err.Error()}
	}
	used, total := map[string]float64{}, map[string]float64{}
	containerMem := map[string]float64{}
	for _, mm := range current {
		if mm.Metadata == nil || mm.Metadata.Error != "" {
			continue
		}
		id := mm.Metadata.MachineId
		for _, e := range mm.Entities {
			switch e.Entity.GetKind() {
			case pb.MetricsEntity_MACHINE:
				used[id], total[id] = e.Values["mem_used"], e.Values["mem_total"]
			case pb.MetricsEntity_CONTAINER:
				containerMem[e.Entity.Id] = e.Values["mem_used"]
			}
		}
	}

	added := map[string]float64{}
	for _, plan := range p.Moves {
		var mem float64
		var removed, runs int
		for _, op := range plan.Operations {
			if o, ok := op.(*operation.RemoveContainerOperation); ok {
				mem += containerMem[o.Container.ID]
				removed++
			}
		}
		for _, op := range plan.Operations {
			if _, ok := op.(*operation.RunContainerOperation); ok {
				runs++
			}
		}
		if removed == 0 || runs == 0 {
			continue
		}
		each := mem / float64(removed)
		for _, op := range plan.Operations {
			if o, ok := op.(*operation.RunContainerOperation); ok {
				added[o.MachineID] += each
			}
		}
	}

	var out []string
	for _, m := range state.Machines {
		id := m.Info.Id
		if added[id] == 0 || total[id] == 0 {
			continue
		}
		after := used[id] + added[id]
		if after/total[id] > MemoryWarnRatio {
			out = append(out, fmt.Sprintf("%s would use about %.0f%% of its memory (%s of %s)", m.Info.Name,
				100*after/total[id], gib(after), gib(total[id])))
		}
	}
	slices.Sort(out)
	return out
}

func gib(b float64) string {
	return fmt.Sprintf("%.1f GiB", b/(1<<30))
}

// Cancel undoes Start: the machine is active again, unless it was already draining. Nothing was moved yet.
func Cancel(ctx context.Context, cli Client, p *Plan) error {
	if p.AlreadyDraining {
		return nil
	}
	return cli.RemoveMachineDrain(ctx, p.Machine.Id)
}

// HasPinned reports whether some services or jobs can't move.
func (p *Plan) HasPinned() bool {
	return len(p.Pinned) > 0 || len(p.PinnedJobs) > 0
}

// Empty reports whether the drain has nothing to do on the machine.
func (p *Plan) Empty() bool {
	return len(p.Moves) == 0 && len(p.Jobs) == 0 && !p.HasPinned()
}

// Execute carries out the plan: it moves the services and jobs, and with stopPinned stops the pinned services'
// containers on the machine and pauses the pinned jobs. Without stopPinned, a plan with pinned services or jobs fails
// with ErrPinned before doing anything. It goes on after a failure, and returns every error.
func (p *Plan) Execute(ctx context.Context, cli Client, stopPinned bool) error {
	if p.HasPinned() && !stopPinned {
		return ErrPinned
	}

	// Record what will be stopped first, so resuming starts it even if the drain is interrupted.
	if p.HasPinned() {
		d := &pb.MachineDrain{
			MachineId:         p.Machine.Id,
			StoppedContainers: slices.Clone(p.drain.StoppedContainers),
			PausedJobs:        slices.Clone(p.drain.PausedJobs),
		}
		for _, s := range p.Pinned {
			for _, id := range s.Containers {
				if !slices.ContainsFunc(d.StoppedContainers, func(c *pb.DrainedContainer) bool {
					return c.ContainerId == id
				}) {
					d.StoppedContainers = append(d.StoppedContainers, &pb.DrainedContainer{
						ServiceId: s.ID, ServiceName: s.Name, ContainerId: id,
					})
				}
			}
		}
		for _, j := range p.PinnedJobs {
			d.PausedJobs = append(d.PausedJobs, j.Name)
		}
		stored, err := cli.PutMachineDrain(ctx, d)
		if err != nil {
			return fmt.Errorf("record what the drain stops: %w", err)
		}
		p.drain = stored
	}

	var errs []error
	for _, plan := range p.Moves {
		if err := plan.Execute(ctx, cli); err != nil {
			errs = append(errs, fmt.Errorf("move service '%s': %w", plan.ServiceName, err))
		}
	}
	for _, m := range p.Jobs {
		j := m.Job
		j.MachineID = m.MachineID
		if _, err := cli.PutJob(ctx, j); err != nil {
			errs = append(errs, fmt.Errorf("move job '%s': %w", j.Name, err))
		}
	}
	if stopPinned {
		for _, s := range p.Pinned {
			for _, id := range s.Containers {
				if err := cli.StopContainer(ctx, s.ID, id, container.StopOptions{}); err != nil {
					errs = append(errs, fmt.Errorf("stop container %s of service '%s': %w", short(id), s.Name, err))
				}
			}
		}
		for _, j := range p.PinnedJobs {
			if _, err := cli.PauseJob(ctx, j.Name, true); err != nil {
				errs = append(errs, fmt.Errorf("pause job '%s': %w", j.Name, err))
			}
		}
	}
	return errors.Join(errs...)
}

// Resumed is what resuming a machine started again.
type Resumed struct {
	Machine *pb.MachineInfo
	// Started are the containers the drain had stopped, as service name and container ID.
	Started []*pb.DrainedContainer
	// Unpaused are the jobs the drain had paused.
	Unpaused []string
}

// Resume makes a draining machine active again. It starts the containers the drain stopped and unpauses the jobs it
// paused, skipping ones that are gone, then removes the drain record. If something can't be started, the machine
// stays draining and the error says what.
func Resume(ctx context.Context, cli Client, nameOrID string) (*Resumed, error) {
	members, err := cli.ListMachines(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("list machines: %w", err)
	}
	member := members.FindByNameOrID(nameOrID)
	if member == nil {
		return nil, fmt.Errorf("machine '%s': %w", nameOrID, api.ErrNotFound)
	}
	if member.Drain == nil {
		return nil, fmt.Errorf("machine '%s' isn't draining", member.Machine.Name)
	}

	r := &Resumed{Machine: member.Machine}
	var errs []error
	for _, c := range member.Drain.StoppedContainers {
		err := cli.StartContainer(ctx, c.ServiceId, c.ContainerId)
		switch {
		case err == nil:
			r.Started = append(r.Started, c)
		case errors.Is(err, api.ErrNotFound):
		default:
			errs = append(errs, fmt.Errorf("start container %s of service '%s': %w", short(c.ContainerId),
				c.ServiceName, err))
		}
	}
	for _, name := range member.Drain.PausedJobs {
		_, err := cli.PauseJob(ctx, name, false)
		switch {
		case err == nil:
			r.Unpaused = append(r.Unpaused, name)
		case errors.Is(err, api.ErrNotFound):
		default:
			errs = append(errs, fmt.Errorf("unpause job '%s': %w", name, err))
		}
	}
	if len(errs) > 0 {
		return r, fmt.Errorf("machine '%s' is still draining: %w", member.Machine.Name, errors.Join(errs...))
	}
	if err = cli.RemoveMachineDrain(ctx, member.Machine.Id); err != nil {
		return r, fmt.Errorf("make machine '%s' active: %w", member.Machine.Name, err)
	}
	return r, nil
}

func short(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}
