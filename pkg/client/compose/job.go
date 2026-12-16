package compose

import (
	"fmt"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/svnix-solutions/unpack/pkg/api"
)

// The extensions that make a Compose service a scheduled job.
const (
	// ScheduleExtensionKey is the job's cron expression: five fields, or @hourly, @daily, @weekly or @monthly.
	ScheduleExtensionKey = "x-schedule"
	// TimeZoneExtensionKey is the IANA time zone of the schedule. UTC when not set.
	TimeZoneExtensionKey = "x-timezone"
	// TimeoutExtensionKey stops a run that takes longer: a duration such as 30m, or seconds. 1h when not set.
	TimeoutExtensionKey = "x-timeout"
	// CatchUpExtensionKey, false, skips a run missed while the job's machine was down instead of running it once.
	CatchUpExtensionKey = "x-catch-up"
)

// jobFromCompose makes spec a scheduled job if the service has x-schedule. The other job extensions need it.
func jobFromCompose(service types.ServiceConfig, spec *api.ServiceSpec) error {
	raw, ok := service.Extensions[ScheduleExtensionKey]
	if !ok {
		for _, key := range []string{TimeZoneExtensionKey, TimeoutExtensionKey, CatchUpExtensionKey} {
			if _, set := service.Extensions[key]; set {
				return fmt.Errorf("service '%s': %s needs %s", service.Name, key, ScheduleExtensionKey)
			}
		}
		return nil
	}
	cron, ok := raw.(string)
	if !ok {
		return fmt.Errorf("service '%s': %s must be a cron expression, got %T", service.Name, ScheduleExtensionKey, raw)
	}
	job := &api.JobSpec{Schedule: cron}
	if v, set := service.Extensions[TimeZoneExtensionKey]; set {
		zone, ok := v.(string)
		if !ok {
			return fmt.Errorf("service '%s': %s must be a time zone name, got %T", service.Name, TimeZoneExtensionKey, v)
		}
		job.TimeZone = zone
	}
	if v, set := service.Extensions[TimeoutExtensionKey]; set {
		switch t := v.(type) {
		case string:
			d, err := time.ParseDuration(t)
			if err != nil {
				return fmt.Errorf("service '%s': %s: %w", service.Name, TimeoutExtensionKey, err)
			}
			job.Timeout = d
		case int:
			job.Timeout = time.Duration(t) * time.Second
		case float64:
			job.Timeout = time.Duration(t * float64(time.Second))
		default:
			return fmt.Errorf("service '%s': %s must be a duration such as 30m, got %T", service.Name,
				TimeoutExtensionKey, v)
		}
	}
	if v, set := service.Extensions[CatchUpExtensionKey]; set {
		b, ok := v.(bool)
		if !ok {
			return fmt.Errorf("service '%s': %s must be true or false, got %T", service.Name, CatchUpExtensionKey, v)
		}
		job.CatchUp = &b
	}
	if spec.Mode == api.ServiceModeGlobal {
		return fmt.Errorf("service '%s': a job can't be in global mode: it runs on one machine", service.Name)
	}
	spec.Job = job
	spec.Mode = api.ServiceModeJob
	if spec.Replicas == 1 {
		spec.Replicas = 0
	}
	if err := spec.Validate(); err != nil {
		return fmt.Errorf("service '%s': %w", service.Name, err)
	}
	return nil
}
