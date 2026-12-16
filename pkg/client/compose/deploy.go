package compose

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/compose-spec/compose-go/v2/graph"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/docker/api/types/volume"
	"github.com/svnix-solutions/unpack/pkg/api"
	"github.com/svnix-solutions/unpack/pkg/client/deploy"
	"github.com/svnix-solutions/unpack/pkg/client/deploy/scheduler"
	"github.com/svnix-solutions/unpack/pkg/client/operation"
)

type Client interface {
	api.DNSClient
	deploy.Client
}

type Deployment struct {
	Client       Client
	Project      *types.Project
	SpecResolver *deploy.ServiceSpecResolver
	Strategy     deploy.Strategy
	state        *scheduler.ClusterState
	plan         *Plan
}

func NewDeployment(ctx context.Context, cli Client, project *types.Project) (*Deployment, error) {
	return NewDeploymentWithStrategy(ctx, cli, project, nil)
}

func NewDeploymentWithStrategy(ctx context.Context, cli Client, project *types.Project, strategy deploy.Strategy) (*Deployment, error) {
	state, err := scheduler.InspectClusterState(ctx, cli)
	if err != nil {
		return nil, fmt.Errorf("inspect cluster state: %w", err)
	}

	domain, err := cli.GetDomain(ctx)
	if err != nil && !errors.Is(err, api.ErrNotFound) {
		return nil, fmt.Errorf("get cluster domain: %w", err)
	}
	resolver := &deploy.ServiceSpecResolver{
		// If no domain is configured, an empty domain is used for the resolver.
		ClusterDomain: domain.Name,
	}

	return &Deployment{
		Client:       cli,
		Project:      project,
		SpecResolver: resolver,
		Strategy:     strategy,
		state:        state,
	}, nil
}

func (d *Deployment) Plan(ctx context.Context) (Plan, error) {
	if d.plan != nil {
		return *d.plan, nil
	}
	var plan Plan

	// Resolve 'secret://name' references to actual secret values (if there are some and they haven't been resolved yet)
	// before building service specs from the project.
	if err := ResolveSecrets(ctx, d.Project); err != nil {
		return plan, fmt.Errorf("resolve secrets: %w", err)
	}

	// Generate service specs for all services in the project.
	var serviceSpecs []api.ServiceSpec
	var mu sync.Mutex
	err := graph.InDependencyOrder(ctx, d.Project,
		func(ctx context.Context, name string, _ types.ServiceConfig) error {
			spec, err := d.ServiceSpec(name)
			if err != nil {
				return err
			}
			// The graph is traversed concurrently, so we need to use a mutex to protect the shared slice.
			mu.Lock()
			serviceSpecs = append(serviceSpecs, spec)
			mu.Unlock()
			return nil
		})
	if err != nil {
		return plan, err
	}

	if err = d.recordSecretRevisions(ctx, serviceSpecs); err != nil {
		return plan, err
	}

	// Check external volumes and plan the creation of missing volumes before deploying services.
	// Updates the cluster state (d.state) with the scheduled volumes.
	volumeOps, err := d.planVolumes(serviceSpecs)
	if err != nil {
		return plan, err
	}
	plan.Volumes = volumeOps

	// Scheduled jobs are stored for their machine to run, not deployed as containers.
	var jobSpecs []api.ServiceSpec
	serviceSpecs = slices.DeleteFunc(serviceSpecs, func(spec api.ServiceSpec) bool {
		if spec.Job != nil {
			jobSpecs = append(jobSpecs, spec)
			return true
		}
		return false
	})
	slices.SortFunc(jobSpecs, func(a, b api.ServiceSpec) int { return strings.Compare(a.Name, b.Name) })
	if err = d.checkNotJobs(ctx, serviceSpecs); err != nil {
		return plan, err
	}
	if plan.Jobs, err = d.planJobs(ctx, jobSpecs); err != nil {
		return plan, err
	}

	for _, spec := range serviceSpecs {
		// TODO: properly handle depends_on conditions in the service deployment plan as the first operation.
		// Pass the updated cluster state with the scheduled volumes to the deployment.
		deployment := deploy.NewDeploymentWithClusterState(d.Client, spec, d.Strategy, d.state)
		servicePlan, err := deployment.Plan(ctx)
		if err != nil {
			return plan, fmt.Errorf("create deployment plan for service '%s': %w", spec.Name, err)
		}

		// Skip no-op (up-to-date) service plans.
		if len(servicePlan.Operations) > 0 {
			plan.Services = append(plan.Services, &servicePlan)
		}
	}

	d.plan = &plan
	return plan, nil
}

