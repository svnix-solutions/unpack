// Package schedule reads the cron expressions of snapshot schedules and scheduled jobs, and says when they're due.
package schedule

import (
	"fmt"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

// parser reads five fields (minute, hour, day of month, month, day of week) and the @hourly, @daily, @weekly and
// @monthly shorthands. Seconds and @every aren't allowed: schedules are checked every few seconds, and @every has no
// fixed times to catch up on.
var parser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

// Cron is a parsed cron expression in its time zone.
type Cron struct {
	spec cron.Schedule
	loc  *time.Location
}

// Parse reads a cron expression and an IANA time zone. An empty zone is UTC.
func Parse(expr, zone string) (Cron, error) {
	expr = strings.TrimSpace(expr)
	switch {
	case expr == "":
		return Cron{}, fmt.Errorf("cron expression is required")
	case strings.HasPrefix(expr, "@every"):
		return Cron{}, fmt.Errorf("cron %q: @every isn't supported, use five fields", expr)
	case strings.Contains(expr, "TZ="):
		return Cron{}, fmt.Errorf("cron %q: set the time zone on its own, not in the expression", expr)
	}
	spec, err := parser.Parse(expr)
	if err != nil {
		return Cron{}, fmt.Errorf("cron %q: %w", expr, err)
	}
	loc := time.UTC
	if zone != "" {
		if loc, err = time.LoadLocation(zone); err != nil {
			return Cron{}, fmt.Errorf("time zone %q: %w", zone, err)
		}
	}
	return Cron{spec: spec, loc: loc}, nil
}

// Next returns the first time after t that the schedule is due, in UTC.
func (c Cron) Next(t time.Time) time.Time {
	n := c.spec.Next(t.In(c.loc))
	if n.IsZero() {
		return n
	}
	return n.UTC()
}

// NextRuns returns the next n times after t.
func (c Cron) NextRuns(t time.Time, n int) []time.Time {
	out := make([]time.Time, 0, n)
	for range n {
		t = c.Next(t)
		if t.IsZero() {
			break
		}
		out = append(out, t)
	}
	return out
}

// LateAfter is how late a run can start and still not count as a catch-up. Schedules are checked every few seconds,
// so a run later than this was missed while unpackd wasn't running.
const LateAfter = time.Minute

// Due says whether a schedule is due at now. since is when it last ran, or was changed if that's later: times up to it
// are never due. However many times were missed since then, there's one run: due is the first missed time, and
// catchUp says it's late.
func Due(c Cron, since, now time.Time) (due time.Time, ok, catchUp bool) {
	due = c.Next(since)
	if due.IsZero() || due.After(now) {
		return time.Time{}, false, false
	}
	return due, true, now.Sub(due) > LateAfter
}
