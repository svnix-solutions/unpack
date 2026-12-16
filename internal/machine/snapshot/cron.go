package snapshot

import (
	"time"

	"github.com/svnix-solutions/unpack/pkg/schedule"
)

// cronSchedule is a parsed cron expression in its time zone. The parsing and the due times are shared with scheduled
// jobs, in pkg/schedule.
type cronSchedule = schedule.Cron

func parseCron(expr, zone string) (cronSchedule, error) { return schedule.Parse(expr, zone) }

// dueRun says whether a schedule is due at now: see schedule.Due.
func dueRun(c cronSchedule, since, now time.Time) (due time.Time, ok, catchUp bool) {
	return schedule.Due(c, since, now)
}