// ServiceSpec returns the service specification for the given compose service that is ready for deployment.
func (d *Deployment) ServiceSpec(name string) (api.ServiceSpec, error) {
	spec, err := ServiceSpecFromCompose(d.Project, name)
	if err != nil {
		return spec, fmt.Errorf("convert compose service '%s' to service spec: %w", name, err)
	}

	return spec, nil
}

// PlanVolumes checks if the external volumes exist and plans the creation of missing volumes.
func (d *Deployment) planVolumes(serviceSpecs []api.ServiceSpec) ([]*operation.CreateVolumeOperation, error) {
	if len(d.Project.Volumes) == 0 {
		// No volumes to check or create.
		return nil, nil
	}

	if err := d.checkExternalVolumesExist(); err != nil {
		return nil, err
	}

	// TODO: The scheduler should ideally work with the resolved service specs to correctly identify eligible machines.
	//  Figure out where the best place to resolve the specs is.
	volumeScheduler, err := scheduler.NewVolumeScheduler(d.state, serviceSpecs)
	if err != nil {
		return nil, fmt.Errorf("init volume scheduler: %w", err)
	}
	scheduledVolumes, err := volumeScheduler.Schedule()
	if err != nil {
		return nil, fmt.Errorf("schedule volumes: %w", err)
	}

	// Generate operations to create scheduled missing volumes.
	var ops []*operation.CreateVolumeOperation
	for machineID, volumes := range scheduledVolumes {
		for _, v := range volumes {
			machineName := machineID
			if m, ok := d.state.Machine(machineID); ok {
				machineName = m.Info.Name
			}

			ops = append(ops, &operation.CreateVolumeOperation{
				MachineID:   machineID,
				MachineName: machineName,
				VolumeSpec:  v,
			})
		}
	}

	return ops, nil
}

// checkExternalVolumesExist checks that all external volumes exist in the cluster.
func (d *Deployment) checkExternalVolumesExist() error {
	var externalNames []string
	for _, v := range d.Project.Volumes {
		if v.External {
			externalNames = append(externalNames, v.Name)
		}
	}

	var notFound []string
	for _, name := range externalNames {
		if !slices.ContainsFunc(d.state.Machines, func(m *scheduler.Machine) bool {
			return slices.ContainsFunc(m.Volumes, func(vol volume.Volume) bool {
				return vol.Name == name
			})
		}) {
			notFound = append(notFound, fmt.Sprintf("'%s'", name))
		}
	}

	if len(notFound) > 0 {
		return fmt.Errorf("external volumes not found: %s", strings.Join(notFound, ", "))
	}
	return nil
}

func (d *Deployment) Run(ctx context.Context) error {
	plan, err := d.Plan(ctx)
	if err != nil {
		return fmt.Errorf("create plan: %w", err)
	}

	return plan.Execute(ctx, d.Client)
}

// MissingSecretError is returned when a service uses a cluster secret that isn't stored.
type MissingSecretError struct {
	Service, Secret string
}

func (e *MissingSecretError) Error() string {
	return fmt.Sprintf("service '%s' uses secret '%s', which isn't stored in the cluster: "+
		"create it with 'unpack secret set %s'", e.Service, e.Secret, e.Secret)
}

// recordSecretRevisions records in each spec the current revisions of the cluster secrets its containers use, so
// containers deployed with an older value are recreated. It fails if a secret doesn't exist.
func (d *Deployment) recordSecretRevisions(ctx context.Context, specs []api.ServiceSpec) error {
	used := false
	for _, spec := range specs {
		if len(spec.Container.SecretNames()) > 0 {
			used = true
			break
		}
	}
	if !used {
		return nil
	}
	sc, ok := d.Client.(api.SecretClient)
	if !ok {
		return fmt.Errorf("this client can't read cluster secrets")
	}
	revisions, err := sc.SecretRevisions(ctx)
	if err != nil {
		return fmt.Errorf("list cluster secrets: %w", err)
	}
	for i := range specs {
		names := specs[i].Container.SecretNames()
		refs := make([]api.SecretRef, 0, len(names))
		for _, name := range names {
			rev, ok := revisions[name]
			if !ok {
				return &MissingSecretError{Service: specs[i].Name, Secret: name}
			}
			refs = append(refs, api.SecretRef{Name: name, Revision: rev})
		}
		if len(refs) > 0 {
			specs[i].Container.Secrets = refs
		}
	}
	return nil
}
