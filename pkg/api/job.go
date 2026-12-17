package api

import (
	"errors"
	"fmt"
	"time"

	"github.com/svnix-solutions/unpack/pkg/schedule"
)

const (
	// DefaultJobTimeout is how long a job's run may take when its spec doesn't say.
	DefaultJobTimeout = time.Hour
	// MaxJobTimeout is the longest a job's run may take.
	MaxJobTimeout = 24 * time.Hour
)

// Job is a scheduled job: a service spec with a schedule, pinned to the machine that runs it.
type Job struct {
	ID        string
	Name      string
	MachineID string
	Spec      ServiceSpec
	Updated   time.Time
	// Paused jobs have no scheduled runs: draining their machine paused them.
	Paused bool `json:",omitempty"`
}

// JobSpec says when a scheduled job runs, and for how long.
type JobSpec struct {
	// Schedule is a cron expression: five fields, or @hourly, @daily, @weekly or @monthly.
	Schedule string
	// TimeZone is the IANA time zone the schedule is in. Empty is UTC.
	TimeZone string `json:",omitempty"`
	// Timeout stops a run that takes longer, and fails it. Zero is DefaultJobTimeout.
	Timeout time.Duration `json:",omitempty"`
	// CatchUp runs a job once after its machine was down or unpackd was stopped when it was due. Nil is true.
	CatchUp *bool `json:",omitempty"`
}

// RunTimeout returns how long a run may take.
func (j *JobSpec) RunTimeout() time.Duration {
	if j.Timeout == 0 {
		return DefaultJobTimeout
	}
	return j.Timeout
}

// CatchesUp says whether a missed run happens once when the machine is back.
func (j *JobSpec) CatchesUp() bool {
	return j.CatchUp == nil || *j.CatchUp
}

// Validate checks the schedule, the time zone and the timeout.
func (j *JobSpec) Validate() error {
	if _, err := schedule.Parse(j.Schedule, j.TimeZone); err != nil {
		return err
	}
	if j.Timeout < 0 || j.Timeout > MaxJobTimeout {
		return fmt.Errorf("job timeout must be between 1s and %s", MaxJobTimeout)
	}
	if j.Timeout > 0 && j.Timeout < time.Second {
		return errors.New("job timeout must be at least 1s")
	}
	return nil
}

// validateJob checks that a job is a job, and has nothing only a long-running service can use.
func (s *ServiceSpec) validateJob() error {
	if s.Job == nil {
		if s.Mode == ServiceModeJob {
			return errors.New("a job needs a schedule")
		}
		return nil
	}
	if s.Mode != "" && s.Mode != ServiceModeJob {
		return fmt.Errorf("a job can't be in %s mode", s.Mode)
	}
	if err := s.Job.Validate(); err != nil {
		return fmt.Errorf("job: %w", err)
	}
	switch {
	case s.Replicas > 1:
		return errors.New("a job runs one container at a time: it can't have replicas")
	case len(s.Ports) > 0:
		return errors.New("a job can't publish ports")
	case s.Caddy != nil:
		return errors.New("a job can't have a Caddy configuration")
	case s.PreDeploy != nil:
		return errors.New("a job can't have a pre-deploy hook")
	}
	return nil
}
