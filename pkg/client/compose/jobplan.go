package compose

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/svnix-solutions/unpack/internal/cli/tui"
	"github.com/svnix-solutions/unpack/pkg/api"
	"github.com/svnix-solutions/unpack/pkg/client/deploy/scheduler"
	"github.com/svnix-solutions/unpack/pkg/client/operation"
)

// JobOperation creates or changes a scheduled job. Jobs are stored in the cluster and run by their machine: deploying
// one starts no container.
type JobOperation struct {
	Spec        api.ServiceSpec
	MachineID   string
	MachineName string
	// Existing is the job this replaces, or nil for a new one.
	Existing *api.Job
}

func (o *JobOperation) Format() string {
	sign, verb := tui.BoldGreen.Render("+"), "create"
	if o.Existing != nil {
		sign, verb = tui.BoldYellow.Render("~"), "update"
		if o.Existing.MachineID != o.MachineID {
			verb = "move"
		}
	}
	when := o.Spec.Job.Schedule
	if o.Spec.Job.TimeZone != "" {
		when += " " + o.Spec.Job.TimeZone
	}
	return fmt.Sprintf("%s %s job %s %s %s %s", sign, verb, tui.NameStyle.Render(o.Spec.Name),
		tui.Faint.Render("on"), o.MachineName, tui.Faint.Render("("+when+")"))
}

func (o *JobOperation) Execute(ctx context.Context, cli operation.Client) error {
	jc, ok := cli.(api.JobClient)
	if !ok {
		return errors.New("this client can't manage scheduled jobs")
	}
	if _, err := jc.PutJob(ctx, api.Job{Name: o.Spec.Name, MachineID: o.MachineID, Spec: o.Spec}); err != nil {
		return fmt.Errorf("store job '%s': %w", o.Spec.Name, err)
	}
	return nil
}

// planJobs plans the project's scheduled jobs. A job stays on its machine while that machine can run it; a new or
// displaced job goes to the eligible machine with the fewest jobs. An unchanged job has no operation.
func (d *Deployment) planJobs(ctx context.Context, specs []api.ServiceSpec) ([]*JobOperation, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	jc, ok := d.Client.(api.JobClient)
	if !ok {
		return nil, errors.New("this client can't manage scheduled jobs")
	}
	existing, err := jc.ListJobs(ctx)
	if err != nil {
		return nil, fmt.Errorf("list jobs: %w", err)
	}
	byName := make(map[string]api.Job, len(existing))
	perMachine := map[string]int{}
	for _, j := range existing {
		byName[j.Name] = j
		perMachine[j.MachineID]++
	}

	var ops []*JobOperation
	for _, spec := range specs {
		if _, err = d.Client.InspectService(ctx, spec.Name); err == nil {
			return nil, fmt.Errorf("'%s' is a service: a job can't have the name of a service. Remove the service "+
				"first with 'unpack rm %s'", spec.Name, spec.Name)
		} else if !errors.Is(err, api.ErrNotFound) {
			return nil, fmt.Errorf("inspect service '%s': %w", spec.Name, err)
		}
		resolved, err := d.SpecResolver.Resolve(spec)
		if err != nil {
			return nil, fmt.Errorf("resolve job '%s': %w", spec.Name, err)
		}
		eligible, err := scheduler.NewServiceScheduler(d.state, resolved).EligibleMachines()
		if err != nil {
			return nil, fmt.Errorf("place job '%s': %w", spec.Name, err)
		}

		var old *api.Job
		if j, ok := byName[spec.Name]; ok {
			old = &j
		}
		var machine *scheduler.Machine
		if old != nil {
			onOld := func(m *scheduler.Machine) bool { return m.Info.Id == old.MachineID }
			if i := slices.IndexFunc(eligible, onOld); i >= 0 {
				machine = eligible[i]
			} else {
				perMachine[old.MachineID]--
			}
		}
		if machine == nil {
			machine = slices.MinFunc(eligible, func(a, b *scheduler.Machine) int {
				if c := perMachine[a.Info.Id] - perMachine[b.Info.Id]; c != 0 {
					return c
				}
				return strings.Compare(a.Info.Name, b.Info.Name)
			})
			perMachine[machine.Info.Id]++
		}

		if old != nil && old.MachineID == machine.Info.Id && sameSpec(old.Spec, resolved) {
			continue
		}
		ops = append(ops, &JobOperation{Spec: resolved, MachineID: machine.Info.Id, MachineName: machine.Info.Name,
			Existing: old})
	}
	return ops, nil
}

// sameSpec reports whether two specs are the same as stored: a stored job's spec went through JSON.
func sameSpec(a, b api.ServiceSpec) bool {
	ja, errA := json.Marshal(a)
	jb, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(ja, jb)
}

// checkNotJobs fails if a service would take the name of a scheduled job.
func (d *Deployment) checkNotJobs(ctx context.Context, specs []api.ServiceSpec) error {
	jc, ok := d.Client.(api.JobClient)
	if !ok || len(specs) == 0 {
		return nil
	}
	jobs, err := jc.ListJobs(ctx)
	if err != nil {
		return fmt.Errorf("list jobs: %w", err)
	}
	for _, spec := range specs {
		if slices.ContainsFunc(jobs, func(j api.Job) bool { return j.Name == spec.Name }) {
			return fmt.Errorf("'%s' is a scheduled job: a service can't have the name of a job. Remove the job first "+
				"with 'unpack job rm %s', or give it an x-schedule", spec.Name, spec.Name)
		}
	}
	return nil
}
