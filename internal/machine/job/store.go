package job

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/svnix-solutions/unpack/internal/machine/store"
	"github.com/svnix-solutions/unpack/pkg/api"
)

// Namespace is where jobs live in the cluster store, so every machine sees them.
const Namespace = "jobs"

const jobsPrefix = "job/"

// Store is the cluster store's keyspace for jobs.
type Store interface {
	Get(ctx context.Context, key string) (store.Record, error)
	Put(ctx context.Context, key string, value []byte) error
	Delete(ctx context.Context, key string, opts store.KeyspaceDeleteOptions) error
	List(ctx context.Context, prefix string, opts store.KeyspaceListOptions) ([]store.Record, error)
}

// Job is a stored job: its spec, and the machine that runs it.
type Job struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	MachineID string          `json:"machine_id"`
	Spec      api.ServiceSpec `json:"spec"`
	Updated   time.Time       `json:"updated"`
	// Paused jobs have no scheduled runs. Storing a job again keeps it.
	Paused bool `json:"paused,omitempty"`
}

// validate checks a job before it's stored.
func (j Job) validate() error {
	switch {
	case j.Name == "":
		return errors.New("job name is required")
	case j.MachineID == "":
		return errors.New("the job's machine is required")
	case j.Spec.Job == nil:
		return errors.New("the spec has no schedule: it's a service, not a job")
	case j.Spec.Name != j.Name:
		return fmt.Errorf("the spec is named %q, not %q", j.Spec.Name, j.Name)
	}
	if err := api.ValidateServiceName(j.Name); err != nil {
		return err
	}
	// As given first: the defaults would hide replicas a job can't have.
	if err := j.Spec.Validate(); err != nil {
		return err
	}
	spec := j.Spec.SetDefaults()
	return spec.Validate()
}

type jobs struct {
	s Store
}

func (js jobs) get(ctx context.Context, name string) (Job, error) {
	rec, err := js.s.Get(ctx, jobsPrefix+name)
	if err != nil {
		return Job{}, err
	}
	var j Job
	if err = json.Unmarshal(rec.Value, &j); err != nil {
		return Job{}, fmt.Errorf("parse job %s: %w", name, err)
	}
	return j, nil
}

func (js jobs) list(ctx context.Context) ([]Job, error) {
	recs, err := js.s.List(ctx, jobsPrefix, store.KeyspaceListOptions{})
	if err != nil {
		return nil, err
	}
	out := make([]Job, 0, len(recs))
	for _, rec := range recs {
		var j Job
		if err = json.Unmarshal(rec.Value, &j); err != nil {
			return nil, fmt.Errorf("parse job %s: %w", rec.Key, err)
		}
		out = append(out, j)
	}
	slices.SortFunc(out, func(a, b Job) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// put stores a job. A job replacing one of the same name keeps its ID; a new one gets newID().
func (js jobs) put(ctx context.Context, j Job, now time.Time, newID func() (string, error)) (Job, error) {
	if err := j.validate(); err != nil {
		return Job{}, err
	}
	old, err := js.get(ctx, j.Name)
	switch {
	case err == nil:
		j.ID = old.ID
		j.Paused = old.Paused
	case errors.Is(err, store.ErrKeyNotFound):
		if j.ID, err = newID(); err != nil {
			return Job{}, err
		}
	default:
		return Job{}, err
	}
	j.Updated = now.UTC().Truncate(time.Second)
	b, err := json.Marshal(j)
	if err != nil {
		return Job{}, err
	}
	return j, js.s.Put(ctx, jobsPrefix+j.Name, b)
}

// setPaused pauses or unpauses a job. Unpausing counts as a change, so the runs missed while paused aren't caught up.
func (js jobs) setPaused(ctx context.Context, name string, paused bool, now time.Time) (Job, error) {
	j, err := js.get(ctx, name)
	if err != nil {
		return Job{}, err
	}
	if j.Paused == paused {
		return j, nil
	}
	j.Paused = paused
	if !paused {
		j.Updated = now.UTC().Truncate(time.Second)
	}
	b, err := json.Marshal(j)
	if err != nil {
		return Job{}, err
	}
	return j, js.s.Put(ctx, jobsPrefix+j.Name, b)
}

func (js jobs) remove(ctx context.Context, name string) error {
	if _, err := js.get(ctx, name); err != nil {
		return err
	}
	return js.s.Delete(ctx, jobsPrefix+name, store.KeyspaceDeleteOptions{})
}
